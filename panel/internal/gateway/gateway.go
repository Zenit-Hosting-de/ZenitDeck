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
	"net"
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
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/inventory"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/logthrottle"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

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
	errCertExpired      = errors.New("client certificate expired")
	errServerDeleted    = errors.New("server deleted")
	errRenewCertRevoked = errors.New("certificate revoked or server missing")
	errRenewTooFrequent = errors.New("certificate renewed too recently")
)

// Defaults of the options (config agent.*), used when an option is zero.
const (
	DefaultRenewalFraction         = 2.0 / 3.0
	DefaultRenewalSlack            = time.Hour
	DefaultRenewalMinInterval      = time.Hour
	DefaultEventLogPerMinute       = 30
	DefaultDBTimeout               = 5 * time.Second
	DefaultInventoryMinInterval    = 30 * time.Second
	DefaultCertRequestMinInterval  = time.Minute
	DefaultHandshakeTimeout        = 10 * time.Second
	DefaultMaxConnections          = 10000
	DefaultMaxStreamsPerConnection = 16
	DefaultMaxMessageBytes         = 8 << 20
	DefaultKeepaliveTime           = 30 * time.Second
	DefaultKeepaliveTimeout        = 10 * time.Second
	DefaultServerCertValidity      = 365 * 24 * time.Hour
	DefaultServerCertRenewBefore   = 30 * 24 * time.Hour
	DefaultEventsKeep              = 100
	// DefaultKeepaliveMinTime is the shortest client keepalive interval the
	// listener tolerates (agents ping every 30 s).
	DefaultKeepaliveMinTime = 10 * time.Second
	// DefaultMaxSendMessageBytes is the receive limit of the agents.
	DefaultMaxSendMessageBytes = 8 << 20
	// DefaultMaxHeaderListBytes bounds the request header list of an agent
	// stream (agents send no metadata beyond the gRPC headers).
	DefaultMaxHeaderListBytes = 16 << 10
	// DefaultClockMaxCorrection is the agent's clock.max_correction_seconds
	// default, assumed for agents that do not report their setting.
	DefaultClockMaxCorrection = 10 * time.Minute
	// ActionClockSkew is the tolerance of the agent's time window check of
	// signed actions (protocol constant, ARCHITECTURE.md 3.4).
	ActionClockSkew = 30 * time.Second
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
	// DBTimeout bounds each database call made while handling an agent
	// message (heartbeat, inventory, certificate renewal) and the queueing of
	// the answer. Messages are handled in the stream's receive goroutine, so
	// an unbounded call would stop all receiving for the agent.
	DBTimeout time.Duration

	// RenewalFraction of the lifetime of the connected certificate must have
	// passed (minus RenewalSlack) before a renewal is issued.
	RenewalFraction float64
	RenewalSlack    time.Duration
	// RenewalMinInterval is the minimum time between two certificates of one agent.
	RenewalMinInterval time.Duration
	// EventLogPerMinute bounds the logged and stored agent events per connection.
	EventLogPerMinute int
	// EventsKeep is the number of agent events kept per server (agent_events).
	EventsKeep int

	// InventoryMinInterval and CertRequestMinInterval are the minimum
	// distances between two Inventory or CertificateRequest messages of a
	// connection; earlier ones are dropped without a database call.
	InventoryMinInterval   time.Duration
	CertRequestMinInterval time.Duration

	// Transport limits of the agent listener (GRPCServer, Listener).
	HandshakeTimeout        time.Duration
	MaxConnections          int
	MaxStreamsPerConnection uint32
	// TransportMaxStreams is the HTTP/2 stream limit of a connection when it
	// is higher than MaxStreamsPerConnection (cluster agent tunnels served
	// on the same listener need more). AgentGatewayService streams stay
	// bounded by MaxStreamsPerConnection per connection. 0 = no extra.
	TransportMaxStreams uint32
	MaxMessageBytes     int
	// MaxSendMessageBytes bounds the messages sent to agents (their
	// receive limit); a larger message fails on the panel side with
	// ResourceExhausted instead of breaking the agent's stream.
	MaxSendMessageBytes int
	// MaxHeaderListBytes bounds the HTTP/2 header list of a request.
	MaxHeaderListBytes uint32
	// KeepaliveMinTime is the shortest client ping interval tolerated.
	KeepaliveMinTime time.Duration
	KeepaliveTime    time.Duration
	KeepaliveTimeout time.Duration
	// ServerCertValidity is the lifetime of the gateway server certificate
	// issued from the internal CA; it is replaced ServerCertRenewBefore its expiry.
	ServerCertValidity    time.Duration
	ServerCertRenewBefore time.Duration

	// Audit records agent-originated changes (certificate renewals); nil
	// disables auditing (tests only).
	Audit *audit.Logger
	// Telemetry records the gateway metrics; nil discards them.
	Telemetry *telemetry.Metrics

	// Progress receives ActionProgress messages; nil drops them.
	Progress ProgressSink
	// Connections is notified when the control stream of an agent is
	// registered or removed; nil notifies nobody.
	Connections ConnectionObserver
	// Events receives the agent events (after the per-connection rate
	// limit) for alerting; nil drops them.
	Events EventSink
}

