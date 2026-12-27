// Package tunnel is the panel side of the cluster agent connection
// (docs/ARCHITECTURE.md 2.3, 5.1): it serves ClusterAgentGatewayService on the
// existing mTLS agent listener, keeps a registry of connected cluster agents
// (one per Kubernetes cluster), opens K8S_TUNNEL streams with a signed
// TunnelHeader and offers them as net.Conn, http.RoundTripper and
// client-go rest.Config (Factory).
//
// Mounting: register the gateway on the gRPC server of the agent listener
// next to the node agent gateway:
//
//	grpcSrv := gw.GRPCServer()
//	clusteragentv1.RegisterClusterAgentGatewayServiceServer(grpcSrv, tunnelGW)
//
// Both share the TLS configuration (client certificate of the internal CA
// required). Node agent certificates are refused here, cluster agent
// certificates by the node agent gateway (it only accepts kind "node" for
// servers that exist).
package tunnel

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/logthrottle"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// tunnelDrainTimeout bounds how long a tunnel whose RPC the agent ended
// waits for the reader to consume the remaining frames.
const tunnelDrainTimeout = 30 * time.Second

// defaultStreamCloseGrace bounds how long Gateway.Tunnel waits for writer and
// pump goroutines to exit stream.Send/stream.Recv before returning to gRPC.
const defaultStreamCloseGrace = 2 * time.Second

// Errors of Dial.
var (
	ErrNotConnected   = errors.New("cluster agent not connected")
	ErrTooManyTunnels = errors.New("too many open tunnels for this cluster")
	ErrRejected       = errors.New("tunnel rejected by the cluster agent")
	ErrOpenTimeout    = errors.New("cluster agent did not open the tunnel in time")
	ErrDisconnected   = errors.New("cluster agent disconnected")
)

var (
	errReplaced        = errors.New("replaced by a new connection")
	errHeartbeat       = errors.New("heartbeat timeout")
	errShutdown        = errors.New("panel shutting down")
	errDisconnectedByP = errors.New("disconnected by the panel")
	errControlEnded    = errors.New("control stream ended")
)

func clean(s string, n int) string { return textutil.Clean(s, n) }

// Store is the database access of the gateway (*sqlc.Queries).
type Store interface {
	GetAgentCert(ctx context.Context, serial string) (sqlc.AgentCert, error)
	GetClusterAgent(ctx context.Context, id uuid.UUID) (sqlc.ClusterAgent, error)
	GetK8sCluster(ctx context.Context, id uuid.UUID) (sqlc.K8sCluster, error)
}

var _ Store = (*sqlc.Queries)(nil)

// Signer signs tunnel headers and key sets (*keystore.Signer).
type Signer interface {
	SignTunnelHeader(h *clusteragentv1.TunnelHeader) (*clusteragentv1.SignedTunnelHeader, error)
	SignKeySet(agentID string, issuedAt time.Time) (*agentv1.SignedKeySet, error)
}

// StatusSink receives connection and health changes (clusters.Service).
// Calls are made from the stream goroutine with a bounded context.
type StatusSink interface {
	AgentConnected(ctx context.Context, a AgentInfo, h *clusteragentv1.Hello)
	AgentHeartbeat(ctx context.Context, a AgentInfo, h *clusteragentv1.Health)
	AgentDisconnected(ctx context.Context, a AgentInfo)
}

// Renewer handles CertificateRequest messages (nil: requests are ignored).
type Renewer interface {
	Renew(ctx context.Context, agentID uuid.UUID, cert *x509.Certificate, csrPEM []byte) (*agentv1.CertificateRenewal, error)
	// RetirePredecessors revokes certificates issued before serial.
	RetirePredecessors(ctx context.Context, agentID uuid.UUID, serial string) error
}

// AgentInfo identifies a connected cluster agent.
type AgentInfo struct {
	AgentID   uuid.UUID
	ClusterID uuid.UUID
	Serial    string
	Version   string
	Mode      clusteragentv1.AgentMode
}

// Options configures the gateway (see k8sconfig.Config).
type Options struct {
	HeaderTTL            time.Duration
	OpenTimeout          time.Duration
	MaxTunnelsPerCluster int
	HeartbeatInterval    time.Duration
	MissedHeartbeats     int
	HelloTimeout         time.Duration
	// DBTimeout bounds every database call of a stream (default 5 s).
	DBTimeout time.Duration
	// SendQueue is the size of the per agent send queue (default 64).
	SendQueue int
	// HeartbeatMinInterval is the minimum gap between two heartbeats of one
	// connection that reach the status sink; earlier ones are dropped
	// (default HeartbeatInterval/2, SECURITY.md 4.8).
	HeartbeatMinInterval time.Duration
	// CertRequestMinInterval is the minimum gap between two certificate
	// requests of one connection that reach the renewer (default 1 min,
	// agent.cert_request_min_interval).
	CertRequestMinInterval time.Duration
	// ReconnectGrace is how long the open tunnels of a cluster agent outlive
	// its control stream when no new control stream of the same agent
	// connects (default MissedHeartbeats × HeartbeatInterval, at most 10 min).
	ReconnectGrace time.Duration
}

