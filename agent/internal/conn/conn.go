// Package conn maintains the agent's control stream to the panel gateway.
//
// The client dials the gateway with mTLS (TLS 1.3, client certificate from the
// state directory, only the pinned CA as trust anchor), sends Hello, waits for
// Welcome, then runs heartbeats, certificate renewal and signed action
// handling until the stream breaks. Run reconnects forever with exponential
// backoff and jitter.
//
// Accepted actions run for the lifetime of Run, not of the connection: a
// result that finishes while the panel is unreachable is stored in the
// Outbox and sent right after the next Welcome (ARCHITECTURE.md 3.6).
package conn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	k8sprovactions "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/k8sprov"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/nonce"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/protosafe"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Defaults for timing parameters.
const (
	DefaultHeartbeatInterval = 15 * time.Second
	DefaultWelcomeTimeout    = 30 * time.Second
	KeepaliveInterval        = 30 * time.Second
	KeepaliveTimeout         = 10 * time.Second
	// ClockSkewWarning is the offset above which a clock_skew event is reported.
	ClockSkewWarning = 30 * time.Second
	// RenewalRetry is the minimum time between two certificate requests.
	RenewalRetry = 10 * time.Minute
	// DefaultMaxConcurrentActions bounds concurrently executing actions.
	DefaultMaxConcurrentActions = 32
	// stableSession is how long a session must last before the backoff resets.
	stableSession = 10 * time.Second
)

// secretResultChecker may be implemented by action handlers whose results can
// carry secrets that must never be persisted to the outbox.
type secretResultChecker interface {
	ContainsSecret(*agentv1.ActionResult) bool
}

// errCertRenewed ends a session after a renewed client certificate was
// stored: the agent reconnects at once (without backoff) so that the panel
// sees the new certificate and retires the old one (SECURITY.md 4.1).
var errCertRenewed = errors.New("certificate renewed")

// Options configures a Client.
type Options struct {
	Config     config.Config
	Store      *identity.Store
	Dispatcher *actions.Dispatcher
	Nonces     *nonce.Cache
	// Clock is shared with action handlers; nil creates a new one.
	Clock *Clock
	// Inventory collects the inventory sent in Hello.
	Inventory func(ctx context.Context) *agentv1.Inventory
	// Capabilities are sent in Hello; nil derives them from Config.Policy.
	Capabilities *agentv1.Capabilities
	Version      string
	Logger       *slog.Logger

	// Metrics is the sample buffer filled by the metrics collector. Buffered
	// samples are sent after every Welcome and then once per metrics interval.
	// Nil disables metric reporting.
	Metrics *metrics.Buffer
	// MetricsInterval is the send period used when the Welcome message does
	// not announce one.
	MetricsInterval time.Duration
	// MetricsBatchMax caps the number of samples per MetricsBatch message.
	MetricsBatchMax int

	// Outbox stores results that could not be delivered because the control
	// stream was down. Nil drops (and logs) such results.
	Outbox *Outbox

	// Streams serves data streams requested with PanelMessage.open_stream
	// (log follow, terminal). Nil rejects every stream request.
	Streams *streams.Manager

	// Generations numbers the control sessions; every accepted action
	// carries the generation of the session it arrived on in its context
	// (package conngen). The firewall confirmation relies on it. Nil
	// creates a private counter.
	Generations *conngen.Counter

	// OnWelcome, if set, is called in a new goroutine after every Welcome
	// once the session accepts outgoing messages (self-update
	// confirmation).
	OnWelcome func(ctx context.Context)

	// MaxConcurrentActions bounds the number of actions executing concurrently;
	// zero or negative uses DefaultMaxConcurrentActions.
	MaxConcurrentActions int

	// Backoff overrides the reconnect backoff (tests).
	Backoff *Backoff
	// WelcomeTimeout overrides DefaultWelcomeTimeout (tests).
	WelcomeTimeout time.Duration
	// DialOptions are appended to the gRPC dial options (tests).
	DialOptions []grpc.DialOption
}