// ProgressSink receives the progress messages of running actions
// (implemented by *updates.ProgressRouter). It must not block.
type ProgressSink interface {
	HandleActionProgress(agentID uuid.UUID, p *agentv1.ActionProgress)
}

// ConnectionObserver is told about control stream registrations
// (implemented by *updates.Connections). Its methods must not block.
type ConnectionObserver interface {
	AgentConnected(agentID uuid.UUID)
	AgentDisconnected(agentID uuid.UUID)
}

// EventSink receives agent events (implemented by *alerts.EventHub). The
// server id is always the authenticated agent id of the stream. Publish must
// not block.
type EventSink interface {
	Publish(serverID uuid.UUID, ev *agentv1.Event) bool
}

// StreamHandler serves the data stream RPC (implemented by *streams.Broker).
type StreamHandler interface {
	HandleStream(gs agentv1.AgentGatewayService_StreamServer) error
	Reject(agentID uuid.UUID, actionID, reason string) bool
	OwnsAction(agentID uuid.UUID, actionID string) bool
	CloseAgent(agentID uuid.UUID)
}

// agentStore is the database access of the per-message handlers (tests
// replace it to count calls).
type agentStore interface {
	TouchServer(ctx context.Context, id uuid.UUID) error
	SetServerInventory(ctx context.Context, arg sqlc.SetServerInventoryParams) error
	LatestAgentCertIssuedAt(ctx context.Context, agentID uuid.UUID) (time.Time, error)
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
	store  agentStore
	ca     *pki.CA
	signer *keystore.Signer
	log    *slog.Logger
	opts   Options

	tm  *telemetry.Metrics
	now func() time.Time

	// mu only guards the registry (conns, closing); it is never held during
	// database calls. Registration changes of one agent are serialized by
	// agentLocks instead.
	mu      sync.RWMutex
	conns   map[uuid.UUID]*conn
	closing bool // set by Shutdown; new streams are refused

	agentLocks agentLocks

	certMu     sync.Mutex
	serverCert *tls.Certificate

	// events stores agent events (agent_events); nil disables storage.
	events *EventStore

	// invWarns throttles the warnings about inventories the gateway had to
	// shorten (across all agents: Hello happens once per connection).
	invWarns *logthrottle.Window

	// afterIdentify, set by tests before serving, runs after a stream's
	// identity was checked and before its Hello is read.
	afterIdentify func(agentID uuid.UUID)

	// streams serves AgentGatewayService.Stream; nil refuses data streams.
	// Set by SetStreamHandler before serving.
	streams StreamHandler
}

// SetStreamHandler enables data streams (AgentGatewayService.Stream, log
// follow and terminal). Call it before the gateway serves.
func (g *Gateway) SetStreamHandler(h StreamHandler) { g.streams = h }

// Stream implements the agent data stream RPC (ARCHITECTURE 3.2/3.5). The
// broker checks the client certificate with IdentifyStream and pairs the
// stream with a pending open request.
func (g *Gateway) Stream(stream agentv1.AgentGatewayService_StreamServer) error {
	if g.streams == nil {
		return status.Error(codes.Unimplemented, "data streams are not enabled")
	}
	return g.streams.HandleStream(stream)
}

// SendToAgent queues a message on the control stream of a connected agent
// without waiting for queue space (stream open requests). It reports false
// when the agent is not connected or its queue is full.
func (g *Gateway) SendToAgent(agentID uuid.UUID, m *agentv1.PanelMessage) bool {
	g.mu.RLock()
	c := g.conns[agentID]
	g.mu.RUnlock()
	return c != nil && c.tryEnqueue(m)
}

