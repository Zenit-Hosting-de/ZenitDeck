// Package gateway implements the mTLS agent gateway: it accepts agent control
// streams, keeps a registry of connected agents and dispatches signed actions.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/logthrottle"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors returned by Execute.
var (
	ErrNotConnected = errors.New("agent not connected")
	ErrRejected     = errors.New("action rejected by agent")
	ErrDisconnected = errors.New("agent disconnected before completing the action")
)

// Causes of closed control streams; they map to the reason label of
// zenitdeck_agent_disconnects_total.
var (
	errHeartbeatTimeout = errors.New("heartbeat timeout")
	errReplaced         = errors.New("replaced by new connection")
	errShutdown         = errors.New("panel shutting down")
	errRevoked          = errors.New("disconnected by the panel")
	errPanic            = errors.New("internal error while handling an agent message")
)

// Default renewal policy (config agent.renewal_*).
const (
	DefaultRenewalFraction    = 2.0 / 3.0
	DefaultRenewalSlack       = time.Hour
	DefaultRenewalMinInterval = time.Hour
	DefaultEventLogPerMinute  = 30
)

// Options configures the gateway.
type Options struct {
	Hostnames         []string
	HeartbeatInterval time.Duration
	MetricsInterval   time.Duration
	MissedHeartbeats  int
	CertValidity      time.Duration
	ActionTTL         time.Duration
	HelloTimeout      time.Duration
	// Metrics stores MetricsBatch messages of agents; nil drops them.
	Metrics MetricsIngester
	// MetricsIngestTimeout bounds the storage of one MetricsBatch.
	MetricsIngestTimeout time.Duration

	// RenewalFraction of the lifetime of the connected certificate must have
	// passed (minus RenewalSlack) before a renewal is issued.
	RenewalFraction float64
	RenewalSlack    time.Duration
	// RenewalMinInterval is the minimum time between two certificates of one agent.
	RenewalMinInterval time.Duration
	// EventLogPerMinute bounds the logged agent events per connection.
	EventLogPerMinute int

	// Audit records agent-originated changes (certificate renewals); nil
	// disables auditing (tests only).
	Audit *audit.Logger
	// Telemetry records the gateway metrics; nil discards them.
	Telemetry *telemetry.Metrics
}

// MetricsIngester stores agent metrics (implemented by *metrics.Ingester).
type MetricsIngester interface {
	Ingest(ctx context.Context, serverID uuid.UUID, batch *agentv1.MetricsBatch) (metrics.Result, error)
}

// Gateway is the agent gateway.
type Gateway struct {
	agentv1.UnimplementedAgentGatewayServiceServer

	pool   *pgxpool.Pool
	q      *sqlc.Queries
	ca     *pki.CA
	signer *keystore.Signer
	log    *slog.Logger
	opts   Options

	tm  *telemetry.Metrics
	now func() time.Time

	mu      sync.RWMutex
	conns   map[uuid.UUID]*conn
	closing bool // set by Shutdown; new streams are refused

	certMu     sync.Mutex
	serverCert *tls.Certificate
}

// New creates a gateway.
func New(pool *pgxpool.Pool, ca *pki.CA, signer *keystore.Signer, log *slog.Logger, opts Options) *Gateway {
	if opts.HelloTimeout == 0 {
		opts.HelloTimeout = 30 * time.Second
	}
	if opts.MissedHeartbeats == 0 {
		opts.MissedHeartbeats = 3
	}
	if opts.MetricsIngestTimeout == 0 {
		opts.MetricsIngestTimeout = 10 * time.Second
	}
	if opts.RenewalFraction == 0 {
		opts.RenewalFraction = DefaultRenewalFraction
	}
	if opts.RenewalMinInterval == 0 {
		opts.RenewalMinInterval = DefaultRenewalMinInterval
	}
	if opts.EventLogPerMinute == 0 {
		opts.EventLogPerMinute = DefaultEventLogPerMinute
	}
	return &Gateway{pool: pool, q: sqlc.New(pool), ca: ca, signer: signer, log: log, opts: opts,
		tm: telemetry.Discard(opts.Telemetry), now: time.Now, conns: map[uuid.UUID]*conn{}}
}

// TLSConfig returns the server TLS configuration: TLS 1.3 only, client certificate
// from the internal CA required.
func (g *Gateway) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      g.ca.Pool(),
		GetCertificate: g.getCertificate,
		NextProtos:     []string{"h2"},
	}
}

