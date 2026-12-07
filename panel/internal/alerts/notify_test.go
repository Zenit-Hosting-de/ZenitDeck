package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
)

const testToken = "123456:ABCdefGHIjklMNOpqrSTUvwxYZ012345678"

func testMessage() Message {
	return Message{Kind: MsgFiring, Title: "[Kritisch] Disk – web-1", Body: "Speicherplatz belegt > 90 %\n@everyone", Severity: SeverityCritical,
		Link: "https://deck.example.org/servers/x", Time: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
}

func testHTTPConfig(srv *httptest.Server) Config {
	cfg := DefaultConfig()
	cfg.Discord.AllowedHosts = []string{"127.0.0.1"}
	cfg.Telegram.APIBaseURL = srv.URL
	return cfg
}

func testClient(srv *httptest.Server) *http.Client {
	c := srv.Client()
	c.Timeout = 5 * time.Second
	c.CheckRedirect = sameHostRedirect
	return c
}

func TestDiscordSender(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		body          string
		header        map[string]string
		wantErr       bool
		permanent     bool
		wantRetryWait time.Duration
	}{
		{name: "ok", status: http.StatusNoContent},
		{name: "bad request is permanent", status: http.StatusBadRequest, body: `{"message":"Invalid Form Body"}`, wantErr: true, permanent: true},
		{name: "not found is permanent", status: http.StatusNotFound, wantErr: true, permanent: true},
		{name: "server error is retried", status: http.StatusBadGateway, wantErr: true},
		{name: "429 body retry_after", status: http.StatusTooManyRequests, body: `{"retry_after": 1.5}`, wantErr: true, wantRetryWait: 1500 * time.Millisecond},
		{name: "429 header", status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "3"}, wantErr: true, wantRetryWait: 3 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got discordPayload
			var gotPath string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				_ = json.NewDecoder(r.Body).Decode(&got)
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			s := &DiscordSender{cfg: testHTTPConfig(srv), client: testClient(srv)}
			hook := srv.URL + "/api/webhooks/42/sEcReT-token"
			err := s.Send(context.Background(), Channel{Kind: ChannelDiscord, Secret: hook}, testMessage())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if gotPath != "/api/webhooks/42/sEcReT-token" {
				t.Errorf("path = %q", gotPath)
			}
			if len(got.Embeds) != 1 || got.Embeds[0].Title != testMessage().Title || got.Embeds[0].Color != discordColors[SeverityCritical] ||
				got.AllowedMentions.Parse == nil || len(got.AllowedMentions.Parse) != 0 || got.Embeds[0].URL == "" {
				t.Errorf("payload = %+v", got)
			}
			if err != nil {
				var se *SendError
				if !errors.As(err, &se) || se.Permanent != tc.permanent || se.RetryAfter != tc.wantRetryWait {
					t.Errorf("err = %#v", err)
				}
				if strings.Contains(err.Error(), "sEcReT") {
					t.Errorf("error leaks the webhook token: %v", err)
				}
			}
		})
	}
}

