// Package gateway implements the mTLS agent gateway: it accepts agent control
// streams, keeps a registry of connected agents and dispatches signed actions.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors returned by Execute.
var (
	ErrNotConnected = errors.New("agent not connected")
	ErrRejected     = errors.New("action rejected by agent")
	ErrDisconnected = errors.New("agent disconnected before completing the action")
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

	mu    sync.RWMutex
	conns map[uuid.UUID]*conn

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
	return &Gateway{pool: pool, q: sqlc.New(pool), ca: ca, signer: signer, log: log, opts: opts, conns: map[uuid.UUID]*conn{}}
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
				c.close(errors.New("heartbeat timeout"))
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
		c.close(errors.New(reason))
	}
}

// Control implements the agent control stream.
func (g *Gateway) Control(stream agentv1.AgentGatewayService_ControlServer) error {
	ctx := stream.Context()
	agentID, kind, serial, err := g.identify(ctx)
	if err != nil {
		g.log.Warn("agent connection rejected", "err", err)
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	if kind != pki.KindNode {
		return status.Error(codes.Unimplemented, "cluster agents are not supported yet")
	}
	log := g.log.With("agent_id", agentID, "cert_serial", serial)

	hello, err := recvHello(stream, g.opts.HelloTimeout)
	if err != nil {
		log.Warn("agent did not send hello", "err", err)
		return status.Error(codes.InvalidArgument, "expected hello")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c := &conn{
		agentID: agentID, serial: serial, caps: hello.GetCapabilities(), version: hello.GetAgentVersion(),
		send: make(chan *agentv1.PanelMessage, 64), pending: map[string]chan outcome{}, cancel: cancel, done: ctx.Done(),
	}
	c.touch()

	invJSON, _ := protojson.Marshal(hello.GetInventory())
	capsJSON, _ := protojson.Marshal(hello.GetCapabilities())
	if err := g.q.SetServerOnline(ctx, sqlc.SetServerOnlineParams{
		ID: agentID, AgentVersion: truncate(hello.GetAgentVersion(), 64), Inventory: invJSON, Capabilities: capsJSON,
	}); err != nil {
		log.Error("mark server online", "err", err)
		return status.Error(codes.Internal, "internal error")
	}

	g.mu.Lock()
	if old := g.conns[agentID]; old != nil {
		old.close(errors.New("replaced by new connection"))
	}
	g.conns[agentID] = c
	g.mu.Unlock()
	log.Info("agent connected", "version", hello.GetAgentVersion())

	defer func() {
		g.mu.Lock()
		if g.conns[agentID] == c {
			delete(g.conns, agentID)
			// Use a fresh context: the stream context is already canceled.
			dbctx, dbcancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := g.q.SetServerOffline(dbctx, agentID); err != nil {
				log.Error("mark server offline", "err", err)
			}
			dbcancel()
		}
		g.mu.Unlock()
		c.failPending(ErrDisconnected)
		log.Info("agent disconnected", "reason", context.Cause(ctx))
	}()

	c.send <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId:                  agentID.String(),
		PanelTime:                timestamppb.Now(),
		HeartbeatIntervalSeconds: uint32(g.opts.HeartbeatInterval / time.Second),
		MetricsIntervalSeconds:   uint32(g.opts.MetricsInterval / time.Second),
		SigningKeys:              g.signer.PublicKeys(),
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
			g.handle(ctx, log, c, msg)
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

func (g *Gateway) handle(ctx context.Context, log *slog.Logger, c *conn, msg *agentv1.AgentMessage) {
	switch m := msg.Msg.(type) {
	case *agentv1.AgentMessage_Heartbeat:
		if c.shouldPersistHeartbeat() {
			if err := g.q.TouchServer(ctx, c.agentID); err != nil {
				log.Warn("touch server", "err", err)
			}
		}
	case *agentv1.AgentMessage_Inventory:
		b, _ := protojson.Marshal(m.Inventory)
		if len(b) <= 64<<10 {
			if err := g.q.SetServerInventory(ctx, sqlc.SetServerInventoryParams{ID: c.agentID, Inventory: b}); err != nil {
				log.Warn("store inventory", "err", err)
			}
		}
	case *agentv1.AgentMessage_ActionAck:
		if m.ActionAck.GetStatus() == agentv1.AckStatus_ACK_STATUS_REJECTED {
			c.resolve(m.ActionAck.GetActionId(), outcome{err: fmt.Errorf("%w: %s", ErrRejected, m.ActionAck.GetReason())})
		}
	case *agentv1.AgentMessage_ActionResult:
		c.resolve(m.ActionResult.GetActionId(), outcome{result: m.ActionResult})
	case *agentv1.AgentMessage_ActionProgress:
		// Progress is surfaced to workflows in later milestones.
	case *agentv1.AgentMessage_Event:
		log.Info("agent event", "kind", m.Event.GetKind(), "message", m.Event.GetMessage())
	case *agentv1.AgentMessage_CertificateRequest:
		g.renewCertificate(ctx, log, c, m.CertificateRequest.GetCsrPem())
	case *agentv1.AgentMessage_Hello:
		log.Warn("unexpected second hello")
	}
}

func (g *Gateway) renewCertificate(ctx context.Context, log *slog.Logger, c *conn, csr []byte) {
	issued, err := g.ca.SignAgentCSR(csr, c.agentID, pki.KindNode, g.opts.CertValidity)
	if err != nil {
		log.Warn("certificate renewal rejected", "err", err)
		return
	}
	if err := g.q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: issued.Serial, AgentID: c.agentID, AgentKind: pki.KindNode, NotAfter: issued.NotAfter}); err != nil {
		log.Error("store renewed certificate", "err", err)
		return
	}
	c.enqueue(&agentv1.PanelMessage{Msg: &agentv1.PanelMessage_CertificateRenewal{CertificateRenewal: &agentv1.CertificateRenewal{
		CertificatePem: issued.PEM, CaBundlePem: g.ca.CertPEM(),
	}}})
	log.Info("agent certificate renewed", "new_serial", issued.Serial, "not_after", issued.NotAfter)
}

// identify validates the verified client certificate against the database.
func (g *Gateway) identify(ctx context.Context) (uuid.UUID, string, string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return uuid.Nil, "", "", errors.New("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.VerifiedChains[0]) == 0 {
		return uuid.Nil, "", "", errors.New("no verified client certificate")
	}
	cert := info.State.VerifiedChains[0][0]
	id, kind, err := pki.AgentIdentity(cert)
	if err != nil {
		return uuid.Nil, "", "", err
	}
	serial := pki.SerialString(cert.SerialNumber)
	rec, err := g.q.GetAgentCert(ctx, serial)
	if err != nil {
		return uuid.Nil, "", "", fmt.Errorf("unknown certificate %s: %w", serial, err)
	}
	if rec.RevokedAt != nil {
		return uuid.Nil, "", "", fmt.Errorf("certificate %s revoked", serial)
	}
	if rec.AgentID != id || rec.AgentKind != kind {
		return uuid.Nil, "", "", errors.New("certificate does not match record")
	}
	if kind == pki.KindNode {
		if _, err := g.q.GetServer(ctx, id); err != nil {
			return uuid.Nil, "", "", fmt.Errorf("server %s not found: %w", id, err)
		}
	}
	return id, kind, serial, nil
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
	signed, err := g.signer.Sign(env)
	if err != nil {
		return nil, err
	}
	ch := c.register(env.ActionId)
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
	caps    *agentv1.Capabilities
	version string
	send    chan *agentv1.PanelMessage
	cancel  context.CancelCauseFunc
	done    <-chan struct{}

	mu            sync.Mutex
	pending       map[string]chan outcome
	seen          time.Time
	lastPersisted time.Time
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

func (c *conn) enqueue(m *agentv1.PanelMessage) bool {
	select {
	case c.send <- m:
		return true
	case <-c.done:
		return false
	}
}

func (c *conn) register(id string) chan outcome {
	ch := make(chan outcome, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	return ch
}

func (c *conn) unregister(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *conn) resolve(id string, o outcome) {
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- o
	}
}

func (c *conn) failPending(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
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