func (g *Gateway) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	g.certMu.Lock()
	defer g.certMu.Unlock()
	if g.serverCert == nil || time.Until(g.serverCert.Leaf.NotAfter) < 30*24*time.Hour {
		c, err := g.ca.IssueServerCert(g.opts.Hostnames, 365*24*time.Hour)
		if err != nil {
			return nil, err
		}
		g.serverCert = &c
	}
	return g.serverCert, nil
}

// GRPCServer returns a gRPC server with the gateway registered.
func (g *Gateway) GRPCServer() *grpc.Server {
	s := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(g.TLSConfig())),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
		grpc.MaxRecvMsgSize(8<<20),
	)
	agentv1.RegisterAgentGatewayServiceServer(s, g)
	return s
}

// Start marks all servers offline (single instance) and runs the liveness checker until ctx ends.
func (g *Gateway) Start(ctx context.Context) error {
	if err := g.q.SetAllServersOffline(ctx); err != nil {
		return err
	}
	go g.livenessLoop(ctx)
	return nil
}

func (g *Gateway) livenessLoop(ctx context.Context) {
	t := time.NewTicker(g.opts.HeartbeatInterval)
	defer t.Stop()
	limit := g.opts.HeartbeatInterval * time.Duration(g.opts.MissedHeartbeats)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.mu.RLock()
			var stale []*conn
			for _, c := range g.conns {
				if time.Since(c.lastSeen()) > limit {
					stale = append(stale, c)
				}
			}
			g.mu.RUnlock()
			for _, c := range stale {
				g.log.Warn("agent missed heartbeats, closing connection", "agent_id", c.agentID)
				g.tm.AgentHeartbeatTimeouts.Inc()
				c.close(errHeartbeatTimeout)
			}
		}
	}
}

// IsConnected reports whether the agent currently has a control stream.
func (g *Gateway) IsConnected(agentID uuid.UUID) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.conns[agentID]
	return ok
}

// Capabilities returns the capabilities announced by a connected agent.
func (g *Gateway) Capabilities(agentID uuid.UUID) (*agentv1.Capabilities, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	c, ok := g.conns[agentID]
	if !ok {
		return nil, false
	}
	return c.caps, true
}

// Disconnect closes the control stream of an agent (e.g. after revocation).
func (g *Gateway) Disconnect(agentID uuid.UUID, reason string) {
	g.mu.RLock()
	c := g.conns[agentID]
	g.mu.RUnlock()
	if c != nil {
		c.close(fmt.Errorf("%w: %s", errRevoked, reason))
	}
}

// Shutdown closes all control streams (agents reconnect to the next panel
// instance on their own) and refuses new ones. Call it before stopping the
// gRPC server so that every stream ends with a defined cause.
func (g *Gateway) Shutdown() {
	g.mu.Lock()
	g.closing = true
	conns := make([]*conn, 0, len(g.conns))
	for _, c := range g.conns {
		conns = append(conns, c)
	}
	g.mu.Unlock()
	for _, c := range conns {
		c.close(errShutdown)
	}
}

// ConnectedAgents returns the number of open control streams.
func (g *Gateway) ConnectedAgents() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.conns)
}

// PushSigningKeys sends the current action signing keys (signed with the
// active key) to every connected agent, e.g. after a key rotation step.
func (g *Gateway) PushSigningKeys() int {
	g.mu.RLock()
	conns := make([]*conn, 0, len(g.conns))
	for _, c := range g.conns {
		conns = append(conns, c)
	}
	g.mu.RUnlock()
	sent := 0
	now := g.now()
	for _, c := range conns {
		set, err := g.signer.SignKeySet(c.agentID.String(), now)
		if err != nil {
			g.log.Error("sign key set", "agent_id", c.agentID, "err", err)
			continue
		}
		if c.enqueue(&agentv1.PanelMessage{Msg: &agentv1.PanelMessage_SigningKeysUpdate{SigningKeysUpdate: &agentv1.SigningKeysUpdate{
			SignedSigningKeys: set,
		}}}) {
			sent++
		}
	}
	return sent
}

// disconnectReason maps the cause of a closed stream to a metric label.
func disconnectReason(cause error) string {
	switch {
	case errors.Is(cause, errHeartbeatTimeout):
		return telemetry.DisconnectHeartbeatTimeout
	case errors.Is(cause, errReplaced):
		return telemetry.DisconnectReplaced
	case errors.Is(cause, errShutdown):
		return telemetry.DisconnectShutdown
	case errors.Is(cause, errRevoked):
		return telemetry.DisconnectRevoked
	case errors.Is(cause, errPanic):
		return telemetry.DisconnectPanic
	}
	return telemetry.DisconnectStreamClosed
}