// Client is the control stream client.
type Client struct {
	opts     Options
	log      *slog.Logger
	clock    *Clock
	keys     *security.Verifier
	verifier *actions.Verifier
	gens     *conngen.Counter

	mu          sync.Mutex
	identity    identity.Identity
	running     map[string]context.CancelFunc
	lastCSR     time.Time
	heartbeatSq uint64
	// reportedDrops is the buffer drop count last reported to the panel.
	reportedDrops uint64

	// runCtx is the context of Run; accepted actions derive from it so they
	// survive a reconnect. actions tracks their goroutines and actionSem bounds
	// concurrent action execution.
	runCtx    context.Context
	actions   sync.WaitGroup
	actionSem chan struct{}
	// deliverMu guards cur, the session results and progress are sent to
	// (nil while disconnected). Senders hold the read lock while queueing,
	// so once the session end has taken the write lock no message can slip
	// into the session's queue after it was drained.
	deliverMu sync.RWMutex
	cur       *session
}

// New creates a client for an enrolled agent.
func New(opts Options) (*Client, error) {
	if opts.Store == nil || opts.Dispatcher == nil || opts.Nonces == nil || opts.Inventory == nil {
		return nil, errors.New("conn: Store, Dispatcher, Nonces and Inventory are required")
	}
	id, err := opts.Store.LoadIdentity()
	if err != nil {
		return nil, err
	}
	keys, err := security.NewVerifier(id.Proto())
	if err != nil {
		return nil, fmt.Errorf("signing keys in identity: %w", err)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	clock := opts.Clock
	if clock == nil {
		clock = &Clock{}
	}
	gens := opts.Generations
	if gens == nil {
		gens = &conngen.Counter{}
	}
	maxActions := opts.MaxConcurrentActions
	if maxActions <= 0 {
		maxActions = DefaultMaxConcurrentActions
	}
	c := &Client{
		gens:      gens,
		opts:      opts,
		log:       log,
		clock:     clock,
		keys:      keys,
		identity:  id,
		running:   map[string]context.CancelFunc{},
		runCtx:    context.Background(),
		actionSem: make(chan struct{}, maxActions),
	}
	c.verifier = &actions.Verifier{
		AgentID:    id.AgentID,
		Keys:       keys,
		Nonces:     opts.Nonces,
		Policy:     opts.Config.Policy,
		Dispatcher: opts.Dispatcher,
		// Bounded: panel_time in Welcome is not authenticated.
		Now: clock.ActionNow,
	}
	return c, nil
}

// Clock returns the panel-corrected clock.
func (c *Client) Clock() *Clock { return c.clock }

// CapabilitiesFromPolicy derives the Hello capabilities from the local policy.
func CapabilitiesFromPolicy(p config.Policy) *agentv1.Capabilities {
	caps := &agentv1.Capabilities{
		Terminal:     p.Terminal,
		Files:        p.Files.Enabled,
		Firewall:     p.Firewall,
		Packages:     p.Packages,
		Users:        p.Users,
		Kubernetes:   p.Kubernetes,
		Services:     p.Services,
		System:       p.System,
		Containers:   p.Containers,
		Gameservers:  p.Gameservers,
		Backups:      p.Backups,
		Clustertools: p.ClusterTools,
		SelfUpdate:   p.SelfUpdate,
	}
	if p.Files.Enabled {
		caps.FileRoots = append([]string(nil), p.Files.AllowedRoots...)
	}
	return caps
}

// Run keeps the control stream connected until ctx is canceled. Before it
// returns, it waits for running actions (canceled with ctx) so that their
// results end up in the outbox.
func (c *Client) Run(ctx context.Context) error {
	c.runCtx = ctx
	defer c.actions.Wait()
	b := DefaultBackoff()
	if c.opts.Backoff != nil {
		b = *c.opts.Backoff
	}
	for {
		start := time.Now()
		welcomed, err := c.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if welcomed && time.Since(start) >= stableSession {
			b.Reset()
		}
		if errors.Is(err, errCertRenewed) {
			c.log.Info("reconnecting with the renewed client certificate")
			continue
		}
		d := b.Next()
		c.log.Warn("control stream disconnected", "err", err, "retry_in", d.Round(time.Millisecond))
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// dial creates the gRPC client connection with the pinned mTLS configuration.
func (c *Client) dial() (*grpc.ClientConn, error) {
	cfg := c.opts.Config.Panel
	cert, err := c.opts.Store.TLSCertificate()
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	if cert.Leaf != nil && time.Now().After(cert.Leaf.NotAfter) {
		c.log.Error("client certificate expired; the agent must be re-enrolled", "not_after", cert.Leaf.NotAfter)
	}
	pool, err := c.opts.Store.PinnedPool(cfg.CAFingerprint)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(cfg.AgentEndpoint)
	if err != nil {
		return nil, fmt.Errorf("agent endpoint: %w", err)
	}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   host,
	}
	dialOpts := append([]grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time: KeepaliveInterval, Timeout: KeepaliveTimeout, PermitWithoutStream: true,
		}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(8 << 20)),
	}, c.opts.DialOptions...)
	return grpc.NewClient(cfg.AgentEndpoint, dialOpts...)
}

