package alerts

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
)

// Notification is a message for a set of channels.
type Notification struct {
	AlertID    uuid.UUID
	ChannelIDs []uuid.UUID
	Data       TemplateData
}

// Dispatcher queues notifications (implemented by *Notifier). Dispatch must
// not block.
type Dispatcher interface {
	Dispatch(n Notification)
}

// ChannelLoader loads a channel including its decrypted secret.
type ChannelLoader interface {
	LoadChannel(ctx context.Context, id uuid.UUID) (Channel, error)
}

// ErrChannelNotFound is returned by ChannelLoader for unknown channels.
var ErrChannelNotFound = errors.New("channel not found")

// Sender delivers a rendered message over one channel kind. Errors must not
// contain secrets (webhook URLs, tokens, passwords).
type Sender interface {
	Send(ctx context.Context, ch Channel, msg Message) error
}

// SendError classifies a delivery failure.
type SendError struct {
	Err error
	// Permanent failures (e.g. 4xx, authentication) are not retried.
	Permanent bool
	// RetryAfter is the delay requested by the service (HTTP 429), if any.
	RetryAfter time.Duration
}

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

func permanent(format string, a ...any) error {
	return &SendError{Err: fmt.Errorf(format, a...), Permanent: true}
}

// NotifierOptions are mainly for tests.
type NotifierOptions struct {
	// RootCAs replaces the system roots for SMTP TLS and the default HTTP
	// client (nil: system roots).
	RootCAs *x509.CertPool
	// HTTPClient replaces the Discord/Telegram HTTP client.
	HTTPClient *http.Client
	// Senders replaces the sender per channel kind.
	Senders map[string]Sender
	// Metrics records zenitdeck_alert_notifications_total (nil: not exported).
	Metrics *telemetry.Metrics
}

// channelKindUnknown is the channel_kind label of notifications whose
// channel could not be loaded (dropped before delivery, load errors).
const channelKindUnknown = "unknown"

// Notifier delivers notifications with retry, exponential backoff and a rate
// limit per channel. Failures are logged (never audited).
type Notifier struct {
	cfg      Config
	tmpl     *compiledTemplates
	channels ChannelLoader
	senders  map[string]Sender
	log      *slog.Logger
	queue    chan delivery

	mu       sync.Mutex
	limiters map[uuid.UUID]*rate.Limiter

	sleep func(ctx context.Context, d time.Duration) error

	// closeMu guards stopped: Dispatch holds it shared while it enqueues, Run
	// takes it exclusively when it stops, so a delivery is either drained or
	// counted as dropped, never lost silently.
	closeMu sync.RWMutex
	stopped bool

	metrics               *telemetry.Metrics
	sent, failed, dropped atomic.Uint64
}

type delivery struct {
	channelID uuid.UUID
	alertID   uuid.UUID
	data      TemplateData
}

// NewNotifier returns a notifier; call Run to start delivering.
func NewNotifier(cfg Config, channels ChannelLoader, log *slog.Logger, opts NotifierOptions) (*Notifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	tmpl, err := cfg.Templates.compile()
	if err != nil {
		return nil, err
	}
	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient(cfg.Notify.HTTPTimeout.Duration, opts.RootCAs)
	}
	senders := map[string]Sender{
		ChannelSMTP:     &SMTPSender{cfg: cfg, rootCAs: opts.RootCAs},
		ChannelDiscord:  &DiscordSender{cfg: cfg, client: client},
		ChannelTelegram: &TelegramSender{cfg: cfg, client: client},
	}
	for k, s := range opts.Senders {
		senders[k] = s
	}
	m := telemetry.Discard(opts.Metrics)
	for _, k := range []string{ChannelSMTP, ChannelDiscord, ChannelTelegram, channelKindUnknown} {
		for _, r := range []string{telemetry.NotifySent, telemetry.NotifyFailed, telemetry.NotifyDropped} {
			m.AlertNotifications.WithLabelValues(k, r)
		}
	}
	return &Notifier{
		cfg: cfg, tmpl: tmpl, channels: channels, senders: senders, log: log,
		queue: make(chan delivery, cfg.Notify.QueueSize), limiters: map[uuid.UUID]*rate.Limiter{},
		sleep: sleepCtx, metrics: m,
	}, nil
}

// Stats returns delivered, failed and dropped counts since start.
func (n *Notifier) Stats() (sent, failed, dropped uint64) {
	return n.sent.Load(), n.failed.Load(), n.dropped.Load()
}

// QueueLength returns the number of queued deliveries.
func (n *Notifier) QueueLength() int { return len(n.queue) }

// count records a delivery outcome; kind is bounded to the known kinds.
func (n *Notifier) count(kind, result string) {
	switch kind {
	case ChannelSMTP, ChannelDiscord, ChannelTelegram:
	default:
		kind = channelKindUnknown
	}
	switch result {
	case telemetry.NotifySent:
		n.sent.Add(1)
	case telemetry.NotifyFailed:
		n.failed.Add(1)
	case telemetry.NotifyDropped:
		n.dropped.Add(1)
	}
	n.metrics.AlertNotifications.WithLabelValues(kind, result).Inc()
}