func (o *Options) setDefaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.HeaderTTL, 30*time.Second)
	if o.HeaderTTL > 60*time.Second {
		o.HeaderTTL = 60 * time.Second
	}
	def(&o.OpenTimeout, 10*time.Second)
	def(&o.HeartbeatInterval, 15*time.Second)
	def(&o.HelloTimeout, 10*time.Second)
	def(&o.DBTimeout, 5*time.Second)
	if o.MaxTunnelsPerCluster <= 0 {
		o.MaxTunnelsPerCluster = 256
	}
	if o.MissedHeartbeats <= 0 {
		o.MissedHeartbeats = 3
	}
	if o.SendQueue <= 0 {
		o.SendQueue = 64
	}
	def(&o.HeartbeatMinInterval, o.HeartbeatInterval/2)
	def(&o.CertRequestMinInterval, time.Minute)
	def(&o.ReconnectGrace, time.Duration(o.MissedHeartbeats)*o.HeartbeatInterval)
	o.ReconnectGrace = min(o.ReconnectGrace, 10*time.Minute)
}

// Gateway serves ClusterAgentGatewayService.
type Gateway struct {
	clusteragentv1.UnimplementedClusterAgentGatewayServiceServer

	store         Store
	signer        Signer
	sink          StatusSink
	renewer       Renewer
	log           *slog.Logger
	opts          Options
	now           func() time.Time
	closeGrace    time.Duration
	identBurst    int
	identRefill   time.Duration
	identCooldown time.Duration
	m             *metrics

	mu      sync.RWMutex
	byClust map[uuid.UUID]*agentConn
	byAgent map[uuid.UUID]*agentConn
	// sessions holds the tunnel sessions by agent id; a session outlives
	// the control streams of its agent (see agentSession).
	sessions map[uuid.UUID]*agentSession
	closing  bool
	// statusLocksMu guards statusLocks; it is never held while locking an
	// entry's mutex.
	statusLocksMu sync.Mutex
	// statusLocks holds ref-counted per-cluster mutexes (see lockStatus).
	statusLocks map[uuid.UUID]*statusLockEntry

	warns *logthrottle.Window
}

type statusLockEntry struct {
	mu   sync.Mutex
	refs int
}

// New returns a gateway. sink and renewer may be nil.
func New(store Store, signer Signer, sink StatusSink, renewer Renewer, log *slog.Logger, opts Options) *Gateway {
	opts.setDefaults()
	if log == nil {
		log = slog.Default()
	}
	return &Gateway{store: store, signer: signer, sink: sink, renewer: renewer, log: log, opts: opts, now: time.Now,
		closeGrace: defaultStreamCloseGrace, identBurst: defaultIdentifyBurst,
		identRefill: defaultIdentifyRefillInterval, identCooldown: defaultIdentifyErrorCooldown,
		m: newMetrics(), byClust: map[uuid.UUID]*agentConn{}, byAgent: map[uuid.UUID]*agentConn{},
		sessions: map[uuid.UUID]*agentSession{}, statusLocks: map[uuid.UUID]*statusLockEntry{},
		warns: logthrottle.New(time.Minute, 10)}
}

// Collectors returns the Prometheus collectors of the gateway
// (zenitdeck_cluster_agents_connected, zenitdeck_k8s_tunnels_total{result},
// zenitdeck_k8s_tunnels_open, zenitdeck_cluster_agent_messages_dropped_total{kind}).
func (g *Gateway) Collectors() []prometheus.Collector { return g.m.collectors() }

// agentConn is one control stream of a connected cluster agent. Its tunnels
// belong to the agent's session (sess), which outlives the control stream.
type agentConn struct {
	info   AgentInfo
	cert   *x509.Certificate
	send   chan *clusteragentv1.ClusterPanelMessage
	cancel context.CancelCauseFunc
	done   <-chan struct{}
	sess   *agentSession // set by register, then constant

	lastSeen atomic.Int64 // unix nanos

	ended bool // guarded by sess.pmu: no new pending opens via this stream
	warns *logthrottle.Window

	// Per connection budgets of messages that reach the database; only
	// used by the receive goroutine.
	heartbeatGate minInterval
	certGate      minInterval
	dropWarns     *logthrottle.Window
}

type tunnelStream struct {
	stream clusteragentv1.ClusterAgentGatewayService_TunnelServer
	// notAfter is the expiry of the client certificate the stream was
	// authenticated with; the tunnel ends then.
	notAfter time.Time
	ended    chan struct{}
	once     sync.Once

	mu         sync.Mutex
	conn       *Conn
	onDone     func()
	closed     bool
	attached   chan struct{}
	attachOnce sync.Once
	doneOnce   sync.Once
}

func (t *tunnelStream) attachConn(c *Conn, onDone func()) bool {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return false
	}
	t.conn = c
	t.onDone = onDone
	t.mu.Unlock()
	if t.attached != nil {
		t.attachOnce.Do(func() { close(t.attached) })
	}
	return true
}

func (t *tunnelStream) end() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	if t.attached != nil {
		t.attachOnce.Do(func() { close(t.attached) })
	}
	t.once.Do(func() { close(t.ended) })
}