// rejectConn counts a refused control stream.
func (g *Gateway) rejectConn(reason string) {
	g.tm.AgentConnections.WithLabelValues("rejected").Inc()
	g.tm.AgentConnectionsRejected.WithLabelValues(reason).Inc()
}

// Control implements the agent control stream.
func (g *Gateway) Control(stream agentv1.AgentGatewayService_ControlServer) error {
	ctx := stream.Context()
	id, err := g.identify(ctx)
	if err != nil {
		g.rejectConn(telemetry.RejectCertificate)
		g.log.Warn("agent connection rejected", "err", err)
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	agentID, serial := id.agentID, id.serial
	if id.kind != pki.KindNode {
		g.rejectConn(telemetry.RejectUnsupportedKind)
		return status.Error(codes.Unimplemented, "cluster agents are not supported yet")
	}
	log := g.log.With("agent_id", agentID, "cert_serial", serial)

	hello, err := recvHello(stream, g.opts.HelloTimeout)
	if err != nil {
		g.rejectConn(telemetry.RejectNoHello)
		log.Warn("agent did not send hello", "err", err)
		return status.Error(codes.InvalidArgument, "expected hello")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c := g.newConn(agentID, serial, id.cert, hello, cancel, ctx.Done())
	c.touch()

	invJSON, capsJSON, err := helloJSON(hello)
	if err != nil {
		g.rejectConn(telemetry.RejectInvalidHello)
		log.Warn("agent hello rejected", "err", err)
		return status.Error(codes.InvalidArgument, err.Error())
	}

	// The status write and the registration happen in one critical section
	// (the cleanup of a replaced connection writes "offline" under the same
	// lock), so the database status always matches the registered conn.
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		g.rejectConn(telemetry.RejectShutdown)
		return status.Error(codes.Unavailable, "panel shutting down")
	}
	n, err := g.q.SetServerOnline(ctx, sqlc.SetServerOnlineParams{
		ID: agentID, AgentVersion: truncate(hello.GetAgentVersion(), 64), Inventory: invJSON, Capabilities: capsJSON,
	})
	if err != nil {
		g.mu.Unlock()
		g.rejectConn(telemetry.RejectInternal)
		log.Error("mark server online", "err", err)
		return status.Error(codes.Internal, "internal error")
	}
	if n == 0 {
		// The server was deleted after identify() (DeleteServer revokes the
		// certificates and deletes the row in one transaction, then calls
		// Disconnect, which may have run before this registration).
		g.mu.Unlock()
		g.rejectConn(telemetry.RejectServerDeleted)
		log.Warn("agent connection rejected: server deleted")
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	if old := g.conns[agentID]; old != nil {
		old.close(errReplaced)
	}
	g.conns[agentID] = c
	g.tm.AgentsConnected.Set(float64(len(g.conns)))
	g.mu.Unlock()
	g.tm.AgentConnections.WithLabelValues("accepted").Inc()
	log.Info("agent connected", "version", hello.GetAgentVersion())

	defer func() {
		g.mu.Lock()
		if g.conns[agentID] == c {
			delete(g.conns, agentID)
			g.tm.AgentsConnected.Set(float64(len(g.conns)))
			// Use a fresh context: the stream context is already canceled.
			dbctx, dbcancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := g.q.SetServerOffline(dbctx, agentID); err != nil {
				log.Error("mark server offline", "err", err)
			}
			dbcancel()
		}
		g.mu.Unlock()
		c.failPending(ErrDisconnected)
		g.flushEventSummary(log, c, true)
		cause := context.Cause(ctx)
		g.tm.AgentDisconnects.WithLabelValues(disconnectReason(cause)).Inc()
		log.Info("agent disconnected", "reason", cause)
	}()

	now := g.now()
	keySet, err := g.signer.SignKeySet(agentID.String(), now)
	if err != nil {
		log.Error("sign key set", "err", err)
		return status.Error(codes.Internal, "internal error")
	}
	c.send <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId:                  agentID.String(),
		PanelTime:                timestamppb.New(now),
		HeartbeatIntervalSeconds: uint32(g.opts.HeartbeatInterval / time.Second),
		MetricsIntervalSeconds:   uint32(g.opts.MetricsInterval / time.Second),
		SignedSigningKeys:        keySet,
	}}}

	sendErr := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				sendErr <- nil
				return
			case m := <-c.send:
				if err := stream.Send(m); err != nil {
					cancel(err)
					sendErr <- err
					return
				}
			}
		}
	}()

	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			c.touch()
			if !g.safeHandle(ctx, log, c, msg) {
				// The connection was closed with errPanic; Control returns
				// through ctx.Done.
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		return status.Error(codes.Aborted, context.Cause(ctx).Error())
	case err := <-recvErr:
		cancel(err)
		return nil
	case err := <-sendErr:
		return err
	}
}