// Run delivers queued notifications until ctx is canceled. On shutdown the
// workers keep delivering what is queued (one attempt per delivery, no
// backoff; a retry in progress makes at most one more attempt) until the
// queue is empty or alerts.notify.shutdown_grace has passed. Deliveries
// still queued then, and every Dispatch after Run returned, are counted as
// dropped (zenitdeck_alert_notifications_total{result="dropped"}) and
// logged.
func (n *Notifier) Run(ctx context.Context) error {
	// dctx bounds the deliveries: it outlives ctx by the shutdown grace.
	dctx, dcancel := context.WithCancel(context.WithoutCancel(ctx))
	defer dcancel()
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		t := time.NewTimer(n.cfg.Notify.ShutdownGrace.Duration)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			dcancel()
		}
	}()
	var wg sync.WaitGroup
	for range n.cfg.Notify.Workers {
		wg.Go(func() {
			for {
				if ctx.Err() != nil {
					n.drain(ctx, dctx)
					return
				}
				select {
				case <-ctx.Done():
					n.drain(ctx, dctx)
					return
				case d := <-n.queue:
					n.deliver(dctx, ctx, d)
				}
			}
		})
	}
	wg.Wait()
	close(done)
	n.stop()
	return nil
}

// drain delivers queued notifications after shutdown began until the queue
// is empty or the grace period (dctx) ends.
func (n *Notifier) drain(stop, dctx context.Context) {
	if n.cfg.Notify.ShutdownGrace.Duration <= 0 {
		return
	}
	for dctx.Err() == nil {
		select {
		case d := <-n.queue:
			n.deliver(dctx, stop, d)
		default:
			return
		}
	}
}

// stop rejects further deliveries and counts what is still queued as
// dropped.
func (n *Notifier) stop() {
	n.closeMu.Lock()
	defer n.closeMu.Unlock()
	n.stopped = true
	left := 0
	for {
		select {
		case <-n.queue:
			left++
			n.count(channelKindUnknown, telemetry.NotifyDropped)
			continue
		default:
		}
		break
	}
	if left > 0 {
		n.log.Error("alert notifications dropped at shutdown: not delivered within alerts.notify.shutdown_grace",
			"count", left, "shutdown_grace", n.cfg.Notify.ShutdownGrace.Duration)
	}
}

// Dispatch implements Dispatcher. It never blocks; when the queue is full or
// the notifier has stopped, the delivery is dropped and logged.
func (n *Notifier) Dispatch(nt Notification) {
	n.closeMu.RLock()
	defer n.closeMu.RUnlock()
	for _, id := range nt.ChannelIDs {
		if n.stopped {
			n.count(channelKindUnknown, telemetry.NotifyDropped)
			n.log.Error("alert notification dropped: notifier stopped (panel shutdown)", "channel_id", id, "alert_id", nt.AlertID)
			continue
		}
		select {
		case n.queue <- delivery{channelID: id, alertID: nt.AlertID, data: nt.Data}:
		default:
			n.count(channelKindUnknown, telemetry.NotifyDropped)
			n.log.Error("alert notification dropped: queue full", "channel_id", id, "alert_id", nt.AlertID)
		}
	}
}

func (n *Notifier) limiter(id uuid.UUID) *rate.Limiter {
	n.mu.Lock()
	defer n.mu.Unlock()
	l, ok := n.limiters[id]
	if !ok {
		l = rate.NewLimiter(rate.Limit(float64(n.cfg.Notify.RatePerMinute)/60), n.cfg.Notify.RateBurst)
		n.limiters[id] = l
	}
	return l
}

// deliver sends d; ctx bounds the delivery (shutdown grace), stop is
// canceled when shutdown begins (no further retries).
func (n *Notifier) deliver(ctx, stop context.Context, d delivery) {
	log := n.log.With("channel_id", d.channelID, "alert_id", d.alertID, "kind", d.data.Status)
	ch, err := n.channels.LoadChannel(ctx, d.channelID)
	if err != nil {
		if errors.Is(err, ErrChannelNotFound) {
			log.Warn("alert notification skipped: channel deleted")
		} else {
			n.count(channelKindUnknown, telemetry.NotifyFailed)
			log.Error("alert notification failed: load channel", "err", err)
		}
		return
	}
	if !ch.Enabled {
		log.Debug("alert notification skipped: channel disabled")
		return
	}
	sender, ok := n.senders[ch.Kind]
	if !ok {
		n.count(ch.Kind, telemetry.NotifyFailed)
		log.Error("alert notification failed: unknown channel kind", "channel_kind", ch.Kind)
		return
	}
	data := d.data
	data.Channel = ch.Name
	msg, err := n.tmpl.render(data)
	if err != nil {
		n.count(ch.Kind, telemetry.NotifyFailed)
		log.Error("alert notification failed: render template", "err", err)
		return
	}
	msg.Time = time.Now()
	attempts, err := n.sendWithRetry(ctx, stop, ch, sender, msg)
	if err != nil {
		n.count(ch.Kind, telemetry.NotifyFailed)
		if ctx.Err() == nil {
			log.Error("alert notification failed", "channel", ch.Name, "channel_kind", ch.Kind, "attempts", attempts, "err", err)
		} else {
			log.Error("alert notification failed: shutdown grace period ended", "channel", ch.Name, "channel_kind", ch.Kind, "attempts", attempts)
		}
		return
	}
	n.count(ch.Kind, telemetry.NotifySent)
	log.Debug("alert notification sent", "channel", ch.Name, "attempts", attempts)
}