func (t *tunnelStream) finish() {
	t.mu.Lock()
	fn := t.onDone
	t.mu.Unlock()
	if fn != nil {
		t.doneOnce.Do(fn)
	}
}

// IsConnected reports whether the agent of the cluster is connected.
func (g *Gateway) IsConnected(clusterID uuid.UUID) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.byClust[clusterID]
	return ok
}

// Agent returns the connected agent of a cluster.
func (g *Gateway) Agent(clusterID uuid.UUID) (AgentInfo, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	c, ok := g.byClust[clusterID]
	if !ok {
		return AgentInfo{}, false
	}
	return c.info, true
}

// Disconnect closes the connection of a cluster's agent and cuts all its
// tunnels at once, including tunnels that outlive a control stream
// reconnect (cluster deleted or re-imported, certificates revoked).
func (g *Gateway) Disconnect(clusterID uuid.UUID) {
	g.mu.Lock()
	c := g.byClust[clusterID]
	var cut []*agentSession
	for _, s := range g.sessions {
		if s.clusterID == clusterID {
			cut = append(cut, g.detachLocked(s))
		}
	}
	g.mu.Unlock()
	if c != nil {
		c.cancel(errDisconnectedByP)
	}
	for _, s := range cut {
		g.kill(s, errDisconnectedByP)
	}
}

// Shutdown closes all connections and tunnels and refuses new ones.
func (g *Gateway) Shutdown() {
	g.mu.Lock()
	g.closing = true
	conns := make([]*agentConn, 0, len(g.byClust))
	for _, c := range g.byClust {
		conns = append(conns, c)
	}
	cut := make([]*agentSession, 0, len(g.sessions))
	for _, s := range g.sessions {
		cut = append(cut, g.detachLocked(s))
	}
	g.mu.Unlock()
	for _, c := range conns {
		c.cancel(errShutdown)
	}
	for _, s := range cut {
		g.kill(s, errShutdown)
	}
}

// Run checks heartbeats until ctx ends.
func (g *Gateway) Run(ctx context.Context) {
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

func (g *Gateway) checkLiveness(now time.Time) {
	limit := time.Duration(g.opts.MissedHeartbeats) * g.opts.HeartbeatInterval
	g.mu.RLock()
	var dead []*agentConn
	for _, c := range g.byClust {
		if now.Sub(time.Unix(0, c.lastSeen.Load())) > limit {
			dead = append(dead, c)
		}
		if c.cert != nil && now.After(c.cert.NotAfter) {
			dead = append(dead, c)
		}
	}
	g.mu.RUnlock()
	for _, c := range dead {
		c.cancel(errHeartbeat)
	}
}

// PushSigningKeys sends the current signing keys to every connected cluster
// agent (after a key rotation stage/activate, like Gateway.PushSigningKeys of
// the node agent gateway). It returns the number of agents notified.
func (g *Gateway) PushSigningKeys(ctx context.Context) int {
	g.mu.RLock()
	conns := make([]*agentConn, 0, len(g.byClust))
	for _, c := range g.byClust {
		conns = append(conns, c)
	}
	g.mu.RUnlock()
	n := 0
	for _, c := range conns {
		ks, err := g.signer.SignKeySet(c.info.AgentID.String(), g.now())
		if err != nil {
			g.log.Error("sign key set for cluster agent", "err", err)
			continue
		}
		if c.enqueue(ctx, &clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_SigningKeysUpdate{
			SigningKeysUpdate: &agentv1.SigningKeysUpdate{SignedSigningKeys: ks}}}) {
			n++
		}
	}
	return n
}

// identity is the authenticated identity of a stream.
type identity struct {
	agentID uuid.UUID
	serial  string
	cert    *x509.Certificate
}

func peerCert(ctx context.Context) (*x509.Certificate, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, errors.New("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.VerifiedChains[0]) == 0 {
		return nil, errors.New("no verified client certificate")
	}
	return info.State.VerifiedChains[0][0], nil
}

// certIdentity extracts the cluster agent identity of a verified certificate.
func certIdentity(cert *x509.Certificate) (identity, error) {
	id, kind, err := pki.AgentIdentity(cert)
	if err != nil {
		return identity{}, err
	}
	if kind != pki.KindCluster {
		return identity{}, fmt.Errorf("certificate of a %s agent", kind)
	}
	return identity{agentID: id, serial: pki.SerialString(cert.SerialNumber), cert: cert}, nil
}