// IdentifyStream checks the client certificate of a data stream exactly like
// Control does (certificate record, revocation, server row, node kind).
func (g *Gateway) IdentifyStream(ctx context.Context) (uuid.UUID, error) {
	id, err := g.identify(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	if id.kind != pki.KindNode {
		return uuid.Nil, errors.New("cluster agents are not supported yet")
	}
	return id.agentID, nil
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
	if opts.DBTimeout == 0 {
		opts.DBTimeout = DefaultDBTimeout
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
	setDefaults(&opts)
	q := sqlc.New(pool)
	g := &Gateway{pool: pool, q: q, store: q, ca: ca, signer: signer, log: log, opts: opts,
		tm: telemetry.Discard(opts.Telemetry), now: time.Now, conns: map[uuid.UUID]*conn{},
		invWarns: logthrottle.New(time.Minute, inventoryWarnsPerMinute)}
	if pool != nil {
		g.events = NewEventStore(pool, opts.EventsKeep)
	}
	return g
}

func setDefaults(o *Options) {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&o.InventoryMinInterval, DefaultInventoryMinInterval)
	def(&o.CertRequestMinInterval, DefaultCertRequestMinInterval)
	def(&o.HandshakeTimeout, DefaultHandshakeTimeout)
	def(&o.KeepaliveTime, DefaultKeepaliveTime)
	def(&o.KeepaliveTimeout, DefaultKeepaliveTimeout)
	def(&o.KeepaliveMinTime, DefaultKeepaliveMinTime)
	def(&o.ServerCertValidity, DefaultServerCertValidity)
	def(&o.ServerCertRenewBefore, DefaultServerCertRenewBefore)
	if o.MaxConnections == 0 {
		o.MaxConnections = DefaultMaxConnections
	}
	if o.MaxStreamsPerConnection == 0 {
		o.MaxStreamsPerConnection = DefaultMaxStreamsPerConnection
	}
	if o.MaxMessageBytes == 0 {
		o.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if o.MaxSendMessageBytes == 0 {
		o.MaxSendMessageBytes = DefaultMaxSendMessageBytes
	}
	if o.MaxHeaderListBytes == 0 {
		o.MaxHeaderListBytes = DefaultMaxHeaderListBytes
	}
	if o.EventsKeep == 0 {
		o.EventsKeep = DefaultEventsKeep
	}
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
	if g.serverCert == nil || g.now().Add(g.opts.ServerCertRenewBefore).After(g.serverCert.Leaf.NotAfter) {
		c, err := g.ca.IssueServerCert(g.opts.Hostnames, g.opts.ServerCertValidity)
		if err != nil {
			return nil, err
		}
		g.serverCert = &c
		g.tm.SetCertificateExpiry(telemetry.CertAgentGateway, c.Leaf.NotAfter)
	}
	return g.serverCert, nil
}

// PrepareServerCertificate issues the gateway server certificate now (it is
// otherwise issued on the first handshake), so that its expiry is exported
// from startup on.
func (g *Gateway) PrepareServerCertificate() error {
	_, err := g.getCertificate(nil)
	return err
}

// GRPCServer returns a gRPC server with the gateway registered. The TLS
// handshake of a new connection must finish within agent.handshake_timeout,
// and a connection may carry at most agent.max_streams_per_connection
// concurrent streams (HTTP/2 SETTINGS_MAX_CONCURRENT_STREAMS; excess streams
// are refused). With a higher Options.TransportMaxStreams the transport limit
// is raised for the cluster agent tunnels and AgentGatewayService streams are
// refused with ResourceExhausted beyond max_streams_per_connection. Serve it on Listener(l) to also bound the number of
// connections.
func (g *Gateway) GRPCServer() *grpc.Server {
	maxStreams := g.opts.MaxStreamsPerConnection
	opts := []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(g.TLSConfig())),
		grpc.ConnectionTimeout(g.opts.HandshakeTimeout),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: g.opts.KeepaliveMinTime, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: g.opts.KeepaliveTime, Timeout: g.opts.KeepaliveTimeout}),
		grpc.MaxRecvMsgSize(g.opts.MaxMessageBytes),
		grpc.MaxSendMsgSize(g.opts.MaxSendMessageBytes),
		grpc.MaxHeaderListSize(g.opts.MaxHeaderListBytes),
	}
	if g.opts.TransportMaxStreams > maxStreams {
		// The transport allows the cluster agent tunnels; node agent
		// streams are counted per connection instead.
		maxStreams = g.opts.TransportMaxStreams
		opts = append(opts, grpc.ChainStreamInterceptor(newStreamLimiter(g.opts.MaxStreamsPerConnection).intercept))
	}
	opts = append(opts, grpc.MaxConcurrentStreams(maxStreams))
	s := grpc.NewServer(opts...)
	agentv1.RegisterAgentGatewayServiceServer(s, g)
	return s
}

// Listener wraps the agent listener with the connection limit
// (agent.max_connections).
func (g *Gateway) Listener(l net.Listener) net.Listener {
	return LimitListener(l, g.opts.MaxConnections, g.tm.AgentConnectionsOpen)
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
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.checkLiveness(g.now())
		}
	}
}