// session is one connection lifetime. It reports whether Welcome was received.
func (c *Client) session(ctx context.Context) (bool, error) {
	cc, err := c.dial()
	if err != nil {
		return false, err
	}
	defer cc.Close()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	stream, err := agentv1.NewAgentGatewayServiceClient(cc).Control(ctx)
	if err != nil {
		return false, fmt.Errorf("open control stream: %w", err)
	}

	caps := c.opts.Capabilities
	if caps == nil {
		caps = CapabilitiesFromPolicy(c.opts.Config.Policy)
	}
	hello := &agentv1.Hello{
		AgentVersion: c.opts.Version,
		Capabilities: caps,
		AgentTime:    timestamppb.Now(),
		Inventory:    c.opts.Inventory(ctx),
		// Lets the panel tell whether signed actions are accepted at the
		// measured clock offset (clock.max_correction_seconds).
		ClockMaxCorrectionSeconds: proto.Uint32(uint32(max(c.opts.Config.Clock.MaxCorrectionSeconds, 0))), // #nosec G115 -- validated 0..86400
	}
	helloMsg := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Hello{Hello: hello}}
	protosafe.FixUTF8(helloMsg) // inventory text comes from the host
	if err := stream.Send(helloMsg); err != nil {
		if errors.Is(err, io.EOF) {
			// The panel closed the stream; the reason is in the status that
			// Recv returns (e.g. PermissionDenied for a revoked certificate).
			if _, rerr := stream.Recv(); rerr != nil {
				err = rerr
			}
		}
		return false, c.describeStreamError(fmt.Errorf("send hello: %w", err))
	}

	welcome, err := c.awaitWelcome(ctx, cancel, stream)
	if err != nil {
		return false, c.describeStreamError(err)
	}
	s := &session{
		client: c,
		cc:     cc,
		stream: stream,
		ctx:    ctx,
		cancel: cancel,
		out:    make(chan outboundMessage, 64),
		gen:    c.gens.Next(),
	}
	interval := s.applyWelcome(welcome)

	// Results stored while disconnected go out first, before writeLoop starts
	// and before c.cur / OnWelcome expose the session to concurrent senders
	// (so s.out cannot fill before writeLoop drains it).
	if err := s.flushOutbox(); err != nil {
		cancel(err)
		s.requeueUnsent()
		return true, err
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.writeLoop() }()
	c.deliverMu.Lock()
	c.cur = s
	c.deliverMu.Unlock()
	if c.opts.OnWelcome != nil {
		go c.opts.OnWelcome(ctx)
	}
	go func() { defer wg.Done(); s.heartbeatLoop(interval) }()
	if c.opts.Metrics != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.metricsLoop(c.metricsPeriod(welcome)) }()
	}

	err = s.readLoop()
	cancel(err)
	// From here on, results go to the outbox instead of this session.
	c.deliverMu.Lock()
	c.cur = nil
	c.deliverMu.Unlock()
	wg.Wait()
	s.requeueUnsent()
	return true, err
}

// deliver sends a message of an action (progress or result) over the current
// session. A result that cannot be queued because no session is up is stored
// in the outbox (unless it carries a secret); progress is dropped.
func (c *Client) deliver(m *agentv1.AgentMessage) {
	c.deliverMsg(m, false)
}

func (c *Client) deliverMsg(m *agentv1.AgentMessage, sensitive bool) {
	c.deliverMu.RLock()
	s := c.cur
	ok := s != nil && s.sendMsg(m, sensitive)
	c.deliverMu.RUnlock()
	if !ok {
		c.storeResult(m.GetActionResult(), sensitive)
	}
}

// storeResult puts an undeliverable result into the outbox. Secret-bearing
// results are never persisted to disk and are dropped with a warning.
func (c *Client) storeResult(res *agentv1.ActionResult, sensitive bool) {
	if res == nil {
		return
	}
	if sensitive || k8sprovactions.ContainsSecret(res) {
		c.log.Warn("dropping secret action result: panel unreachable (never persisted to outbox)", "action_id", res.GetActionId())
		return
	}
	if c.opts.Outbox == nil {
		c.log.Warn("action result lost: panel unreachable and no outbox configured", "action_id", res.GetActionId())
		return
	}
	if err := c.opts.Outbox.Put(res); err != nil {
		if errors.Is(err, ErrSecretResult) {
			c.log.Warn("dropping secret action result: panel unreachable (never persisted to outbox)", "action_id", res.GetActionId())
			return
		}
		c.log.Error("store action result in outbox", "action_id", res.GetActionId(), "err", err)
		return
	}
	c.log.Info("panel unreachable, action result stored in outbox", "action_id", res.GetActionId())
}