// identify checks the client certificate against agent_certs and
// cluster_agents. Database errors yield Unavailable (the agent retries),
// everything else PermissionDenied.
func (g *Gateway) identify(ctx context.Context) (identity, sqlc.ClusterAgent, error) {
	denied := func(err error) error {
		g.m.rejected.Inc()
		g.log.Warn("cluster agent connection rejected", "err", err)
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	cert, err := peerCert(ctx)
	if err != nil {
		return identity{}, sqlc.ClusterAgent{}, denied(err)
	}
	id, err := certIdentity(cert)
	if err != nil {
		return identity{}, sqlc.ClusterAgent{}, denied(err)
	}
	agent, err := g.identifyIdentity(ctx, id)
	if err != nil {
		return identity{}, sqlc.ClusterAgent{}, err
	}
	return id, agent, nil
}

func (g *Gateway) identifyIdentity(ctx context.Context, id identity) (sqlc.ClusterAgent, error) {
	denied := func(err error) error {
		g.m.rejected.Inc()
		g.log.Warn("cluster agent connection rejected", "err", err)
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	unavailable := func(err error) error {
		g.log.Error("cluster agent identity check failed", "err", err)
		return status.Error(codes.Unavailable, "panel temporarily unavailable, retry later")
	}
	dctx, cancel := context.WithTimeout(ctx, g.opts.DBTimeout)
	defer cancel()
	rec, err := g.store.GetAgentCert(dctx, id.serial)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return sqlc.ClusterAgent{}, denied(fmt.Errorf("unknown certificate %s", id.serial))
	case err != nil:
		return sqlc.ClusterAgent{}, unavailable(err)
	}
	if rec.RevokedAt != nil {
		return sqlc.ClusterAgent{}, denied(fmt.Errorf("certificate %s revoked", id.serial))
	}
	if rec.AgentID != id.agentID || rec.AgentKind != pki.KindCluster {
		return sqlc.ClusterAgent{}, denied(errors.New("certificate does not match record"))
	}
	agent, err := g.store.GetClusterAgent(dctx, id.agentID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return sqlc.ClusterAgent{}, denied(fmt.Errorf("cluster agent %s not found", id.agentID))
	case err != nil:
		return sqlc.ClusterAgent{}, unavailable(err)
	}
	if agent.RetiredAt != nil {
		return sqlc.ClusterAgent{}, denied(fmt.Errorf("cluster agent %s retired", id.agentID))
	}
	return agent, nil
}

// verifyPreviousSerial re-checks a non-current session certificate against the
// database with per-serial in-flight coalescing, DB-error backoff, and rate
// limiting so repeated tunnel attempts cannot amplify DB load.
func (g *Gateway) verifyPreviousSerial(ctx context.Context, s *agentSession, id identity, keepSerials []string) error {
	if s.ctx.Err() != nil {
		return status.Error(codes.Unavailable, "cluster agent disconnected")
	}
	now := g.now()
	s.imu.Lock()
	for k := range s.identifies {
		if !slices.Contains(keepSerials, k) {
			delete(s.identifies, k)
		}
	}
	st := s.identifies[id.serial]
	if st == nil {
		st = &serialIdentify{}
		s.identifies[id.serial] = st
	}
	if st.inflight != nil {
		call := st.inflight
		s.imu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if now.Before(st.errUntil) && st.lastErr != nil {
		err := st.lastErr
		s.imu.Unlock()
		return err
	}
	if !st.allow(now, g.identBurst, g.identRefill) {
		s.imu.Unlock()
		return status.Error(codes.ResourceExhausted, "certificate check rate limited, retry later")
	}
	call := &identifyCall{done: make(chan struct{})}
	st.inflight = call
	s.imu.Unlock()

	err := func() (identErr error) {
		identErr = status.Error(codes.Internal, "internal error")
		defer func() {
			if status.Code(identErr) == codes.PermissionDenied {
				// Not accepted any more (revoked, retired): forget the serial
				// before clearing inflight so later streams are refused without
				// a database lookup.
				g.mu.Lock()
				s.serials = slices.DeleteFunc(s.serials, func(v string) bool { return v == id.serial })
				g.mu.Unlock()
			}
			s.imu.Lock()
			if cur := s.identifies[id.serial]; cur == st {
				cur.inflight = nil
				switch {
				case status.Code(identErr) == codes.PermissionDenied:
					delete(s.identifies, id.serial)
				case identErr != nil && s.ctx.Err() == nil:
					cur.lastErr = identErr
					cur.errUntil = g.now().Add(g.identCooldown)
				case identErr == nil:
					cur.lastErr = nil
					cur.errUntil = time.Time{}
				}
			}
			s.imu.Unlock()
			call.err = identErr
			close(call.done)
		}()
		_, identErr = g.identifyIdentity(s.ctx, id)
		return identErr
	}()
	return err
}

// Control implements ClusterAgentGatewayServiceServer.
func (g *Gateway) Control(stream clusteragentv1.ClusterAgentGatewayService_ControlServer) (err error) {
	ctx := stream.Context()
	id, agent, err := g.identify(ctx)
	if err != nil {
		return err
	}
	log := g.log.With("agent_id", id.agentID, "cluster_id", agent.K8sClusterID)
	hello, err := recvHello(stream, g.opts.HelloTimeout)
	if err != nil {
		log.Info("cluster agent hello failed", "err", err)
		return status.Error(codes.InvalidArgument, "expected Hello")
	}
	if hello.GetClusterId() != agent.K8sClusterID.String() {
		g.m.rejected.Inc()
		log.Warn("cluster agent reports another cluster id", "reported", clean(hello.GetClusterId(), 64))
		return status.Error(codes.PermissionDenied, "cluster id does not match the registration")
	}
	dctx, dcancel := context.WithTimeout(ctx, g.opts.DBTimeout)
	cl, err := g.store.GetK8sCluster(dctx, agent.K8sClusterID)
	dcancel()
	if errors.Is(err, pgx.ErrNoRows) {
		return status.Error(codes.PermissionDenied, "cluster no longer exists")
	} else if err != nil {
		log.Error("load cluster", "err", err)
		return status.Error(codes.Unavailable, "panel temporarily unavailable, retry later")
	}
	if want := modeFromDB(cl.AgentMode); hello.GetMode() != want {
		// The panel trusts its own record; a mismatch is only reported.
		log.Warn("cluster agent mode differs from the import", "reported", hello.GetMode().String(), "imported", cl.AgentMode)
	}

	cctx, cancel := context.WithCancelCause(ctx)
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic in cluster agent stream", "panic", r, "stack", string(debug.Stack()))
			err = status.Error(codes.Internal, "internal error")
		}
		cancel(nil)
	}()
	c := &agentConn{
		info: AgentInfo{AgentID: id.agentID, ClusterID: agent.K8sClusterID, Serial: id.serial,
			Version: clean(hello.GetAgentVersion(), 64), Mode: modeFromDB(cl.AgentMode)},
		cert: id.cert, send: make(chan *clusteragentv1.ClusterPanelMessage, g.opts.SendQueue),
		cancel: cancel, done: cctx.Done(),
		warns: logthrottle.New(time.Minute, 5), dropWarns: logthrottle.New(time.Minute, 1),
	}
	c.lastSeen.Store(g.now().UnixNano())

	ks, err := g.signer.SignKeySet(id.agentID.String(), g.now())
	if err != nil {
		log.Error("sign key set", "err", err)
		return status.Error(codes.Internal, "internal error")
	}
	if err := stream.Send(&clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_Welcome{Welcome: &clusteragentv1.Welcome{
		AgentId: id.agentID.String(), PanelTime: timestamppb.New(g.now()),
		HeartbeatIntervalSeconds: uint32(g.opts.HeartbeatInterval / time.Second), SignedSigningKeys: ks,
	}}}); err != nil {
		return err
	}
	if !g.connect(ctx, c, hello) {
		return status.Error(codes.Unavailable, "panel shutting down")
	}
	defer g.unregister(c, log)
	log.Info("cluster agent connected", "version", c.info.Version, "mode", c.info.Mode.String())
	if g.renewer != nil {
		rctx, rcancel := context.WithTimeout(ctx, g.opts.DBTimeout)
		if err := g.renewer.RetirePredecessors(rctx, id.agentID, id.serial); err != nil {
			log.Warn("retire previous cluster agent certificates", "err", err)
		}
		rcancel()
	}

	go g.sendLoop(cctx, stream, c, log)
	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			c.lastSeen.Store(g.now().UnixNano())
			g.handle(cctx, log, c, msg)
		}
	}()
	select {
	case <-cctx.Done():
		cause := context.Cause(cctx)
		log.Info("cluster agent disconnected", "reason", cause)
		if errors.Is(cause, errReplaced) || errors.Is(cause, errShutdown) || errors.Is(cause, errDisconnectedByP) || errors.Is(cause, errHeartbeat) {
			return status.Error(codes.Unavailable, cause.Error())
		}
		return nil
	case err := <-recvErr:
		log.Info("cluster agent stream closed", "err", err)
		return nil
	}
}