// newConn creates the registry entry of an identified agent.
func (g *Gateway) newConn(agentID uuid.UUID, serial string, cert *x509.Certificate, hello *agentv1.Hello, cancel context.CancelCauseFunc, done <-chan struct{}) *conn {
	return &conn{
		agentID: agentID, serial: serial, cert: cert, caps: hello.GetCapabilities(), version: hello.GetAgentVersion(),
		send: make(chan *agentv1.PanelMessage, 64), pending: map[string]chan outcome{}, cancel: cancel, done: done,
		events:     logthrottle.New(time.Minute, g.opts.EventLogPerMinute),
		renewWarns: logthrottle.New(time.Minute, 1),
		warns:      logthrottle.New(time.Minute, 1),
	}
}

// safeHandle handles one agent message. A panic (e.g. on an unexpected
// message shape) must not take down the panel and every other agent with it:
// it is logged with its stack and only this agent's stream is closed. It
// reports false in that case.
func (g *Gateway) safeHandle(ctx context.Context, log *slog.Logger, c *conn, msg *agentv1.AgentMessage) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic while handling agent message, closing the stream",
				"message", fmt.Sprintf("%T", msg.GetMsg()), "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			c.close(errPanic)
			ok = false
		}
	}()
	g.handle(ctx, log, c, msg)
	return true
}

func (g *Gateway) handle(ctx context.Context, log *slog.Logger, c *conn, msg *agentv1.AgentMessage) {
	switch m := msg.Msg.(type) {
	case *agentv1.AgentMessage_Heartbeat:
		if c.shouldPersistHeartbeat() {
			if err := g.q.TouchServer(ctx, c.agentID); err != nil {
				log.Warn("touch server", "err", err)
			}
		}
	case *agentv1.AgentMessage_Inventory:
		b, err := boundedJSON(m.Inventory, MaxInventoryBytes)
		if err != nil {
			log.Warn("inventory dropped", "err", err)
			return
		}
		if err := g.q.SetServerInventory(ctx, sqlc.SetServerInventoryParams{ID: c.agentID, Inventory: b}); err != nil {
			log.Warn("store inventory", "err", err)
		}
	case *agentv1.AgentMessage_ActionAck:
		id := m.ActionAck.GetActionId()
		known := c.isPending(id)
		if known && m.ActionAck.GetStatus() == agentv1.AckStatus_ACK_STATUS_REJECTED {
			known = c.resolve(id, outcome{err: fmt.Errorf("%w: %s", ErrRejected, m.ActionAck.GetReason())})
		}
		if !known {
			g.logUnknownAction(log, c, "action ack for unknown action", id, "status", m.ActionAck.GetStatus().String())
		}
	case *agentv1.AgentMessage_ActionResult:
		id := m.ActionResult.GetActionId()
		if !c.resolve(id, outcome{result: m.ActionResult}) {
			// E.g. a result delivered from the agent's outbox after a
			// reconnect, or after the request timed out in the panel.
			g.logUnknownAction(log, c, "action result for unknown action", id, "status", m.ActionResult.GetStatus().String())
		}
	case *agentv1.AgentMessage_ActionProgress:
		// Progress is surfaced to workflows in later milestones.
	case *agentv1.AgentMessage_Metrics:
		g.ingestMetrics(ctx, log, c, m.Metrics)
	case *agentv1.AgentMessage_Event:
		g.logAgentEvent(log, c, m.Event)
	case *agentv1.AgentMessage_CertificateRequest:
		g.renewCertificate(ctx, log, c, m.CertificateRequest.GetCsrPem())
	case *agentv1.AgentMessage_Hello:
		log.Warn("unexpected second hello")
	}
}