func TestDiscordRejectsStoredURLOfOtherHost(t *testing.T) {
	cfg := DefaultConfig()
	s := &DiscordSender{cfg: cfg, client: http.DefaultClient}
	err := s.Send(context.Background(), Channel{Kind: ChannelDiscord, Secret: "https://evil.example/api/webhooks/1/x"}, testMessage())
	var se *SendError
	if !errors.As(err, &se) || !se.Permanent {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTPRedirects(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer other.Close()
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/api/webhooks/1/away":
			http.Redirect(w, r, other.URL+"/api/webhooks/1/x", http.StatusTemporaryRedirect)
		case "/api/webhooks/1/same":
			http.Redirect(w, r, "/api/webhooks/1/final", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	s := &DiscordSender{cfg: testHTTPConfig(srv), client: testClient(srv)}
	if err := s.Send(context.Background(), Channel{Secret: srv.URL + "/api/webhooks/1/same"}, testMessage()); err != nil {
		t.Errorf("same host redirect: %v", err)
	}
	err := s.Send(context.Background(), Channel{Secret: srv.URL + "/api/webhooks/1/away"}, testMessage())
	if err == nil || !strings.Contains(err.Error(), "redirect to another host refused") {
		t.Errorf("other host redirect: err = %v", err)
	}
	if strings.Contains(err.Error(), "/api/webhooks") {
		t.Errorf("error leaks the URL: %v", err)
	}
}

func TestTelegramSender(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		wantErr   string
		permanent bool
		retry     time.Duration
	}{
		{name: "ok", status: 200, body: `{"ok":true,"result":{}}`},
		{name: "ok false", status: 200, body: `{"ok":false}`, wantErr: "unexpected response", permanent: true},
		{name: "chat not found", status: 400, body: `{"ok":false,"description":"Bad Request: chat not found"}`, wantErr: "chat not found", permanent: true},
		{name: "flood", status: 429, body: `{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":7}}`, wantErr: "429", retry: 7 * time.Second},
		{name: "server error", status: 502, body: `bad gateway`, wantErr: "HTTP 502"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got map[string]any
			var gotPath string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				_ = json.NewDecoder(r.Body).Decode(&got)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			s := &TelegramSender{cfg: testHTTPConfig(srv), client: testClient(srv)}
			err := s.Send(context.Background(), Channel{Kind: ChannelTelegram, Secret: testToken, Telegram: &TelegramSettings{ChatID: "-100123"}}, testMessage())
			if gotPath != "/bot"+testToken+"/sendMessage" {
				t.Errorf("path = %q", gotPath)
			}
			if got["chat_id"] != "-100123" || !strings.HasPrefix(got["text"].(string), testMessage().Title+"\n\n") || got["parse_mode"] != nil {
				t.Errorf("payload = %v", got)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "ABCdef") {
				t.Errorf("error leaks the token: %v", err)
			}
			var se *SendError
			if !errors.As(err, &se) || se.Permanent != tc.permanent || se.RetryAfter != tc.retry {
				t.Errorf("err = %#v", err)
			}
		})
	}
}

func TestTelegramUnreachableDoesNotLeakToken(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Telegram.APIBaseURL = "https://127.0.0.1:1"
	s := &TelegramSender{cfg: cfg, client: NewHTTPClient(time.Second, nil)}
	err := s.Send(context.Background(), Channel{Secret: testToken, Telegram: &TelegramSettings{ChatID: "1"}}, testMessage())
	if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "/bot") {
		t.Fatalf("err = %v", err)
	}
}