func modeFromDB(m string) clusteragentv1.AgentMode {
	if m == "full" {
		return clusteragentv1.AgentMode_AGENT_MODE_FULL
	}
	return clusteragentv1.AgentMode_AGENT_MODE_READONLY
}

func recvHello(stream clusteragentv1.ClusterAgentGatewayService_ControlServer, timeout time.Duration) (*clusteragentv1.Hello, error) {
	type res struct {
		m   *clusteragentv1.ClusterAgentMessage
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
		if r.m.GetHello() == nil {
			return nil, errors.New("first message is not Hello")
		}
		return r.m.GetHello(), nil
	case <-time.After(timeout):
		return nil, errors.New("hello timeout")
	}
}

func (g *Gateway) register(c *agentConn) bool {
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return false
	}
	old := g.byClust[c.info.ClusterID]
	if a := g.byAgent[c.info.AgentID]; a != nil && a != old {
		a.cancel(errReplaced)
	}
	_, cut := g.sessionForLocked(c)
	g.byClust[c.info.ClusterID] = c
	g.byAgent[c.info.AgentID] = c
	g.mu.Unlock()
	for _, s := range cut {
		g.kill(s, errAgentSuperseded)
	}
	if old != nil {
		old.cancel(errReplaced)
		g.mu.Lock()
		if g.byAgent[old.info.AgentID] == old {
			delete(g.byAgent, old.info.AgentID)
		}
		g.mu.Unlock()
	} else {
		g.m.connected.Inc()
	}
	return true
}

// connect registers c and reports it online. The status lock orders this
// online write against the offline write of a predecessor whose stream is
// still ending (see unregister).
func (g *Gateway) connect(ctx context.Context, c *agentConn, hello *clusteragentv1.Hello) bool {
	unlock := g.lockStatus(c.info.ClusterID)
	defer unlock()
	if !g.register(c) {
		return false
	}
	if g.sink != nil {
		sctx, cancel := context.WithTimeout(ctx, g.opts.DBTimeout)
		g.sink.AgentConnected(sctx, c.info, hello)
		cancel()
	}
	return true
}