// ingestMetrics stores a metrics batch of the connected agent. The server id is
// the authenticated agent id, never a value from the message.
func (g *Gateway) ingestMetrics(ctx context.Context, log *slog.Logger, c *conn, batch *agentv1.MetricsBatch) {
	if g.opts.Metrics == nil {
		return
	}
	ictx, cancel := context.WithTimeout(ctx, g.opts.MetricsIngestTimeout)
	defer cancel()
	start := time.Now()
	res, err := g.opts.Metrics.Ingest(ictx, c.agentID, batch)
	telemetry.ObserveDuration(g.tm.IngestDuration, start)
	n := len(batch.GetSamples())
	rejectBatch := func(reason, result string) {
		g.tm.MetricsBatchesRejected.WithLabelValues(reason).Inc()
		g.tm.MetricsBatches.WithLabelValues(result).Inc()
		g.tm.MetricsSamples.WithLabelValues("rejected").Add(float64(n))
		g.tm.MetricSamplesRejected.Add(float64(n))
	}
	// Rejected samples inside an accepted batch are logged (throttled) by
	// the ingester; whole batches are logged here, at most once per minute.
	switch {
	case errors.Is(err, metrics.ErrRateLimited):
		rejectBatch(telemetry.BatchRateLimited, telemetry.BatchRateLimited)
		g.warnThrottled(log, c, "metrics batch rejected", "err", err, "samples", n)
	case errors.Is(err, metrics.ErrBatchTooLarge):
		rejectBatch(telemetry.BatchTooLarge, telemetry.BatchTooLarge)
		g.warnThrottled(log, c, "metrics batch rejected", "err", err, "samples", n)
	case err != nil:
		rejectBatch(telemetry.BatchDBError, telemetry.BatchError)
		if ctx.Err() == nil {
			log.Warn("store metrics", "err", err)
		}
	default:
		g.tm.MetricsBatches.WithLabelValues(telemetry.BatchAccepted).Inc()
		g.tm.MetricsSamples.WithLabelValues("accepted").Add(float64(res.Accepted))
		g.tm.MetricsSamples.WithLabelValues("rejected").Add(float64(res.Rejected))
		g.tm.MetricSamplesRejected.Add(float64(res.Rejected))
	}
}

// warnThrottled logs a warning caused by agent input at most once per minute
// and connection, with the number of suppressed warnings.
func (g *Gateway) warnThrottled(log *slog.Logger, c *conn, msg string, args ...any) {
	if ok, suppressed, _ := c.warns.Allow(g.now(), 0); ok {
		log.Warn(msg, append(args, "suppressed", suppressed)...)
	}
}

// logUnknownAction records an ack or result whose action is not pending
// (anymore), at most once per minute and connection.
func (g *Gateway) logUnknownAction(log *slog.Logger, c *conn, msg, actionID string, args ...any) {
	if ok, suppressed, _ := c.unknown().Allow(g.now(), 0); ok {
		log.Info(msg, append([]any{"action_id", truncate(actionID, 64), "suppressed", suppressed}, args...)...)
	}
}

// logAgentEvent logs an agent Event within the per-connection budget
// (agent.event_log_per_minute). Excess events are counted and summarized in
// one "agent events suppressed" record once the minute is over (or when the
// agent disconnects).
func (g *Gateway) logAgentEvent(log *slog.Logger, c *conn, ev *agentv1.Event) {
	now := g.now()
	g.flushEventSummary(log, c, false)
	if ok, _, _ := c.events.Allow(now, 0); ok {
		logEvent(log, ev)
	}
}

func (g *Gateway) flushEventSummary(log *slog.Logger, c *conn, force bool) {
	if ok, n, _ := c.events.Due(g.now(), force); ok {
		log.Warn("agent events suppressed", "count", n, "budget_per_minute", g.opts.EventLogPerMinute)
	}
}

// renewalDecision checks a renewal request of the connected agent against
// the renewal policy (SECURITY.md 4.1): the key stays on the device, so the
// CSR must use the key of the authenticated certificate; the certificate must
// have reached the renewal point (RenewalFraction of its lifetime, minus
// RenewalSlack); and the previous certificate of the agent must be older than
// RenewalMinInterval. It returns the telemetry result and, when rejected, the
// reason.
func (g *Gateway) renewalDecision(now time.Time, cert *x509.Certificate, csr *x509.CertificateRequest, lastIssued time.Time) (string, error) {
	if cert == nil {
		return telemetry.RenewalError, errors.New("no authenticated certificate on the connection")
	}
	if !pki.SamePublicKey(cert.PublicKey, csr.PublicKey) {
		return telemetry.RenewalKeyMismatch, errors.New("CSR key differs from the key of the authenticated certificate")
	}
	lifetime := cert.NotAfter.Sub(cert.NotBefore)
	due := cert.NotBefore.Add(time.Duration(float64(lifetime) * g.opts.RenewalFraction)).Add(-g.opts.RenewalSlack)
	if now.Before(due) {
		return telemetry.RenewalNotDue, fmt.Errorf("certificate not due for renewal before %s", due.UTC().Format(time.RFC3339))
	}
	if !lastIssued.IsZero() && now.Sub(lastIssued) < g.opts.RenewalMinInterval {
		return telemetry.RenewalTooFrequent, fmt.Errorf("a certificate was issued to this agent at %s (minimum interval %s)",
			lastIssued.UTC().Format(time.RFC3339), g.opts.RenewalMinInterval)
	}
	return telemetry.RenewalIssued, nil
}