// describeStreamError logs a hint when the panel refuses the agent identity:
// the certificate was revoked (server deleted) or is unknown, so reconnecting
// cannot succeed until the agent is enrolled again.
func (c *Client) describeStreamError(err error) error {
	if status.Code(err) == codes.PermissionDenied {
		c.log.Error("panel rejected the agent certificate; the server was probably deleted - re-enroll with \"zenitdeck-agent enroll --force\"",
			"err", err)
	}
	return err
}

// metricsPeriod returns the send interval announced by the panel, falling back
// to the local configuration.
func (c *Client) metricsPeriod(w *agentv1.Welcome) time.Duration {
	if d := time.Duration(w.GetMetricsIntervalSeconds()) * time.Second; d > 0 {
		return d
	}
	if c.opts.MetricsInterval > 0 {
		return c.opts.MetricsInterval
	}
	return time.Duration(config.DefaultMetricsIntervalSeconds) * time.Second
}

func (c *Client) awaitWelcome(ctx context.Context, cancel context.CancelCauseFunc, stream agentv1.AgentGatewayService_ControlClient) (*agentv1.Welcome, error) {
	timeout := c.opts.WelcomeTimeout
	if timeout == 0 {
		timeout = DefaultWelcomeTimeout
	}
	timer := time.AfterFunc(timeout, func() { cancel(errors.New("timeout waiting for welcome")) })
	defer timer.Stop()
	msg, err := stream.Recv()
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("receive welcome: %w", err)
	}
	w := msg.GetWelcome()
	if w == nil {
		return nil, fmt.Errorf("expected welcome, got %T", msg.GetMsg())
	}
	c.mu.Lock()
	ownID := c.identity.AgentID
	c.mu.Unlock()
	if w.GetAgentId() != ownID {
		return nil, fmt.Errorf("panel identifies this agent as %q, expected %q", w.GetAgentId(), ownID)
	}
	return w, nil
}

// updateSigningKeys verifies a signed key set against the currently trusted
// keys (SECURITY.md 4.2: new keys are signed with an old key), installs it and
// persists it. Sets that fail verification, are addressed to another agent or
// are older than the last accepted set are rejected and logged.
func (c *Client) updateSigningKeys(sk *agentv1.SignedKeySet, source string) {
	if sk == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	set, err := c.keys.VerifyKeySet(sk, c.identity.AgentID)
	if err != nil {
		c.log.Error("rejecting signing keys from panel", "source", source, "key_id", sk.GetKeyId(), "err", err)
		return
	}
	issued := set.GetIssuedAt().AsTime()
	if issued.Before(c.identity.SigningKeysIssuedAt) {
		c.log.Error("rejecting outdated signing keys from panel", "source", source,
			"issued_at", issued, "accepted_issued_at", c.identity.SigningKeysIssuedAt)
		return
	}
	keys := set.GetKeys()
	changed := !signingKeysEqual(c.identity.Proto(), keys)
	id := c.identity
	id.SigningKeysIssuedAt = issued
	if changed {
		if err := c.keys.SetKeys(keys); err != nil {
			c.log.Error("rejecting invalid signing keys from panel", "source", source, "err", err)
			return
		}
		id.SigningKeys = identity.SigningKeysFromProto(keys)
	}
	if err := c.opts.Store.SaveIdentity(id); err != nil {
		c.log.Error("persist signing keys", "err", err)
	}
	c.identity = id
	if !changed {
		return
	}
	ids := make([]string, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.GetKeyId())
	}
	c.log.Warn("action signing keys updated", "source", source, "key_ids", ids, "signed_by", sk.GetKeyId())
}

func signingKeysEqual(a, b []*agentv1.SigningKey) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[string][]byte, len(a))
	for _, k := range a {
		m[k.GetKeyId()] = k.GetPublicKey()
	}
	for _, k := range b {
		if pk, ok := m[k.GetKeyId()]; !ok || string(pk) != string(k.GetPublicKey()) {
			return false
		}
	}
	return true
}