// lockStatus acquires the lock that serializes the connect and disconnect
// status writes of one cluster and returns an unlock function that removes the
// entry once no caller holds or waits on it.
func (g *Gateway) lockStatus(clusterID uuid.UUID) func() {
	g.statusLocksMu.Lock()
	e := g.statusLocks[clusterID]
	if e == nil {
		e = &statusLockEntry{}
		g.statusLocks[clusterID] = e
	}
	e.refs++
	g.statusLocksMu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		g.statusLocksMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(g.statusLocks, clusterID)
		}
		g.statusLocksMu.Unlock()
	}
}

func (g *Gateway) unregister(c *agentConn, log *slog.Logger) {
	// Dial must not queue new opens on this stream any more.
	c.cancel(errControlEnded)
	g.detachConn(c)
	// Held until the offline write is done: a reconnecting agent registers
	// and writes "online" only afterwards, or it registered first and this
	// connection is no longer current.
	unlock := g.lockStatus(c.info.ClusterID)
	defer unlock()
	g.mu.Lock()
	current := g.byClust[c.info.ClusterID] == c
	if current {
		delete(g.byClust, c.info.ClusterID)
	}
	if g.byAgent[c.info.AgentID] == c {
		delete(g.byAgent, c.info.AgentID)
	}
	g.mu.Unlock()
	if !current {
		return // replaced: the new connection owns the status
	}
	g.m.connected.Dec()
	if g.sink != nil {
		sctx, cancel := context.WithTimeout(context.Background(), g.opts.DBTimeout)
		g.sink.AgentDisconnected(sctx, c.info)
		cancel()
	}
}

func (g *Gateway) sendLoop(ctx context.Context, stream clusteragentv1.ClusterAgentGatewayService_ControlServer, c *agentConn, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-c.send:
			if err := stream.Send(m); err != nil {
				log.Info("send to cluster agent failed", "err", err)
				c.cancel(fmt.Errorf("send: %w", err))
				return
			}
		}
	}
}

// enqueue queues m while ctx and the connection live.
func (c *agentConn) enqueue(ctx context.Context, m *clusteragentv1.ClusterPanelMessage) bool {
	select {
	case c.send <- m:
		return true
	case <-ctx.Done():
		return false
	case <-c.done:
		return false
	}
}

func (g *Gateway) handle(ctx context.Context, log *slog.Logger, c *agentConn, msg *clusteragentv1.ClusterAgentMessage) {
	switch m := msg.GetMsg().(type) {
	case *clusteragentv1.ClusterAgentMessage_Heartbeat:
		// lastSeen was updated by the caller: a dropped heartbeat still
		// keeps the connection alive.
		if g.sink != nil && m.Heartbeat.GetHealth() != nil {
			if !c.heartbeatGate.allow(g.now(), g.opts.HeartbeatMinInterval) {
				g.dropMessage(log, c, dropHeartbeat, g.opts.HeartbeatMinInterval)
				return
			}
			sctx, cancel := context.WithTimeout(ctx, g.opts.DBTimeout)
			g.sink.AgentHeartbeat(sctx, c.info, m.Heartbeat.GetHealth())
			cancel()
		}
	case *clusteragentv1.ClusterAgentMessage_TunnelAck:
		ack := m.TunnelAck
		if ack.GetAccepted() {
			return
		}
		if c.sess != nil {
			c.sess.reject(ack.GetStreamId(), clean(ack.GetReason(), 256))
		}
	case *clusteragentv1.ClusterAgentMessage_CertificateRequest:
		if g.renewer == nil {
			return
		}
		if !c.certGate.allow(g.now(), g.opts.CertRequestMinInterval) {
			g.dropMessage(log, c, dropCertRequest, g.opts.CertRequestMinInterval)
			return
		}
		rctx, cancel := context.WithTimeout(ctx, g.opts.DBTimeout)
		renewal, err := g.renewer.Renew(rctx, c.info.AgentID, c.cert, m.CertificateRequest.GetCsrPem())
		cancel()
		if err != nil {
			if ok, sup, _ := c.warns.Allow(g.now(), 0); ok {
				log.Warn("cluster agent certificate renewal refused", "err", err, "suppressed", sup)
			}
			return
		}
		c.enqueue(ctx, &clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_CertificateRenewal{CertificateRenewal: renewal}})
	case *clusteragentv1.ClusterAgentMessage_Event:
		if ok, sup, _ := c.warns.Allow(g.now(), 0); ok {
			log.Info("cluster agent event", "kind", clean(m.Event.GetKind(), 64), "message", clean(m.Event.GetMessage(), 512), "suppressed", sup)
		}
	case *clusteragentv1.ClusterAgentMessage_Hello:
		// A second Hello is ignored.
	}
}

// dropMessage counts a message dropped by a per connection budget and warns
// at most once per minute and connection.
func (g *Gateway) dropMessage(log *slog.Logger, c *agentConn, kind string, interval time.Duration) {
	g.m.dropped.WithLabelValues(kind).Inc()
	if ok, sup, _ := c.dropWarns.Allow(g.now(), 0); ok {
		log.Warn("cluster agent message dropped: sent too often", "kind", kind, "min_interval", interval, "suppressed", sup)
	}
}