// renewCertificate answers a CertificateRequest of the connected agent. Only
// requests that pass renewalDecision are signed; the new certificate and its
// audit entry are stored in one transaction before it is sent.
func (g *Gateway) renewCertificate(ctx context.Context, log *slog.Logger, c *conn, csrPEM []byte) {
	reject := func(result string, err error) {
		g.tm.AgentCertRenewals.WithLabelValues(result).Inc()
		if ok, suppressed, _ := c.renewWarns.Allow(g.now(), 0); ok {
			log.Warn("certificate renewal rejected", "result", result, "err", err, "suppressed", suppressed)
		}
	}
	csr, err := pki.ParseCSR(csrPEM)
	if err != nil {
		reject(telemetry.RenewalInvalidCSR, err)
		return
	}
	now := g.now()
	last := c.lastRenewal()
	if dbLast, err := g.q.LatestAgentCertIssuedAt(ctx, c.agentID); err == nil && dbLast.After(last) {
		last = dbLast
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		reject(telemetry.RenewalError, fmt.Errorf("load certificate history: %w", err))
		return
	}
	if result, err := g.renewalDecision(now, c.cert, csr, last); err != nil {
		reject(result, err)
		return
	}
	issued, err := g.ca.SignAgentCSR(csrPEM, c.agentID, pki.KindNode, g.opts.CertValidity)
	if err != nil {
		reject(telemetry.RenewalInvalidCSR, err)
		return
	}
	err = pgx.BeginFunc(ctx, g.pool, func(tx pgx.Tx) error {
		if err := sqlc.New(tx).InsertAgentCert(ctx, sqlc.InsertAgentCertParams{
			Serial: issued.Serial, AgentID: c.agentID, AgentKind: pki.KindNode, NotAfter: issued.NotAfter,
		}); err != nil {
			return err
		}
		if g.opts.Audit == nil {
			return nil
		}
		return g.opts.Audit.WriteTx(ctx, tx, audit.Entry{
			Actor: "agent:" + c.agentID.String(), Action: "agent.cert_renew", TargetKind: "server", TargetID: c.agentID.String(),
			Details: map[string]any{
				"old_serial": c.serial, "old_not_after": c.cert.NotAfter.UTC().Format(time.RFC3339),
				"new_serial": issued.Serial, "new_not_after": issued.NotAfter.UTC().Format(time.RFC3339),
			},
		})
	})
	if err != nil {
		g.tm.AgentCertRenewals.WithLabelValues(telemetry.RenewalError).Inc()
		log.Error("store renewed certificate", "err", err)
		return
	}
	c.setLastRenewal(now)
	g.tm.AgentCertRenewals.WithLabelValues(telemetry.RenewalIssued).Inc()
	c.enqueue(&agentv1.PanelMessage{Msg: &agentv1.PanelMessage_CertificateRenewal{CertificateRenewal: &agentv1.CertificateRenewal{
		CertificatePem: issued.PEM, CaBundlePem: g.ca.CertPEM(),
	}}})
	log.Info("agent certificate renewed", "new_serial", issued.Serial, "not_after", issued.NotAfter)
}

// identity is the verified identity of a connecting agent.
type identity struct {
	agentID uuid.UUID
	kind    string
	serial  string
	// cert is the authenticated leaf certificate (renewal checks).
	cert *x509.Certificate
}

// identify validates the verified client certificate against the database.
func (g *Gateway) identify(ctx context.Context) (identity, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return identity{}, errors.New("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.VerifiedChains[0]) == 0 {
		return identity{}, errors.New("no verified client certificate")
	}
	cert := info.State.VerifiedChains[0][0]
	id, kind, err := pki.AgentIdentity(cert)
	if err != nil {
		return identity{}, err
	}
	serial := pki.SerialString(cert.SerialNumber)
	rec, err := g.q.GetAgentCert(ctx, serial)
	if err != nil {
		return identity{}, fmt.Errorf("unknown certificate %s: %w", serial, err)
	}
	if rec.RevokedAt != nil {
		return identity{}, fmt.Errorf("certificate %s revoked", serial)
	}
	if rec.AgentID != id || rec.AgentKind != kind {
		return identity{}, errors.New("certificate does not match record")
	}
	if kind == pki.KindNode {
		if _, err := g.q.GetServer(ctx, id); err != nil {
			return identity{}, fmt.Errorf("server %s not found: %w", id, err)
		}
	}
	return identity{agentID: id, kind: kind, serial: serial, cert: cert}, nil
}