type outboundMessage struct {
	msg       *agentv1.AgentMessage
	sensitive bool
}

// session holds the per-connection state.
type session struct {
	client *Client
	// cc is the connection of the control stream; data streams are opened
	// on it and end with the session.
	cc     *grpc.ClientConn
	stream agentv1.AgentGatewayService_ControlClient
	ctx    context.Context
	cancel context.CancelCauseFunc
	out    chan outboundMessage
	// failed is the message whose Send failed (written by writeLoop only).
	failed *outboundMessage
	// gen is the connection generation of this session (package conngen).
	gen uint64
}

// flushOutbox sends the stored results directly on the stream and removes
// each one after it was handed to the transport, then reports results that
// were dropped because the outbox was full. It must run before writeLoop.
func (s *session) flushOutbox() error {
	c := s.client
	ob := c.opts.Outbox
	if ob == nil {
		return nil
	}
	entries, err := ob.Entries()
	if err != nil {
		c.log.Error("read outbox", "err", err)
		return nil
	}
	for _, e := range entries {
		stored := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionResult{ActionResult: e.Result}}
		protosafe.FixUTF8(stored)
		if err := s.stream.Send(stored); err != nil {
			return fmt.Errorf("send stored result: %w", err)
		}
		if err := ob.Remove(e.Name); err != nil {
			c.log.Error("remove delivered result from outbox", "file", e.Name, "err", err)
		}
	}
	if len(entries) > 0 {
		c.log.Info("delivered stored action results", "count", len(entries))
	}
	if n := ob.TakeDropped(); n > 0 {
		droppedMsg := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: &agentv1.Event{
			Kind:       "results_dropped",
			Message:    fmt.Sprintf("%d action results dropped while the panel was unreachable (outbox full)", n),
			Attributes: map[string]string{"count": fmt.Sprint(n)},
			Time:       timestamppb.New(c.clock.Now()),
		}}}
		protosafe.FixUTF8(droppedMsg)
		if err := s.stream.Send(droppedMsg); err != nil {
			ob.restoreDropped(n)
			return fmt.Errorf("send results_dropped event: %w", err)
		}
	}
	return nil
}

// send queues a message for the writer; it gives up when the session ends.
func (s *session) send(m *agentv1.AgentMessage) bool {
	return s.sendMsg(m, false)
}

func (s *session) sendMsg(m *agentv1.AgentMessage, sensitive bool) bool {
	select {
	case s.out <- outboundMessage{msg: m, sensitive: sensitive}:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *session) writeLoop() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case om := <-s.out:
			// A string field with invalid UTF-8 (local text the agent does
			// not control) would fail the marshal and tear down the whole
			// connection; the message is owned by the writer now.
			protosafe.FixUTF8(om.msg)
			if err := s.stream.Send(om.msg); err != nil {
				failed := om
				s.failed = &failed
				s.cancel(fmt.Errorf("send: %w", err))
				return
			}
		}
	}
}

// metricsLoop flushes the metrics buffer right after the Welcome (backlog
// collected while disconnected, in batches of at most MetricsBatchMax) and then
// once per period until the session ends.
func (s *session) metricsLoop(period time.Duration) {
	c := s.client
	if !s.flushMetrics() {
		return
	}
	if dropped := c.opts.Metrics.Dropped(); dropped > c.reportedDrops {
		n := dropped - c.reportedDrops
		c.log.Warn("metric samples dropped while disconnected (buffer full)", "count", n)
		if s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: &agentv1.Event{
			Kind:       "metrics_dropped",
			Message:    fmt.Sprintf("%d metric samples dropped while the panel was unreachable", n),
			Attributes: map[string]string{"count": fmt.Sprint(n)},
			Time:       timestamppb.New(c.clock.Now()),
		}}}) {
			c.reportedDrops = dropped
		}
	}
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		if !s.flushMetrics() {
			return
		}
	}
}

// flushMetrics queues all buffered samples for sending. It reports false when
// the session ended; samples that could not be queued are put back.
func (s *session) flushMetrics() bool {
	c := s.client
	maxBatch := c.opts.MetricsBatchMax
	if maxBatch <= 0 {
		maxBatch = config.DefaultMetricsBatchMaxSamples
	}
	for {
		batch := c.opts.Metrics.Drain(maxBatch)
		if len(batch) == 0 {
			return true
		}
		if !s.send(metrics.NewBatchMessage(batch)) {
			c.opts.Metrics.Requeue(batch)
			return false
		}
	}
}