// checkLiveness closes connections that missed their heartbeats and
// connections whose client certificate expired while connected: the TLS
// handshake only checks the validity once, so a long-lived stream would
// otherwise outlive its certificate (SECURITY.md 4.1). The agent reconnects
// with its renewed certificate, or has to be enrolled again.
func (g *Gateway) checkLiveness(now time.Time) {
	limit := g.opts.HeartbeatInterval * time.Duration(g.opts.MissedHeartbeats)
	var stale, expired []*conn
	g.mu.RLock()
	for _, c := range g.conns {
		switch {
		case c.cert != nil && now.After(c.cert.NotAfter):
			expired = append(expired, c)
		case now.Sub(c.lastSeen()) > limit:
			stale = append(stale, c)
		}
	}
	g.mu.RUnlock()
	for _, c := range expired {
		g.log.Warn("client certificate of a connected agent expired, closing connection",
			"agent_id", c.agentID, "cert_serial", c.serial, "not_after", c.cert.NotAfter)
		c.close(errCertExpired)
	}
	for _, c := range stale {
		g.log.Warn("agent missed heartbeats, closing connection", "agent_id", c.agentID)
		g.tm.AgentHeartbeatTimeouts.Inc()
		c.close(errHeartbeatTimeout)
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
// It waits for a registration of the agent that is in progress (at most
// agent.db_timeout), so that a stream whose certificate was revoked while it
// was being admitted is closed as well.
func (g *Gateway) Disconnect(agentID uuid.UUID, reason string) {
	unlock := g.agentLocks.lock(agentID)
	defer unlock()
	g.mu.RLock()
	c := g.conns[agentID]
	g.mu.RUnlock()
	if c != nil {
		c.close(fmt.Errorf("%w: %s", errRevoked, reason))
	}
	// Revocation also ends the data streams (log follow, terminal).
	if g.streams != nil {
		g.streams.CloseAgent(agentID)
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
// active key) to every connected agent, e.g. after a key rotation step. An
// agent whose send queue stays full until ctx ends is skipped (it receives
// the keys with its next Welcome).
func (g *Gateway) PushSigningKeys(ctx context.Context) int {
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
		if c.enqueue(ctx, &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_SigningKeysUpdate{SigningKeysUpdate: &agentv1.SigningKeysUpdate{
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
	case errors.Is(cause, errCertExpired):
		return telemetry.DisconnectCertExpired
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
		return g.rejectIdentity(g.log, err)
	}
	agentID, serial := id.agentID, id.serial
	if g.afterIdentify != nil {
		g.afterIdentify(agentID)
	}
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
	c.setClock(hello, g.now())

	inv, capsJSON, err := helloJSON(hello)
	if err != nil {
		g.rejectConn(telemetry.RejectInvalidHello)
		log.Warn("agent hello rejected", "err", err)
		return status.Error(codes.InvalidArgument, err.Error())
	}
	g.warnInventoryShortened(log, "hello", inv)
	invJSON := inv.JSON

	if err := g.register(ctx, log, c, hello, invJSON, capsJSON); err != nil {
		return err
	}
	g.tm.AgentConnections.WithLabelValues("accepted").Inc()
	log.Info("agent connected", "version", textutil.Clean(hello.GetAgentVersion(), maxAgentVersionLen))
	g.retirePredecessors(ctx, log, agentID, serial)

	defer func() {
		g.unregister(log, c)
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

// maxAgentVersionLen bounds the stored agent version (servers.agent_version).
const maxAgentVersionLen = 64

// register writes the online status of an accepted stream and adds it to the
// registry, replacing an older stream of the same agent. The status write
// and the registry change happen under the lock of this agent only (the
// cleanup of a replaced stream writes "offline" under the same lock), so the
// database status always matches the registered stream, while other agents,
// IsConnected, Execute and the liveness check never wait for this database
// call. It returns the status for the agent when the stream is refused.
func (g *Gateway) register(ctx context.Context, log *slog.Logger, c *conn, hello *agentv1.Hello, invJSON, capsJSON []byte) error {
	unlock := g.agentLocks.lock(c.agentID)
	defer unlock()
	if g.isClosing() {
		g.rejectConn(telemetry.RejectShutdown)
		return status.Error(codes.Unavailable, "panel shutting down")
	}
	dctx, dcancel := g.dbContext(ctx)
	err := pgx.BeginFunc(dctx, g.pool, func(tx pgx.Tx) error {
		txq := sqlc.New(tx)
		if _, err := txq.LockServer(dctx, c.agentID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errServerDeleted
			}
			return err
		}
		// Re-check revocation after recvHello (and under both agentLocks and
		// the server row lock) so a revoked certificate can neither mark the
		// server online nor evict an existing legitimate connection.
		certRec, err := txq.GetAgentCert(dctx, c.serial)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return errCertRejected(fmt.Errorf("unknown certificate %s", c.serial))
		case err != nil:
			return errIdentityUnavailable(fmt.Errorf("load certificate %s: %w", c.serial, err))
		case certRec.RevokedAt != nil:
			return errCertRejected(fmt.Errorf("certificate %s revoked", c.serial))
		case certRec.AgentID != c.agentID || certRec.AgentKind != pki.KindNode:
			return errCertRejected(errors.New("certificate does not match record"))
		}
		n, err := txq.SetServerOnline(dctx, sqlc.SetServerOnlineParams{
			ID: c.agentID, AgentVersion: textutil.Clean(hello.GetAgentVersion(), maxAgentVersionLen), Inventory: invJSON, Capabilities: capsJSON,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return errServerDeleted
		}
		return nil
	})
	dcancel()
	if err != nil {
		var ae *admissionError
		if errors.As(err, &ae) {
			if ae.code != codes.PermissionDenied {
				g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpOnline).Inc()
			}
			return g.rejectIdentity(log, ae)
		}
		if errors.Is(err, errServerDeleted) {
			// The server was deleted after identify() (DeleteServer revokes the
			// certificates and deletes the row in one transaction, then calls
			// Disconnect, which may have run before this registration).
			g.rejectConn(telemetry.RejectServerDeleted)
			log.Warn("agent connection rejected: server deleted")
			return status.Error(codes.PermissionDenied, "certificate not accepted")
		}
		g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpOnline).Inc()
		g.rejectConn(telemetry.RejectInternal)
		log.Error("mark server online", "err", err)
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return status.Error(codes.Unavailable, "panel temporarily unavailable, retry later")
		}
		return status.Error(codes.Internal, "internal error")
	}
	g.mu.Lock()
	if g.closing {
		// Shutdown ran during the status write and did not see this stream.
		g.mu.Unlock()
		g.writeOffline(log, c.agentID)
		g.rejectConn(telemetry.RejectShutdown)
		return status.Error(codes.Unavailable, "panel shutting down")
	}
	old := g.conns[c.agentID]
	g.conns[c.agentID] = c
	g.tm.AgentsConnected.Set(float64(len(g.conns)))
	g.mu.Unlock()
	if old != nil {
		old.close(errReplaced)
	}
	if g.opts.Connections != nil {
		g.opts.Connections.AgentConnected(c.agentID)
	}
	return nil
}

// unregister removes a closed stream from the registry and, if it was still
// the registered stream of its agent, writes the offline status.
func (g *Gateway) unregister(log *slog.Logger, c *conn) {
	unlock := g.agentLocks.lock(c.agentID)
	defer unlock()
	g.mu.Lock()
	current := g.conns[c.agentID] == c
	if current {
		delete(g.conns, c.agentID)
		g.tm.AgentsConnected.Set(float64(len(g.conns)))
	}
	g.mu.Unlock()
	if current {
		g.writeOffline(log, c.agentID)
		if g.opts.Connections != nil {
			g.opts.Connections.AgentDisconnected(c.agentID)
		}
		// Data streams run on the agent's connection and end with it.
		if g.streams != nil {
			g.streams.CloseAgent(c.agentID)
		}
	}
}

// writeOffline marks a server offline. The stream context is already
// canceled when this runs, so it uses its own, bounded by agent.db_timeout.
func (g *Gateway) writeOffline(log *slog.Logger, agentID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), g.opts.DBTimeout)
	defer cancel()
	if err := g.q.SetServerOffline(ctx, agentID); err != nil {
		g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpOffline).Inc()
		log.Error("mark server offline", "err", err)
	}
}

func (g *Gateway) isClosing() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.closing
}