func recvHello(stream agentv1.AgentGatewayService_ControlServer, timeout time.Duration) (*agentv1.Hello, error) {
	type res struct {
		m   *agentv1.AgentMessage
		err error
	}
	ch := make(chan res, 1)
	go func() {
		m, err := stream.Recv()
		ch <- res{m, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		h := r.m.GetHello()
		if h == nil {
			return nil, errors.New("first message is not hello")
		}
		return h, nil
	case <-time.After(timeout):
		return nil, errors.New("hello timeout")
	}
}

// Request describes an action to execute.
type Request struct {
	AgentID     uuid.UUID
	RequestedBy string
	AuditID     string
	// Set assigns the action to the envelope, e.g.
	//   func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Ping{...} }
	Set func(*agentv1.ActionEnvelope)
}

// Execute signs and sends an action and waits for its result.
func (g *Gateway) Execute(ctx context.Context, r Request) (*agentv1.ActionResult, error) {
	g.mu.RLock()
	c := g.conns[r.AgentID]
	g.mu.RUnlock()
	kind := "unknown"
	res, err := g.execute(ctx, c, r, &kind)
	g.tm.Actions.WithLabelValues(kind, actionResult(res, err)).Inc()
	return res, err
}

// actionResult maps the outcome of Execute to the result label of
// zenitdeck_actions_total.
func actionResult(res *agentv1.ActionResult, err error) string {
	switch {
	case err == nil:
		return strings.ToLower(strings.TrimPrefix(res.GetStatus().String(), "RESULT_STATUS_"))
	case errors.Is(err, ErrNotConnected):
		return "not_connected"
	case errors.Is(err, ErrRejected):
		return "rejected"
	case errors.Is(err, ErrDisconnected):
		return "disconnected"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	}
	return "error"
}

// actionKind returns the name of the action oneof field set in env.
func actionKind(env *agentv1.ActionEnvelope) string {
	m := env.ProtoReflect()
	if fd := m.WhichOneof(m.Descriptor().Oneofs().ByName("action")); fd != nil {
		return string(fd.Name())
	}
	return "unknown"
}

func (g *Gateway) execute(ctx context.Context, c *conn, r Request, kind *string) (*agentv1.ActionResult, error) {
	if c == nil {
		return nil, ErrNotConnected
	}
	actionID, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	now := time.Now()
	env := &agentv1.ActionEnvelope{
		ActionId:    actionID.String(),
		AgentId:     r.AgentID.String(),
		IssuedAt:    timestamppb.New(now),
		ExpiresAt:   timestamppb.New(now.Add(g.opts.ActionTTL)),
		Nonce:       nonce,
		RequestedBy: r.RequestedBy,
		AuditId:     r.AuditID,
	}
	r.Set(env)
	if env.Action == nil {
		return nil, errors.New("no action set")
	}
	*kind = actionKind(env)
	signed, err := g.signer.Sign(env)
	if err != nil {
		return nil, err
	}
	ch, ok := c.register(env.ActionId)
	if !ok {
		// The connection was torn down between the lookup and now.
		return nil, ErrDisconnected
	}
	defer c.unregister(env.ActionId)
	if !c.enqueue(&agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: signed}}) {
		return nil, ErrDisconnected
	}
	select {
	case o := <-ch:
		if o.err != nil {
			return nil, o.err
		}
		return o.result, nil
	case <-ctx.Done():
		c.enqueue(&agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Cancel{Cancel: &agentv1.Cancel{ActionId: env.ActionId}}})
		return nil, ctx.Err()
	}
}

// ---------------------------------------------------------------------------

type outcome struct {
	result *agentv1.ActionResult
	err    error
}

type conn struct {
	agentID uuid.UUID
	serial  string
	cert    *x509.Certificate
	caps    *agentv1.Capabilities
	version string
	send    chan *agentv1.PanelMessage
	cancel  context.CancelCauseFunc
	done    <-chan struct{}

	mu            sync.Mutex
	pending       map[string]chan outcome
	closed        bool // set by failPending; no new actions are registered
	seen          time.Time
	lastPersisted time.Time
	renewedAt     time.Time

	// Log throttles for agent-triggered records.
	events         *logthrottle.Window
	renewWarns     *logthrottle.Window
	warns          *logthrottle.Window
	unknownActions *logthrottle.Window
}