func TestSMTPSender(t *testing.T) {
	cert, pool := testCert(t)
	tests := []struct {
		name      string
		implicit  bool
		mut       func(s *fakeSMTP, st *SMTPSettings, secret *string)
		wantErr   string
		permanent bool
	}{
		{name: "starttls with auth"},
		{name: "implicit tls", implicit: true},
		{name: "no auth", mut: func(s *fakeSMTP, st *SMTPSettings, _ *string) { s.user = ""; st.Username = "" }},
		{name: "starttls not offered", mut: func(s *fakeSMTP, _ *SMTPSettings, _ *string) { s.offerStartTLS = false },
			wantErr: "does not offer STARTTLS", permanent: true},
		{name: "wrong password", mut: func(_ *fakeSMTP, _ *SMTPSettings, secret *string) { *secret = "wrong" },
			wantErr: "535", permanent: true},
		{name: "recipient rejected permanently", mut: func(s *fakeSMTP, _ *SMTPSettings, _ *string) { s.rejectRcpt = "ops@" },
			wantErr: "550", permanent: true},
		{name: "recipient deferred", mut: func(s *fakeSMTP, _ *SMTPSettings, _ *string) { s.rejectRcpt, s.rejectCode = "ops@", "451" },
			wantErr: "451"},
		{name: "untrusted certificate", mut: func(_ *fakeSMTP, st *SMTPSettings, _ *string) { st.Host = "localhost.invalid" },
			wantErr: "smtp"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := startFakeSMTP(t, cert, tc.implicit)
			sec := SMTPStartTLS
			if tc.implicit {
				sec = SMTPTLS
			}
			st := &SMTPSettings{Host: "127.0.0.1", Port: srv.port(), Security: sec, Username: "alerts",
				From: `"ZenitDeck" <deck@example.org>`, To: []string{"ops@example.org", "oncall@example.org"}}
			secret := "s3cret"
			if tc.mut != nil {
				tc.mut(srv, st, &secret)
			}
			cfg := DefaultConfig()
			cfg.SMTP.Timeout.Duration = 5 * time.Second
			s := &SMTPSender{cfg: cfg, rootCAs: pool}
			err := s.Send(context.Background(), Channel{Kind: ChannelSMTP, SMTP: st, Secret: secret}, testMessage())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				var se *SendError
				if !errors.As(err, &se) || se.Permanent != tc.permanent {
					t.Errorf("err = %#v, permanent want %v", err, tc.permanent)
				}
				if strings.Contains(err.Error(), "s3cret") {
					t.Error("error leaks the password")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			msgs := srv.messages()
			if len(msgs) != 1 {
				t.Fatalf("messages = %d", len(msgs))
			}
			m := msgs[0]
			if !m.tls || !strings.HasPrefix(m.from, "<deck@example.org>") || len(m.rcpts) != 2 {
				t.Errorf("mail = %+v", m)
			}
			if st.Username != "" && m.authUser != "alerts" {
				t.Errorf("auth user = %q", m.authUser)
			}
			dec := new(mime.WordDecoder)
			var subject string
			for _, l := range strings.Split(m.data, "\r\n") {
				if v, ok := strings.CutPrefix(l, "Subject: "); ok {
					subject, _ = dec.DecodeHeader(v)
				}
			}
			if subject != testMessage().Title {
				t.Errorf("subject = %q", subject)
			}
			for _, h := range []string{"Content-Type: text/plain; charset=utf-8", "Auto-Submitted: auto-generated", "Message-ID: <"} {
				if !strings.Contains(m.data, h) {
					t.Errorf("mail misses %q:\n%s", h, m.data)
				}
			}
		})
	}
}

func TestBuildMailNoHeaderInjection(t *testing.T) {
	msg := testMessage()
	msg.Title = "x\r\nBcc: evil@example.org"
	b, err := buildMail(mustAddr(t, "a@example.org"), nil, msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\r\n") {
		if strings.HasPrefix(l, "Bcc:") {
			t.Fatalf("injected header: %q", l)
		}
	}
}

// ---------------------------------------------------------------- notifier

type fakeLoader map[uuid.UUID]Channel

func (f fakeLoader) LoadChannel(_ context.Context, id uuid.UUID) (Channel, error) {
	c, ok := f[id]
	if !ok {
		return Channel{}, ErrChannelNotFound
	}
	return c, nil
}

type scriptedSender struct {
	mu    sync.Mutex
	errs  []error
	calls int
	msgs  []Message
}

func (s *scriptedSender) Send(_ context.Context, _ Channel, m Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.msgs = append(s.msgs, m)
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		return err
	}
	return nil
}