// newConn creates the registry entry of an identified agent.
func (g *Gateway) newConn(agentID uuid.UUID, serial string, cert *x509.Certificate, hello *agentv1.Hello, cancel context.CancelCauseFunc, done <-chan struct{}) *conn {
	return &conn{
		agentID: agentID, serial: serial, cert: cert, caps: hello.GetCapabilities(), version: hello.GetAgentVersion(),
		send: make(chan *agentv1.PanelMessage, 64), pending: map[string]chan outcome{}, cancel: cancel, done: done,
		events:     logthrottle.New(time.Minute, g.opts.EventLogPerMinute),
		renewWarns: logthrottle.New(time.Minute, 1),
		warns:      logthrottle.New(time.Minute, 1),
		dropWarns:  logthrottle.New(time.Minute, 1),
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
			dctx, cancel := g.dbContext(ctx)
			defer cancel()
			if err := g.store.TouchServer(dctx, c.agentID); err != nil {
				g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpTouch).Inc()
				log.Warn("touch server", "err", err)
			}
		}
	case *agentv1.AgentMessage_Inventory:
		if !c.inventoryGate.allow(g.now(), g.opts.InventoryMinInterval) {
			g.dropMessage(log, c, telemetry.DropInventory, g.opts.InventoryMinInterval)
			return
		}
		inv, err := inventory.Bound(m.Inventory, MaxInventoryBytes)
		if err != nil {
			g.warnThrottled(log, c, "inventory dropped", "err", err)
			return
		}
		g.warnInventoryShortened(log, "inventory", inv)
		dctx, cancel := g.dbContext(ctx)
		defer cancel()
		if err := g.store.SetServerInventory(dctx, sqlc.SetServerInventoryParams{ID: c.agentID, Inventory: inv.JSON}); err != nil {
			g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpInventory).Inc()
			log.Warn("store inventory", "err", err)
		}
	case *agentv1.AgentMessage_ActionAck:
		id := m.ActionAck.GetActionId()
		known := c.isPending(id)
		if m.ActionAck.GetStatus() == agentv1.AckStatus_ACK_STATUS_REJECTED {
			if known {
				known = c.resolve(id, outcome{err: fmt.Errorf("%w: %s", ErrRejected, m.ActionAck.GetReason())})
			}
			// Stream authorizations are not pending actions: a rejection
			// fails the waiting stream open at once.
			if g.streams != nil && g.streams.Reject(c.agentID, id, m.ActionAck.GetReason()) {
				known = true
			}
		} else if !known && g.streams != nil && g.streams.OwnsAction(c.agentID, id) {
			known = true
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
		if g.opts.Progress != nil {
			g.opts.Progress.HandleActionProgress(c.agentID, m.ActionProgress)
		}
	case *agentv1.AgentMessage_Metrics:
		g.ingestMetrics(ctx, log, c, m.Metrics)
	case *agentv1.AgentMessage_Event:
		g.handleAgentEvent(ctx, log, c, m.Event)
	case *agentv1.AgentMessage_CertificateRequest:
		if !c.certRequestGate.allow(g.now(), g.opts.CertRequestMinInterval) {
			g.dropMessage(log, c, telemetry.DropCertificateRequest, g.opts.CertRequestMinInterval)
			return
		}
		dctx, cancel := g.dbContext(ctx)
		defer cancel()
		g.renewCertificate(dctx, log, c, m.CertificateRequest.GetCsrPem())
	case *agentv1.AgentMessage_Hello:
		log.Warn("unexpected second hello")
	}
}

// dbContext bounds a database call made while handling an agent message.
func (g *Gateway) dbContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, g.opts.DBTimeout)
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