func (c *conn) unknown() *logthrottle.Window {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unknownActions == nil {
		c.unknownActions = logthrottle.New(time.Minute, 10)
	}
	return c.unknownActions
}

func (c *conn) lastRenewal() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewedAt
}

func (c *conn) setLastRenewal(t time.Time) {
	c.mu.Lock()
	c.renewedAt = t
	c.mu.Unlock()
}

func (c *conn) touch() {
	c.mu.Lock()
	c.seen = time.Now()
	c.mu.Unlock()
}

func (c *conn) lastSeen() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen
}

// shouldPersistHeartbeat throttles last_seen writes to one per minute.
func (c *conn) shouldPersistHeartbeat() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.lastPersisted) < time.Minute {
		return false
	}
	c.lastPersisted = time.Now()
	return true
}

func (c *conn) close(cause error) { c.cancel(cause) }

// enqueue queues a message for the agent. It never accepts a message once the
// connection is closed: a select with both cases ready picks one at random,
// so done is checked first.
func (c *conn) enqueue(m *agentv1.PanelMessage) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.send <- m:
		return true
	case <-c.done:
		return false
	}
}

// register adds a pending action. It fails once the connection has been torn
// down (failPending ran), because nobody would resolve the action.
func (c *conn) register(id string) (chan outcome, bool) {
	ch := make(chan outcome, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, false
	}
	c.pending[id] = ch
	return ch, true
}

func (c *conn) unregister(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// isPending reports whether an action with this id waits for its result.
func (c *conn) isPending(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.pending[id]
	return ok
}

// resolve delivers the outcome of a pending action and reports whether the
// action was pending.
func (c *conn) resolve(id string, o outcome) bool {
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- o
		return true
	}
	return false
}

func (c *conn) failPending(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for id, ch := range c.pending {
		ch <- outcome{err: err}
		delete(c.pending, id)
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Size limits for data an agent stores in the panel (SECURITY.md 5.2/5.3).
const (
	MaxInventoryBytes    = 64 << 10
	MaxCapabilitiesBytes = 16 << 10
	MaxFileRoots         = 64
	MaxFileRootLen       = 4096
	maxEventKindLen      = 64
	maxEventMessageLen   = 1024
	maxEventAttributes   = 16
	maxEventAttrLen      = 256
)

// boundedJSON encodes m as JSON and rejects results larger than limit.
func boundedJSON(m proto.Message, limit int) ([]byte, error) {
	if n := proto.Size(m); n > limit {
		return nil, fmt.Errorf("%s too large (%d bytes)", m.ProtoReflect().Descriptor().Name(), n)
	}
	b, err := protojson.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", m.ProtoReflect().Descriptor().Name(), err)
	}
	if len(b) > limit {
		return nil, fmt.Errorf("%s too large (%d bytes JSON)", m.ProtoReflect().Descriptor().Name(), len(b))
	}
	return b, nil
}

// helloJSON validates and encodes inventory and capabilities of a Hello.
func helloJSON(h *agentv1.Hello) (inv, caps []byte, err error) {
	roots := h.GetCapabilities().GetFileRoots()
	if len(roots) > MaxFileRoots {
		return nil, nil, fmt.Errorf("too many file roots (%d)", len(roots))
	}
	for _, r := range roots {
		if len(r) > MaxFileRootLen {
			return nil, nil, errors.New("file root too long")
		}
	}
	if inv, err = boundedJSON(h.GetInventory(), MaxInventoryBytes); err != nil {
		return nil, nil, err
	}
	if caps, err = boundedJSON(h.GetCapabilities(), MaxCapabilitiesBytes); err != nil {
		return nil, nil, err
	}
	return inv, caps, nil
}

// logEvent logs an agent event with all agent controlled strings truncated.
func logEvent(log *slog.Logger, ev *agentv1.Event) {
	args := []any{"kind", truncate(ev.GetKind(), maxEventKindLen), "message", truncate(ev.GetMessage(), maxEventMessageLen)}
	n := 0
	for k, v := range ev.GetAttributes() {
		if n == maxEventAttributes {
			args = append(args, "attributes_truncated", true)
			break
		}
		args = append(args, "attr."+truncate(k, maxEventKindLen), truncate(v, maxEventAttrLen))
		n++
	}
	log.Info("agent event", args...)
}