// requeueUnsent returns metric samples that were queued but never handed to
// the transport back to the buffer and stores such action results in the
// outbox, so both are sent on the next connection. It must only be called
// after all producers and the writer have stopped (or switched to the
// outbox).
func (s *session) requeueUnsent() {
	var samples []*agentv1.MetricSample
	take := func(om outboundMessage) {
		samples = append(samples, om.msg.GetMetrics().GetSamples()...)
		s.client.storeResult(om.msg.GetActionResult(), om.sensitive)
	}
	if s.failed != nil {
		take(*s.failed)
	}
drain:
	for {
		select {
		case om := <-s.out:
			take(om)
		default:
			break drain
		}
	}
	if len(samples) > 0 && s.client.opts.Metrics != nil {
		s.client.opts.Metrics.Requeue(samples)
	}
}

func (s *session) applyWelcome(w *agentv1.Welcome) time.Duration {
	c := s.client
	offset := time.Duration(0)
	if w.GetPanelTime() != nil {
		offset = time.Until(w.GetPanelTime().AsTime())
	}
	c.clock.SetOffset(offset)
	if offset > ClockSkewWarning || offset < -ClockSkewWarning {
		msg := fmt.Sprintf("local clock deviates from panel clock by %s", offset.Round(time.Millisecond))
		corrected := c.clock.ActionCorrected()
		if !corrected {
			msg += fmt.Sprintf("; more than the maximum correction of %s, signed actions are checked against the local clock and will be refused until it is fixed", c.clock.MaxCorrection())
		}
		c.log.Warn("local clock deviates from panel clock", "offset", offset.Round(time.Millisecond), "actions_corrected", corrected)
		s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: &agentv1.Event{
			Kind:       "clock_skew",
			Message:    msg,
			Attributes: map[string]string{"offset_ms": fmt.Sprint(offset.Milliseconds()), "actions_corrected": strconv.FormatBool(corrected)},
			Time:       timestamppb.New(c.clock.Now()),
		}}})
	}
	c.updateSigningKeys(w.GetSignedSigningKeys(), "welcome")
	interval := time.Duration(w.GetHeartbeatIntervalSeconds()) * time.Second
	if interval <= 0 {
		interval = DefaultHeartbeatInterval
	}
	c.log.Info("connected to panel", "endpoint", c.opts.Config.Panel.AgentEndpoint,
		"heartbeat_interval", interval, "clock_offset", offset.Round(time.Millisecond))
	return interval
}

func (s *session) heartbeatLoop(interval time.Duration) {
	c := s.client
	t := time.NewTicker(interval)
	defer t.Stop()
	s.maybeRenew()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		c.mu.Lock()
		c.heartbeatSq++
		seq := c.heartbeatSq
		c.mu.Unlock()
		if !s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Heartbeat{Heartbeat: &agentv1.Heartbeat{
			Seq: seq, AgentTime: timestamppb.Now(),
		}}}) {
			return
		}
		s.maybeRenew()
	}
}

// maybeRenew sends a CertificateRequest once two thirds of the certificate
// lifetime have passed. The CSR uses the existing key.
func (s *session) maybeRenew() {
	c := s.client
	cert, err := c.opts.Store.LoadCertificate()
	if err != nil {
		c.log.Error("load client certificate", "err", err)
		return
	}
	now := time.Now()
	if !identity.RenewalDue(cert.NotBefore, cert.NotAfter, now) {
		return
	}
	c.mu.Lock()
	if !c.lastCSR.IsZero() && now.Sub(c.lastCSR) < RenewalRetry {
		c.mu.Unlock()
		return
	}
	c.lastCSR = now
	agentID := c.identity.AgentID
	c.mu.Unlock()

	key, err := c.opts.Store.LoadKey()
	if err != nil {
		c.log.Error("load private key", "err", err)
		return
	}
	csr, err := identity.CreateCSR(key, agentID)
	if err != nil {
		c.log.Error("create renewal CSR", "err", err)
		return
	}
	c.log.Info("requesting certificate renewal", "not_after", cert.NotAfter)
	s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_CertificateRequest{CertificateRequest: &agentv1.CertificateRequest{CsrPem: csr}}})
}