// dropMessage counts an agent message dropped because it arrived within the
// minimum interval of its kind and logs that at most once per minute and
// connection.
func (g *Gateway) dropMessage(log *slog.Logger, c *conn, kind string, interval time.Duration) {
	g.tm.AgentMessagesDropped.WithLabelValues(kind).Inc()
	if ok, suppressed, _ := c.dropWarns.Allow(g.now(), 0); ok {
		log.Warn("agent message dropped: sent too often", "kind", kind, "min_interval", interval, "suppressed", suppressed)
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
		log.Info(msg, append([]any{"action_id", textutil.Clean(actionID, 64), "suppressed", suppressed}, args...)...)
	}
}

// handleAgentEvent logs and stores an agent Event within the per-connection
// budget (agent.event_log_per_minute). Excess events are neither logged nor
// stored: they are counted (zenitdeck_agent_messages_dropped_total{kind=
// "event"}) and summarized in one "agent events suppressed" record once the
// minute is over (or when the agent disconnects), so a compromised agent can
// flood neither the log nor the database.
func (g *Gateway) handleAgentEvent(ctx context.Context, log *slog.Logger, c *conn, ev *agentv1.Event) {
	now := g.now()
	g.flushEventSummary(log, c, false)
	if ok, _, _ := c.events.Allow(now, 0); !ok {
		g.tm.AgentMessagesDropped.WithLabelValues(telemetry.DropEvent).Inc()
		return
	}
	logEvent(log, ev)
	// Alerting (unit_failed and agent_event rules); keyed by the
	// authenticated agent id, never an id from the message.
	if g.opts.Events != nil {
		g.opts.Events.Publish(c.agentID, ev)
	}
	if g.events == nil {
		return
	}
	dctx, cancel := g.dbContext(ctx)
	defer cancel()
	if err := g.events.Store(dctx, c.agentID, now, ev); err != nil {
		g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpEvent).Inc()
		g.warnThrottled(log, c, "store agent event", "err", err)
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
// audit entry are stored in one transaction before it is sent. ctx bounds the
// database calls and the queueing of the answer (agent.db_timeout).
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
	if dbLast, err := g.store.LatestAgentCertIssuedAt(ctx, c.agentID); err == nil && dbLast.After(last) {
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
		txq := sqlc.New(tx)
		// Lock the server row so renewal serializes with certificate
		// revocation, re-enrollment, server deletion, and concurrent renewals.
		if _, err := txq.LockServer(ctx, c.agentID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errRenewCertRevoked
			}
			return err
		}
		certRec, err := txq.GetAgentCert(ctx, c.serial)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return errRenewCertRevoked
		case err != nil:
			return err
		case certRec.RevokedAt != nil || certRec.AgentID != c.agentID || certRec.AgentKind != pki.KindNode:
			return errRenewCertRevoked
		}
		if dbLast, err := txq.LatestAgentCertIssuedAt(ctx, c.agentID); err == nil {
			if now.Sub(dbLast) < g.opts.RenewalMinInterval {
				return fmt.Errorf("%w: last certificate issued at %s", errRenewTooFrequent, dbLast.UTC().Format(time.RFC3339))
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := txq.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{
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
		if errors.Is(err, errRenewTooFrequent) {
			reject(telemetry.RenewalTooFrequent, err)
			return
		}
		if errors.Is(err, errRenewCertRevoked) {
			reject(telemetry.RenewalError, err)
			return
		}
		g.tm.AgentCertRenewals.WithLabelValues(telemetry.RenewalError).Inc()
		log.Error("store renewed certificate", "err", err)
		return
	}
	c.setLastRenewal(now)
	g.tm.AgentCertRenewals.WithLabelValues(telemetry.RenewalIssued).Inc()
	// Not delivered (queue full until the timeout, or disconnected): the
	// agent asks again after its retry interval; the minimum interval is
	// measured from this issuance.
	c.enqueue(ctx, &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_CertificateRenewal{CertificateRenewal: &agentv1.CertificateRenewal{
		CertificatePem: issued.PEM, CaBundlePem: g.ca.CertPEM(),
	}}})
	log.Info("agent certificate renewed", "new_serial", issued.Serial, "not_after", issued.NotAfter)
}

// retirePredecessors revokes the certificates of the agent that were issued
// before the one it connected with. Once a renewed certificate is in use, a
// copy of an older one must not stay valid until its own expiry (SECURITY.md
// 4.1). Connecting with an older certificate retires nothing. Failures are
// logged; the next connection retries.
func (g *Gateway) retirePredecessors(ctx context.Context, log *slog.Logger, agentID uuid.UUID, serial string) {
	dctx, cancel := g.dbContext(ctx)
	defer cancel()
	var retired []string
	err := pgx.BeginFunc(dctx, g.pool, func(tx pgx.Tx) error {
		txq := sqlc.New(tx)
		if _, err := txq.LockServer(dctx, agentID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		var err error
		retired, err = txq.RevokePredecessorCerts(dctx, sqlc.RevokePredecessorCertsParams{AgentID: agentID, Serial: serial})
		if err != nil || len(retired) == 0 || g.opts.Audit == nil {
			return err
		}
		return g.opts.Audit.WriteTx(dctx, tx, audit.Entry{
			Actor: "agent:" + agentID.String(), Action: "agent.cert_retire", TargetKind: "server", TargetID: agentID.String(),
			Details: map[string]any{"cert_serial": serial, "retired_serials": retired},
		})
	})
	if err != nil {
		g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpRetire).Inc()
		log.Error("retire predecessor certificates", "err", err)
		return
	}
	if len(retired) > 0 {
		log.Info("older agent certificates retired", "retired_serials", retired)
	}
}