// minInterval lets one event pass per interval (the first always passes).
type minInterval struct {
	last time.Time
}

func (m *minInterval) allow(now time.Time, interval time.Duration) bool {
	if !m.last.IsZero() && now.Sub(m.last) < interval {
		return false
	}
	m.last = now
	return true
}

// detachConn ends c in its session. Without a successor the opens pending
// on c fail at once and the session with its tunnels lives on for
// ReconnectGrace.
func (g *Gateway) detachConn(c *agentConn) {
	s := c.sess
	if s == nil {
		return
	}
	g.mu.Lock()
	current := s.ctrl == c
	kill := current && g.orphanLocked(s)
	g.mu.Unlock()
	s.endConn(c, current)
	if kill {
		g.kill(s, errControlEnded)
	} else if current && s.tunnels.Load() > 0 {
		g.log.Info("cluster agent control stream gone, keeping its tunnels for a reconnect",
			"agent_id", s.agentID, "cluster_id", s.clusterID, "tunnels", s.tunnels.Load(), "grace", g.opts.ReconnectGrace)
	}
}

// Dial opens a tunnel to the cluster's API server for one identity and
// returns it as net.Conn (raw HTTP/1.1, see Conn). The tunnel header is
// signed and valid for Options.HeaderTTL; it authorizes exactly this stream.
//
// An open tunnel belongs to the agent's session, not to the control stream
// it was opened through: it survives a reconnect of the same agent (see
// agentSession) and ends when the session is cut.
func (g *Gateway) Dial(ctx context.Context, clusterID uuid.UUID, id Identity) (*Conn, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	g.mu.RLock()
	c := g.byClust[clusterID]
	g.mu.RUnlock()
	if c == nil {
		g.m.tunnels.WithLabelValues(resultNotConnected).Inc()
		return nil, ErrNotConnected
	}
	s := c.sess
	if !s.acquire(g.opts.MaxTunnelsPerCluster) {
		g.m.tunnels.WithLabelValues(resultLimit).Inc()
		return nil, ErrTooManyTunnels
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { s.tunnels.Add(-1) }) }

	streamID := uuid.NewString()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		release()
		return nil, err
	}
	now := g.now()
	hdr := &clusteragentv1.TunnelHeader{
		ClusterId: clusterID.String(), AgentId: c.info.AgentID.String(), StreamId: streamID,
		ImpersonateUser: id.User, ImpersonateGroups: id.Groups,
		IssuedAt: timestamppb.New(now), ExpiresAt: timestamppb.New(now.Add(g.opts.HeaderTTL)),
		Nonce: nonce, ReadOnlyBackground: id.Background,
		RequestedBy: clean(id.RequestedBy, 64), AuditId: id.AuditID,
	}
	signed, err := g.signer.SignTunnelHeader(hdr)
	if err != nil {
		release()
		return nil, fmt.Errorf("sign tunnel header: %w", err)
	}
	p, ok := s.addPending(streamID, c)
	if !ok {
		release()
		return nil, ErrDisconnected
	}
	fail := func(err error) (*Conn, error) {
		s.removePending(streamID, p)
		release()
		return nil, err
	}
	timer := time.NewTimer(g.opts.OpenTimeout)
	defer timer.Stop()
	if !c.enqueue(ctx, &clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_TunnelOpen{
		TunnelOpen: &clusteragentv1.TunnelOpen{StreamId: streamID, Header: signed}}}) {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		return fail(ErrDisconnected)
	}
	// The wait does not end with c: after a replacement by a new control
	// stream of the same agent (certificate renewal) the agent may still
	// open the tunnel. p.gone reports the end of c without successor.
	select {
	case ts := <-p.ch:
		g.m.tunnels.WithLabelValues(resultOK).Inc()
		g.m.open.Inc()
		onDone := func() {
			release()
			g.m.open.Dec()
		}
		conn := newConn(ts.stream, streamID, clusterID.String(), ts.end)
		if !ts.attachConn(conn, onDone) {
			_ = conn.Close()
			onDone()
			return nil, ErrDisconnected
		}
		go g.watchTunnel(s, ts, conn)
		return conn, nil
	case reason := <-p.rejected:
		g.m.tunnels.WithLabelValues(resultRejected).Inc()
		return fail(fmt.Errorf("%w: %s", ErrRejected, reason))
	case <-timer.C:
		g.m.tunnels.WithLabelValues(resultTimeout).Inc()
		return fail(ErrOpenTimeout)
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-p.gone:
		return fail(ErrDisconnected)
	case <-s.ctx.Done():
		return fail(ErrDisconnected)
	}
}