func (s *session) readLoop() error {
	for {
		msg, err := s.stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("panel closed the stream")
			}
			if cause := context.Cause(s.ctx); cause != nil {
				return cause
			}
			return err
		}
		switch m := msg.GetMsg().(type) {
		case *agentv1.PanelMessage_Action:
			s.handleAction(m.Action)
		case *agentv1.PanelMessage_Cancel:
			s.client.cancelAction(m.Cancel.GetActionId())
		case *agentv1.PanelMessage_CertificateRenewal:
			if s.client.handleRenewal(m.CertificateRenewal) {
				// Running actions continue; their results go to the next
				// session or the outbox.
				s.cancel(errCertRenewed)
			}
		case *agentv1.PanelMessage_SigningKeysUpdate:
			s.client.updateSigningKeys(m.SigningKeysUpdate.GetSignedSigningKeys(), "signing_keys_update")
		case *agentv1.PanelMessage_OpenStream:
			s.handleOpenStream(m.OpenStream)
		case *agentv1.PanelMessage_Welcome:
			s.client.log.Warn("ignoring unexpected second welcome")
		default:
			s.client.log.Debug("ignoring unknown panel message", "type", fmt.Sprintf("%T", m))
		}
	}
}

// handleAction verifies the action synchronously (so nonce bookkeeping is
// ordered) and executes accepted actions asynchronously.
func (s *session) handleAction(sa *agentv1.SignedAction) {
	c := s.client
	acc, env, err := c.verifier.Verify(sa)
	if err != nil {
		reason := err.Error()
		var re *actions.RejectError
		if errors.As(err, &re) {
			reason = re.Reason
		}
		c.log.Warn("action rejected",
			"action_id", env.GetActionId(), "kind", kindOf(env), "requested_by", env.GetRequestedBy(),
			"audit_id", env.GetAuditId(), "key_id", sa.GetKeyId(), "reason", reason, "err", err)
		s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{
			ActionId: env.GetActionId(), Status: agentv1.AckStatus_ACK_STATUS_REJECTED, Reason: reason,
		}}})
		return
	}
	e := acc.Envelope
	log := c.log.With("action_id", e.GetActionId(), "kind", acc.Kind, "requested_by", e.GetRequestedBy(), "audit_id", e.GetAuditId())

	select {
	case c.actionSem <- struct{}{}:
	default:
		log.Warn("action rejected: concurrency limit reached", "max_concurrent", cap(c.actionSem))
		s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{
			ActionId: e.GetActionId(), Status: agentv1.AckStatus_ACK_STATUS_REJECTED, Reason: "too many concurrent actions",
		}}})
		return
	}

	// The action outlives the connection; its result is delivered over the
	// session that is up when it finishes, or stored in the outbox (unless it
	// contains a secret). The context carries the generation of the session
	// the action arrived on.
	actx, acancel := context.WithCancel(conngen.WithGeneration(c.runCtx, s.gen))
	c.mu.Lock()
	c.running[e.GetActionId()] = acancel
	c.mu.Unlock()

	log.Info("action accepted")
	s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{
		ActionId: e.GetActionId(), Status: agentv1.AckStatus_ACK_STATUS_ACCEPTED,
	}}})

	c.actions.Add(1)
	go func() {
		defer c.actions.Done()
		defer func() {
			<-c.actionSem
			acancel()
			c.mu.Lock()
			delete(c.running, e.GetActionId())
			c.mu.Unlock()
		}()
		start := time.Now()
		progress := func(msg string, pct uint32) {
			c.deliver(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionProgress{ActionProgress: &agentv1.ActionProgress{
				ActionId: e.GetActionId(), Message: msg, Percent: pct,
			}}})
		}
		res := actions.Execute(actx, acc, progress)
		sensitive := k8sprovactions.ContainsSecret(res)
		if checker, ok := acc.Handler.(secretResultChecker); ok && checker.ContainsSecret(res) {
			sensitive = true
		}
		attrs := []any{"status", res.GetStatus().String(), "duration", time.Since(start).Round(time.Millisecond)}
		if res.GetError() != "" {
			attrs = append(attrs, "error", res.GetError())
		}
		if res.GetStatus() == agentv1.ResultStatus_RESULT_STATUS_OK {
			log.Info("action finished", attrs...)
		} else {
			log.Warn("action finished", attrs...)
		}
		c.deliverMsg(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionResult{ActionResult: res}}, sensitive)
	}()
}