// identity is the verified identity of a connecting agent.
type identity struct {
	agentID uuid.UUID
	kind    string
	serial  string
	// cert is the authenticated leaf certificate (renewal checks).
	cert *x509.Certificate
}

// admissionError is a refused control stream: the gRPC code returned to the
// agent and the reason label of zenitdeck_agent_connections_rejected_total.
type admissionError struct {
	code   codes.Code
	reason string
	err    error
}

func (e *admissionError) Error() string { return e.err.Error() }
func (e *admissionError) Unwrap() error { return e.err }

// errCertRejected marks an identity the panel does not accept (unknown,
// revoked or mismatching certificate, server gone). The agent cannot recover
// without being enrolled again.
func errCertRejected(err error) error {
	return &admissionError{code: codes.PermissionDenied, reason: telemetry.RejectCertificate, err: err}
}

// errIdentityUnavailable marks a failed identity check (database error). The
// agent retries; it must not be told that its certificate is invalid.
func errIdentityUnavailable(err error) error {
	return &admissionError{code: codes.Unavailable, reason: telemetry.RejectInternal, err: err}
}

// rejectIdentity counts and logs a failed identify and returns the status for
// the agent. Errors without classification are treated as rejections.
func (g *Gateway) rejectIdentity(log *slog.Logger, err error) error {
	var ae *admissionError
	if !errors.As(err, &ae) {
		ae = &admissionError{code: codes.PermissionDenied, reason: telemetry.RejectCertificate, err: err}
	}
	g.rejectConn(ae.reason)
	if ae.code == codes.PermissionDenied {
		log.Warn("agent connection rejected", "err", err)
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	log.Error("agent identity check failed, connection refused for now", "err", err)
	return status.Error(ae.code, "panel temporarily unavailable, retry later")
}

// identityQuerier is the database access of the identity check.
type identityQuerier interface {
	GetAgentCert(ctx context.Context, serial string) (sqlc.AgentCert, error)
	GetServer(ctx context.Context, id uuid.UUID) (sqlc.Server, error)
}

// identify validates the verified client certificate against the database.
// Errors are *admissionError values.
func (g *Gateway) identify(ctx context.Context) (identity, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return identity{}, errCertRejected(errors.New("no peer"))
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.VerifiedChains[0]) == 0 {
		return identity{}, errCertRejected(errors.New("no verified client certificate"))
	}
	dctx, cancel := g.dbContext(ctx)
	defer cancel()
	return checkIdentity(dctx, g.q, info.State.VerifiedChains[0][0])
}

// checkIdentity checks an authenticated client certificate against its
// agent_certs record and the server row. Missing rows, a revoked certificate
// and a mismatching record reject the certificate; any other database error
// is reported as unavailable.
func checkIdentity(ctx context.Context, q identityQuerier, cert *x509.Certificate) (identity, error) {
	id, kind, err := pki.AgentIdentity(cert)
	if err != nil {
		return identity{}, errCertRejected(err)
	}
	serial := pki.SerialString(cert.SerialNumber)
	rec, err := q.GetAgentCert(ctx, serial)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return identity{}, errCertRejected(fmt.Errorf("unknown certificate %s", serial))
	case err != nil:
		return identity{}, errIdentityUnavailable(fmt.Errorf("load certificate %s: %w", serial, err))
	}
	if rec.RevokedAt != nil {
		return identity{}, errCertRejected(fmt.Errorf("certificate %s revoked", serial))
	}
	if rec.AgentID != id || rec.AgentKind != kind {
		return identity{}, errCertRejected(errors.New("certificate does not match record"))
	}
	if kind == pki.KindNode {
		_, err := q.GetServer(ctx, id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return identity{}, errCertRejected(fmt.Errorf("server %s not found", id))
		case err != nil:
			return identity{}, errIdentityUnavailable(fmt.Errorf("load server %s: %w", id, err))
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
	if !c.enqueue(ctx, &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: signed}}) {
		if err := ctx.Err(); err != nil {
			// The send queue stayed full (slow or flow-controlled agent).
			return nil, err
		}
		return nil, ErrDisconnected
	}
	select {
	case o := <-ch:
		if o.err != nil {
			return nil, o.err
		}
		return o.result, nil
	case <-ctx.Done():
		// Best effort: the action expires on the agent anyway (action_ttl).
		c.tryEnqueue(&agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Cancel{Cancel: &agentv1.Cancel{ActionId: env.ActionId}}})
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
	dropWarns      *logthrottle.Window
	unknownActions *logthrottle.Window

	// Minimum intervals of expensive agent messages (only used by the
	// receive goroutine of the stream).
	inventoryGate   minInterval
	certRequestGate minInterval

	// clockOffset is agent time minus panel time at Hello; clockMaxCorrection
	// is the agent's clock.max_correction_seconds. Set before the conn is
	// registered, read-only afterwards.
	clockOffset        time.Duration
	clockKnown         bool
	clockMaxCorrection time.Duration
}