func TestNotifierRetry(t *testing.T) {
	retryable := &SendError{Err: errors.New("HTTP 502")}
	tests := []struct {
		name       string
		errs       []error
		wantCalls  int
		wantSleeps []time.Duration
		wantOK     bool
	}{
		{name: "first attempt", wantCalls: 1, wantOK: true},
		{name: "retry with backoff", errs: []error{retryable, retryable}, wantCalls: 3, wantSleeps: []time.Duration{time.Second, 2 * time.Second}, wantOK: true},
		{name: "permanent stops", errs: []error{&SendError{Err: errors.New("400"), Permanent: true}}, wantCalls: 1},
		{name: "retry after capped", errs: []error{&SendError{Err: errors.New("429"), RetryAfter: time.Hour}}, wantCalls: 2,
			wantSleeps: []time.Duration{5 * time.Minute}, wantOK: true},
		{name: "gives up", errs: []error{retryable, retryable, retryable}, wantCalls: 3,
			wantSleeps: []time.Duration{time.Second, 2 * time.Second}},
		{name: "plain errors are retried", errs: []error{errors.New("boom")}, wantCalls: 2, wantSleeps: []time.Duration{time.Second}, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Notify.MaxAttempts = 3
			cfg.Notify.BackoffBase.Duration = time.Second
			sender := &scriptedSender{errs: tc.errs}
			chID := uuid.New()
			n, err := NewNotifier(cfg, fakeLoader{chID: {ID: chID, Name: "x", Kind: ChannelDiscord, Enabled: true}}, quietLog(),
				NotifierOptions{Senders: map[string]Sender{ChannelDiscord: sender}})
			if err != nil {
				t.Fatal(err)
			}
			var sleeps []time.Duration
			n.sleep = func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil }
			n.deliver(context.Background(), context.Background(), delivery{channelID: chID, data: TemplateData{Status: MsgFiring, Rule: "r"}})
			if sender.calls != tc.wantCalls {
				t.Errorf("calls = %d, want %d", sender.calls, tc.wantCalls)
			}
			if len(sleeps) != len(tc.wantSleeps) {
				t.Fatalf("sleeps = %v, want %v", sleeps, tc.wantSleeps)
			}
			for i := range sleeps {
				if sleeps[i] != tc.wantSleeps[i] {
					t.Errorf("sleeps = %v, want %v", sleeps, tc.wantSleeps)
				}
			}
			sent, failed, _ := n.Stats()
			if (sent == 1) != tc.wantOK || (failed == 1) == tc.wantOK {
				t.Errorf("sent=%d failed=%d", sent, failed)
			}
		})
	}
}