// sendWithRetry sends msg with retries and backoff. ctx bounds every attempt;
// once stop is canceled (shutdown) no backoff sleep happens and at most one
// further attempt is made.
func (n *Notifier) sendWithRetry(ctx, stop context.Context, ch Channel, sender Sender, msg Message) (int, error) {
	nc := n.cfg.Notify
	lim := n.limiter(ch.ID)
	var err error
	for attempt := 1; attempt <= nc.MaxAttempts; attempt++ {
		lastTry := stop.Err() != nil
		wctx, cancel := context.WithTimeout(ctx, max(nc.RateWait.Duration, time.Millisecond))
		werr := lim.Wait(wctx)
		cancel()
		if werr != nil {
			if ctx.Err() != nil {
				return attempt, ctx.Err()
			}
			err = errors.New("rate limit of the channel exceeded")
		} else {
			err = sender.Send(ctx, ch, msg)
			if err == nil {
				return attempt, nil
			}
		}
		var se *SendError
		delay := backoff(nc.BackoffBase.Duration, nc.BackoffMax.Duration, attempt)
		if errors.As(err, &se) {
			if se.Permanent {
				return attempt, err
			}
			if se.RetryAfter > 0 {
				delay = min(se.RetryAfter, nc.MaxRetryAfter.Duration)
			}
		}
		if attempt == nc.MaxAttempts || lastTry {
			return attempt, err
		}
		if serr := n.sleep(stop, delay); serr != nil && ctx.Err() != nil {
			return attempt, err
		}
		// Slept, or shutdown interrupted the backoff: one more attempt.
	}
	return nc.MaxAttempts, err
}

// Test sends a test message synchronously (single attempt, rate limited like
// regular notifications). Disabled channels can be tested too.
func (n *Notifier) Test(ctx context.Context, channelID uuid.UUID, link string) error {
	ch, err := n.channels.LoadChannel(ctx, channelID)
	if err != nil {
		return err
	}
	sender, ok := n.senders[ch.Kind]
	if !ok {
		return fmt.Errorf("unknown channel kind %q", ch.Kind)
	}
	msg, err := n.tmpl.render(TemplateData{Status: MsgTest, StatusText: statusText[MsgTest], Severity: SeverityInfo,
		SeverityText: severityText[SeverityInfo], Channel: ch.Name, Link: link, Details: map[string]string{}})
	if err != nil {
		return err
	}
	msg.Time = time.Now()
	if !n.limiter(ch.ID).Allow() {
		return errors.New("rate limit of the channel exceeded, try again later")
	}
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Notify.TestTimeout.Duration)
	defer cancel()
	if err := sender.Send(ctx, ch, msg); err != nil {
		return err
	}
	return nil
}

func backoff(base, maxDelay time.Duration, attempt int) time.Duration {
	d := base
	for i := 1; i < attempt && d < maxDelay; i++ {
		d *= 2
	}
	return min(d, maxDelay)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ---------------------------------------------------------------- HTTP

// NewHTTPClient returns the client for webhooks and bot APIs: TLS 1.2+,
// timeouts, and redirects only to https on the same host (at most 3).
func NewHTTPClient(timeout time.Duration, rootCAs *x509.CertPool) *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: rootCAs},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: sameHostRedirect}
}

func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 3 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
		return errors.New("redirect to another host refused")
	}
	return nil
}

// postJSON posts body to target and classifies the response. The URL may
// contain secrets and never appears in errors.
func postJSON(ctx context.Context, client *http.Client, target string, body []byte, service string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytesReader(body))
	if err != nil {
		return nil, permanent("%s: invalid request", service)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ZenitDeck-Alerts")
	resp, err := client.Do(req)
	if err != nil {
		return nil, &SendError{Err: fmt.Errorf("%s: %s", service, httpErrorText(err))}
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return respBody, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return respBody, &SendError{Err: fmt.Errorf("%s: rate limited (HTTP 429)", service), RetryAfter: retryAfterHeader(resp.Header.Get("Retry-After"))}
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusRequestTimeout:
		return respBody, &SendError{Err: fmt.Errorf("%s: HTTP %d", service, resp.StatusCode)}
	}
	return respBody, &SendError{Err: fmt.Errorf("%s: HTTP %d", service, resp.StatusCode), Permanent: true}
}

// httpErrorText strips the URL (which may carry a token) from client errors.
func httpErrorText(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		if uerr.Timeout() {
			return "request timed out"
		}
		err = uerr.Err
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return "request timed out"
	}
	return err.Error()
}

func retryAfterHeader(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 && s < 86400 {
		return time.Duration(s * float64(time.Second))
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