// minInterval lets one event pass per interval.
type minInterval struct {
	last time.Time
}

// allow reports whether an event at now is at least interval after the last
// allowed one (the first event always passes) and records it if so.
func (m *minInterval) allow(now time.Time, interval time.Duration) bool {
	if !m.last.IsZero() && now.Sub(m.last) < interval {
		return false
	}
	m.last = now
	return true
}

// setClock records the clock offset of the agent from its Hello.
func (c *conn) setClock(h *agentv1.Hello, now time.Time) {
	c.clockMaxCorrection = DefaultClockMaxCorrection
	if h.ClockMaxCorrectionSeconds != nil {
		c.clockMaxCorrection = time.Duration(h.GetClockMaxCorrectionSeconds()) * time.Second
	}
	if t := h.GetAgentTime(); t != nil && t.IsValid() {
		c.clockOffset = t.AsTime().Sub(now).Round(time.Millisecond)
		c.clockKnown = true
	}
}

// ClockStatus describes the clock of a connected agent.
type ClockStatus struct {
	// Offset is agent time minus panel time when the agent connected.
	Offset time.Duration
	// ActionsOK reports whether the agent accepts signed actions at this
	// offset: it corrects its time base by at most its
	// clock.max_correction_seconds and then allows ActionClockSkew.
	ActionsOK bool
}

// Clock returns the clock status of a connected agent; ok is false when the
// agent is not connected or did not send its time.
func (g *Gateway) Clock(agentID uuid.UUID) (ClockStatus, bool) {
	g.mu.RLock()
	c := g.conns[agentID]
	g.mu.RUnlock()
	if c == nil || !c.clockKnown {
		return ClockStatus{}, false
	}
	abs := c.clockOffset.Abs()
	return ClockStatus{Offset: c.clockOffset, ActionsOK: abs <= ActionClockSkew || abs <= c.clockMaxCorrection}, true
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

// enqueue queues a message for the agent and waits while the send queue is
// full, until the connection closes or ctx ends. It never accepts a message
// once the connection is closed: a select with several cases ready picks one
// at random, so done and ctx are checked first.
func (c *conn) enqueue(ctx context.Context, m *agentv1.PanelMessage) bool {
	select {
	case <-c.done:
		return false
	case <-ctx.Done():
		return false
	default:
	}
	select {
	case c.send <- m:
		return true
	case <-c.done:
		return false
	case <-ctx.Done():
		return false
	}
}

// tryEnqueue queues a message only if the send queue has room.
func (c *conn) tryEnqueue(m *agentv1.PanelMessage) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.send <- m:
		return true
	default:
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

// inventoryWarnsPerMinute bounds the "inventory shortened" warnings.
const inventoryWarnsPerMinute = 10

// warnInventoryShortened logs (throttled) that the panel had to shorten an
// inventory to MaxInventoryBytes.
func (g *Gateway) warnInventoryShortened(log *slog.Logger, source string, r inventory.Result) {
	if r.DroppedInterfaces == 0 && !r.Truncated {
		return
	}
	if ok, suppressed, _ := g.invWarns.Allow(g.now(), 0); ok {
		log.Warn("agent inventory too large, shortened", "source", source, "dropped_interfaces", r.DroppedInterfaces,
			"fields_truncated", r.Truncated, "limit_bytes", MaxInventoryBytes, "suppressed", suppressed)
	}
}

// Size limits for data an agent stores in the panel (SECURITY.md 5.2/5.3).
const (
	MaxInventoryBytes    = inventory.MaxBytes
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

// helloJSON validates and encodes inventory and capabilities of a Hello. An
// oversized inventory is not an error: it is shortened (inventory.Bound).
func helloJSON(h *agentv1.Hello) (inv inventory.Result, caps []byte, err error) {
	roots := h.GetCapabilities().GetFileRoots()
	if len(roots) > MaxFileRoots {
		return inv, nil, fmt.Errorf("too many file roots (%d)", len(roots))
	}
	for _, r := range roots {
		if len(r) > MaxFileRootLen {
			return inv, nil, errors.New("file root too long")
		}
	}
	if inv, err = inventory.Bound(h.GetInventory(), MaxInventoryBytes); err != nil {
		return inv, nil, err
	}
	if caps, err = boundedJSON(h.GetCapabilities(), MaxCapabilitiesBytes); err != nil {
		return inv, nil, err
	}
	return inv, caps, nil
}

// logEvent logs an agent event with all agent controlled strings truncated.
func logEvent(log *slog.Logger, ev *agentv1.Event) {
	args := []any{"kind", textutil.Clean(ev.GetKind(), maxEventKindLen), "message", textutil.Clean(ev.GetMessage(), maxEventMessageLen)}
	n := 0
	for k, v := range ev.GetAttributes() {
		if n == maxEventAttributes {
			args = append(args, "attributes_truncated", true)
			break
		}
		args = append(args, "attr."+textutil.Clean(k, maxEventKindLen), textutil.Clean(v, maxEventAttrLen))
		n++
	}
	log.Info("agent event", args...)
}