func TestNotifierRunDeliversAndSkips(t *testing.T) {
	cfg := DefaultConfig()
	sender := &scriptedSender{}
	on, off := uuid.New(), uuid.New()
	n, err := NewNotifier(cfg, fakeLoader{
		on:  {ID: on, Name: "Ops", Kind: ChannelTelegram, Enabled: true},
		off: {ID: off, Name: "Off", Kind: ChannelTelegram, Enabled: false},
	}, quietLog(), NotifierOptions{Senders: map[string]Sender{ChannelTelegram: sender}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = n.Run(ctx); close(done) }()
	n.Dispatch(Notification{AlertID: uuid.New(), ChannelIDs: []uuid.UUID{on, off, uuid.New()},
		Data: TemplateData{Status: MsgFiring, Rule: "Disk", Server: "web-1", SeverityText: "Warnung"}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		sender.mu.Lock()
		calls := sender.calls
		sender.mu.Unlock()
		if calls == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	if sender.calls != 1 {
		t.Fatalf("calls = %d, want 1 (disabled and deleted channels are skipped)", sender.calls)
	}
	if m := sender.msgs[0]; m.Title != "[Warnung] Disk – web-1" || m.Time.IsZero() {
		t.Errorf("message = %+v", m)
	}
}

func TestNotifierQueueFullDrops(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Notify.QueueSize = 1
	n, err := NewNotifier(cfg, fakeLoader{}, quietLog(), NotifierOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n.Dispatch(Notification{ChannelIDs: []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}})
	if _, _, dropped := n.Stats(); dropped != 2 {
		t.Fatalf("dropped = %d, want 2", dropped)
	}
}

func TestNotifierTestRateLimited(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Notify.RateBurst = 2
	cfg.Notify.RatePerMinute = 1
	sender := &scriptedSender{}
	id := uuid.New()
	n, err := NewNotifier(cfg, fakeLoader{id: {ID: id, Name: "Ops", Kind: ChannelSMTP}}, quietLog(),
		NotifierOptions{Senders: map[string]Sender{ChannelSMTP: sender}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := range 2 {
		if err := n.Test(ctx, id, "https://deck"); err != nil {
			t.Fatalf("test %d: %v", i, err)
		}
	}
	if err := n.Test(ctx, id, ""); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("third test: err = %v", err)
	}
	if err := n.Test(ctx, uuid.New(), ""); !errors.Is(err, ErrChannelNotFound) {
		t.Fatalf("unknown channel: err = %v", err)
	}
	if m := sender.msgs[0]; m.Title != "ZenitDeck: Testnachricht" || !strings.Contains(m.Body, "„Ops“") || !strings.Contains(m.Body, "https://deck") {
		t.Errorf("test message = %+v", m)
	}
}

func TestBackoff(t *testing.T) {
	tests := []struct {
		attempt int
		want    time.Duration
	}{{1, time.Second}, {2, 2 * time.Second}, {3, 4 * time.Second}, {10, 10 * time.Second}}
	for _, tc := range tests {
		if got := backoff(time.Second, 10*time.Second, tc.attempt); got != tc.want {
			t.Errorf("backoff(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func mustAddr(t *testing.T, s string) *mail.Address {
	t.Helper()
	a, err := mail.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestNotifierMetrics checks zenitdeck_alert_notifications_total for sent,
// failed and dropped notifications and the queue length.
func TestNotifierMetrics(t *testing.T) {
	permanent := &SendError{Err: errors.New("HTTP 400"), Permanent: true}
	tests := []struct {
		name        string
		kind        string
		errs        []error
		queueSize   int
		dispatch    int // channels of one notification (all the same channel)
		run         bool
		wantSent    float64
		wantFailed  float64
		wantDropped float64
		wantQueue   int
	}{
		{name: "sent", kind: ChannelDiscord, queueSize: 10, dispatch: 1, run: true, wantSent: 1},
		{name: "failed", kind: ChannelTelegram, errs: []error{permanent}, queueSize: 10, dispatch: 1, run: true, wantFailed: 1},
		{name: "dropped when the queue is full", kind: ChannelSMTP, queueSize: 1, dispatch: 3, wantDropped: 2, wantQueue: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Notify.QueueSize = tt.queueSize
			m := telemetry.New()
			chID := uuid.New()
			sender := &scriptedSender{errs: tt.errs}
			n, err := NewNotifier(cfg, fakeLoader{chID: {ID: chID, Name: "x", Kind: tt.kind, Enabled: true}}, quietLog(),
				NotifierOptions{Senders: map[string]Sender{tt.kind: sender}, Metrics: m})
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]uuid.UUID, tt.dispatch)
			for i := range ids {
				ids[i] = chID
			}
			n.Dispatch(Notification{AlertID: uuid.New(), ChannelIDs: ids, Data: TemplateData{Status: MsgFiring, Rule: "r"}})
			if got := n.QueueLength(); got != min(tt.dispatch, tt.queueSize) {
				t.Fatalf("queue length = %d", got)
			}
			if tt.run {
				d := <-n.queue
				n.deliver(context.Background(), context.Background(), d)
			}
			if got := n.QueueLength(); got != tt.wantQueue {
				t.Fatalf("queue length = %d, want %d", got, tt.wantQueue)
			}
			for _, c := range []struct {
				kind, result string
				want         float64
			}{
				{tt.kind, telemetry.NotifySent, tt.wantSent},
				{tt.kind, telemetry.NotifyFailed, tt.wantFailed},
				{channelKindUnknown, telemetry.NotifyDropped, tt.wantDropped},
			} {
				if got := testutil.ToFloat64(m.AlertNotifications.WithLabelValues(c.kind, c.result)); got != c.want {
					t.Errorf("alert_notifications_total{channel_kind=%q,result=%q} = %v, want %v", c.kind, c.result, got, c.want)
				}
			}
			// Every kind is exported from the start.
			if n := testutil.CollectAndCount(m.AlertNotifications, "zenitdeck_alert_notifications_total"); n != 12 {
				t.Fatalf("%d series, want 12", n)
			}
		})
	}
}

// blockingSender fails every call with errs (in order, then succeeds) and
// blocks while block is set until its context ends.
type blockingSender struct {
	mu    sync.Mutex
	errs  []error
	block bool
	calls int
}

func (s *blockingSender) Send(ctx context.Context, _ Channel, _ Message) error {
	s.mu.Lock()
	s.calls++
	block := s.block
	var err error
	if len(s.errs) > 0 {
		err, s.errs = s.errs[0], s.errs[1:]
	}
	s.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

func (s *blockingSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestNotifierShutdownDrain(t *testing.T) {
	retryable := &SendError{Err: errors.New("HTTP 502")}
	tests := []struct {
		name string
		// queued deliveries before Run starts; Run starts with a canceled
		// context unless live is set.
		queued      int
		live        bool
		sender      *blockingSender
		grace       time.Duration
		wantCalls   int
		wantSent    uint64
		wantFailed  uint64
		wantDropped uint64
		maxDuration time.Duration
	}{
		{name: "queue drained within grace", queued: 3, sender: &blockingSender{}, grace: 5 * time.Second,
			wantCalls: 3, wantSent: 3, maxDuration: 2 * time.Second},
		{name: "single attempt per queued delivery", queued: 2, sender: &blockingSender{errs: []error{retryable, retryable, retryable, retryable}},
			grace: 5 * time.Second, wantCalls: 2, wantFailed: 2, maxDuration: 2 * time.Second},
		{name: "leftovers dropped after grace", queued: 3, sender: &blockingSender{block: true}, grace: 100 * time.Millisecond,
			wantCalls: 1, wantFailed: 1, wantDropped: 2, maxDuration: 2 * time.Second},
		{name: "zero grace drops the queue", queued: 2, sender: &blockingSender{}, grace: 0,
			wantDropped: 2, maxDuration: time.Second},
		{name: "retry in progress: one more attempt without backoff", queued: 1, live: true,
			sender: &blockingSender{errs: []error{retryable}}, grace: 5 * time.Second,
			wantCalls: 2, wantSent: 1, maxDuration: 3 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			cfg := DefaultConfig()
			cfg.Notify.Workers = 1
			cfg.Notify.BackoffBase.Duration = time.Hour
			cfg.Notify.BackoffMax.Duration = time.Hour
			cfg.Notify.ShutdownGrace.Duration = tt.grace
			chID := uuid.New()
			met := telemetry.New()
			n, err := NewNotifier(cfg, fakeLoader{chID: {ID: chID, Name: "x", Kind: ChannelDiscord, Enabled: true}}, quietLog(),
				NotifierOptions{Senders: map[string]Sender{ChannelDiscord: tt.sender}, Metrics: met})
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]uuid.UUID, tt.queued)
			for i := range ids {
				ids[i] = chID
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if !tt.live {
				n.Dispatch(Notification{AlertID: uuid.New(), ChannelIDs: ids, Data: TemplateData{Status: MsgFiring, Rule: "r"}})
				cancel()
			}
			done := make(chan struct{})
			start := time.Now()
			go func() { _ = n.Run(ctx); close(done) }()
			if tt.live {
				n.Dispatch(Notification{AlertID: uuid.New(), ChannelIDs: ids, Data: TemplateData{Status: MsgFiring, Rule: "r"}})
				deadline := time.Now().Add(2 * time.Second)
				for tt.sender.count() < 1 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				time.Sleep(20 * time.Millisecond) // in the backoff sleep now
				cancel()
			}
			select {
			case <-done:
			case <-time.After(tt.maxDuration):
				t.Fatalf("Run did not return within %s", tt.maxDuration)
			}
			if got := tt.sender.count(); got != tt.wantCalls {
				t.Errorf("send calls = %d, want %d", got, tt.wantCalls)
			}
			sent, failed, dropped := n.Stats()
			if sent != tt.wantSent || failed != tt.wantFailed || dropped != tt.wantDropped {
				t.Errorf("sent=%d failed=%d dropped=%d, want %d/%d/%d (after %s)", sent, failed, dropped,
					tt.wantSent, tt.wantFailed, tt.wantDropped, time.Since(start))
			}
			if got := testutil.ToFloat64(met.AlertNotifications.WithLabelValues(channelKindUnknown, telemetry.NotifyDropped)); got != float64(tt.wantDropped) {
				t.Errorf("dropped metric = %v", got)
			}
			// Dispatch after Run returned is dropped, not queued.
			n.Dispatch(Notification{AlertID: uuid.New(), ChannelIDs: []uuid.UUID{chID}})
			if _, _, d := n.Stats(); d != tt.wantDropped+1 || n.QueueLength() != 0 {
				t.Errorf("dispatch after stop: dropped=%d queue=%d", d, n.QueueLength())
			}
			// No goroutine of the notifier is left behind.
			deadline := time.Now().Add(2 * time.Second)
			for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if g := runtime.NumGoroutine(); g > before {
				t.Errorf("goroutines = %d, before %d", g, before)
			}
		})
	}
}