// handleOpenStream verifies the stream authorization synchronously (so nonce
// bookkeeping stays ordered, as in handleAction) and opens the data stream on
// the session's connection. The ActionAck for the authorization action goes
// out on the control stream; data streams end with the session.
func (s *session) handleOpenStream(req *agentv1.OpenStream) {
	c := s.client
	if c.opts.Streams == nil {
		// The envelope is decoded unverified only to reference the action
		// in the rejection.
		var env agentv1.ActionEnvelope
		actionID := ""
		if err := proto.Unmarshal(req.GetAuthorization().GetPayload(), &env); err == nil {
			actionID = env.GetActionId()
		}
		s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{
			ActionId: actionID, Status: agentv1.AckStatus_ACK_STATUS_REJECTED, Reason: "data streams not supported",
		}}})
		return
	}
	verify := func(sa *agentv1.SignedAction) (*agentv1.ActionEnvelope, error) {
		acc, env, err := c.verifier.Verify(sa)
		if err != nil {
			var re *actions.RejectError
			if errors.As(err, &re) {
				return env, errors.New(re.Reason)
			}
			return env, err
		}
		return acc.Envelope, nil
	}
	ack, err := c.opts.Streams.Open(s.ctx, s.cc, req, verify)
	if err != nil {
		c.log.Warn("stream rejected", "stream_id", req.GetStreamId(), "purpose", req.GetPurpose().String(),
			"action_id", ack.GetActionId(), "err", err)
	} else {
		c.log.Info("stream opened", "stream_id", req.GetStreamId(), "purpose", req.GetPurpose().String(),
			"action_id", ack.GetActionId())
	}
	s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: ack}})
}

// SendEvent queues an agent event on the current control stream. It reports
// false (and drops the event) while the panel is unreachable; events are
// observations, not results, and are not stored in the outbox.
func (c *Client) SendEvent(ev *agentv1.Event) bool {
	if ev.GetTime() == nil {
		ev.Time = timestamppb.New(c.clock.Now())
	}
	c.deliverMu.RLock()
	defer c.deliverMu.RUnlock()
	s := c.cur
	return s != nil && s.send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: ev}})
}

func kindOf(env *agentv1.ActionEnvelope) string {
	if env == nil {
		return ""
	}
	return actions.Kind(env)
}

func (c *Client) cancelAction(id string) {
	c.mu.Lock()
	cancel := c.running[id]
	c.mu.Unlock()
	if cancel == nil {
		c.log.Debug("cancel for unknown or finished action", "action_id", id)
		return
	}
	c.log.Info("canceling action", "action_id", id)
	cancel()
}

// handleRenewal validates and stores a renewed client certificate and reports
// whether it was stored; the caller then ends the session so that the next
// connection uses it. A CA bundle in the renewal is only stored if it still
// contains the pinned CA.
func (c *Client) handleRenewal(r *agentv1.CertificateRenewal) bool {
	if err := c.storeRenewal(r); err != nil {
		c.log.Error("rejecting certificate renewal", "err", err)
		return false
	}
	return true
}

func (c *Client) storeRenewal(r *agentv1.CertificateRenewal) error {
	st := c.opts.Store
	fp := c.opts.Config.Panel.CAFingerprint
	key, err := st.LoadKey()
	if err != nil {
		return err
	}
	cert, err := identity.ParseClientCertificate(r.GetCertificatePem(), key)
	if err != nil {
		return err
	}
	// Trust anchors: the pinned CA from the new bundle if one is supplied
	// (it must still contain the pinned CA), otherwise from the stored bundle.
	var (
		roots  *x509.CertPool
		bundle []*x509.Certificate
	)
	if len(r.GetCaBundlePem()) > 0 {
		if bundle, err = security.ParseCertificatesPEM(r.GetCaBundlePem()); err != nil {
			return fmt.Errorf("CA bundle: %w", err)
		}
		if roots, err = identity.PinnedPool(bundle, fp); err != nil {
			return err
		}
	} else if roots, err = st.PinnedPool(fp); err != nil {
		return err
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("renewed certificate not issued by the pinned CA: %w", err)
	}
	c.mu.Lock()
	agentID := c.identity.AgentID
	c.mu.Unlock()
	if cert.Subject.CommonName != agentID {
		return fmt.Errorf("renewed certificate is for %q, not %q", cert.Subject.CommonName, agentID)
	}
	if bundle != nil {
		if err := st.SaveCABundle(r.GetCaBundlePem()); err != nil {
			return err
		}
	}
	if err := st.SaveCertificate(r.GetCertificatePem()); err != nil {
		return err
	}
	c.mu.Lock()
	c.lastCSR = time.Time{}
	c.mu.Unlock()
	c.log.Info("client certificate renewed; reconnecting with it", "not_after", cert.NotAfter)
	return nil
}