// watchTunnel ends an open tunnel with its session or when the certificate
// its stream was authenticated with expires. When the agent ends the Tunnel
// RPC, the frames received before are still read (the pump reports the end
// after them); the tunnel is closed once the reader saw the end, or after
// tunnelDrainTimeout.
func (g *Gateway) watchTunnel(s *agentSession, ts *tunnelStream, conn *Conn) {
	expiry := time.NewTimer(max(ts.notAfter.Sub(g.now()), 0))
	defer expiry.Stop()
	select {
	case <-s.ctx.Done():
		_ = conn.Close()
	case <-expiry.C:
		g.log.Info("cluster agent tunnel closed: certificate expired", "agent_id", s.agentID, "stream_id", conn.StreamID())
		_ = conn.Close()
	case <-ts.stream.Context().Done():
		t := time.NewTimer(tunnelDrainTimeout)
		defer t.Stop()
		select {
		case <-conn.pumpDone:
		case <-s.ctx.Done():
		case <-expiry.C:
		case <-t.C:
		case <-conn.Done():
		}
		_ = conn.Close()
	case <-conn.Done():
	}
}

// Tunnel implements ClusterAgentGatewayServiceServer. The stream must come
// from an agent with a live session and start with TunnelHello for a
// pending TunnelOpen. It must be authenticated with the certificate of the
// agent's current control stream, or with the one of its previous control
// stream (certificate renewal: the agent may still open a tunnel through
// its old connection) while that one is still valid (checked against
// agent_certs and cluster_agents like a control stream).
func (g *Gateway) Tunnel(stream clusteragentv1.ClusterAgentGatewayService_TunnelServer) error {
	ctx := stream.Context()
	cert, err := peerCert(ctx)
	if err != nil {
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	id, err := certIdentity(cert)
	if err != nil {
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	g.mu.RLock()
	s := g.sessions[id.agentID]
	var current, known bool
	var serials []string
	if s != nil {
		current = s.ctrl != nil && s.ctrl.info.Serial == id.serial
		known = slices.Contains(s.serials, id.serial)
		if !current && known {
			serials = slices.Clone(s.serials)
		}
	}
	g.mu.RUnlock()
	if s == nil || !known {
		// Tunnels are only accepted from an agent whose control stream
		// connected with this (already checked) certificate.
		return status.Error(codes.FailedPrecondition, "no control stream for this certificate")
	}
	if !current {
		// During ReconnectGrace (or without any pending TunnelOpen) no stream
		// can be claimed, so refuse without touching the database.
		if !s.hasPending() {
			return status.Error(codes.NotFound, "unknown or expired tunnel")
		}
		// Previous certificate: it must still be valid now (not revoked,
		// e.g. retired after the renewal, agent not retired).
		if err := g.verifyPreviousSerial(ctx, s, id, serials); err != nil {
			return err
		}
	}
	type first struct {
		f   *clusteragentv1.TunnelFrame
		err error
	}
	ch := make(chan first, 1)
	go func() {
		f, err := stream.Recv()
		ch <- first{f, err}
	}()
	var f *clusteragentv1.TunnelFrame
	openTimer := time.NewTimer(g.opts.OpenTimeout)
	defer openTimer.Stop()
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		f = r.f
	case <-openTimer.C:
		return status.Error(codes.DeadlineExceeded, "expected TunnelHello")
	case <-ctx.Done():
		<-ch
		return ctx.Err()
	case <-s.ctx.Done():
		return status.Error(codes.Unavailable, "cluster agent disconnected")
	}
	hello := f.GetHello()
	if hello == nil || hello.GetStreamId() == "" || (f.GetStreamId() != "" && f.GetStreamId() != hello.GetStreamId()) {
		return status.Error(codes.InvalidArgument, "expected TunnelHello")
	}
	ts := &tunnelStream{stream: stream, notAfter: cert.NotAfter, ended: make(chan struct{}), attached: make(chan struct{})}
	if !s.claim(hello.GetStreamId(), ts) {
		if ok, sup, _ := g.warns.Allow(g.now(), 0); ok {
			g.log.Info("cluster agent opened an unknown tunnel", "agent_id", id.agentID, "suppressed", sup)
		}
		return status.Error(codes.NotFound, "unknown or expired tunnel")
	}
	var retErr error
	select {
	case <-ts.ended:
	case <-ctx.Done():
	case <-s.ctx.Done():
		retErr = status.Error(codes.Unavailable, "cluster agent disconnected")
	}
	g.waitTunnelStream(ts, ctx.Done(), id.agentID, hello.GetStreamId())
	ts.finish()
	return retErr
}

// waitTunnelStream waits for the Conn writer and pump goroutines to exit
// stream.Send and stream.Recv before Gateway.Tunnel returns to gRPC.
func (g *Gateway) waitTunnelStream(ts *tunnelStream, ctxDone <-chan struct{}, agentID uuid.UUID, streamID string) {
	<-ts.attached
	ts.mu.Lock()
	c := ts.conn
	ts.mu.Unlock()
	if c == nil {
		return
	}
	select {
	case <-ctxDone:
		c.stopIO()
	default:
		_ = c.Close()
	}
	timer := time.NewTimer(g.closeGrace)
	defer timer.Stop()
	for _, ch := range []<-chan struct{}{c.writeDone, c.recvDone} {
		select {
		case <-ch:
		case <-timer.C:
			g.log.Debug("cluster agent tunnel stream did not drain before returning", "agent_id", agentID, "stream_id", streamID)
			return
		}
	}
}
