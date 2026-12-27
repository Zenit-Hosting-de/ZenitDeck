// Package conn maintains the cluster agent's control stream to the panel
// (ClusterAgentGatewayService.Control) and opens a Tunnel stream for every
// TunnelOpen whose signed header passes tunnelauth.
//
// Like the node agent it dials the gateway with mTLS (TLS 1.3, client
// certificate from the Secret, only the pinned CA as trust anchor), sends
// Hello, waits for Welcome, then sends heartbeats with the cluster health,
// renews its certificate after 2/3 of the lifetime and accepts signing key
// updates that are signed with an already trusted key. It reconnects with
// exponential backoff and jitter.
//
// Open tunnels do not belong to the control session: each one holds its own
// Tunnel stream and a reference to the gRPC connection it was opened on, so
// a control stream reconnect (including the one after a certificate renewal)
// leaves running watch/exec/port-forward tunnels alive. When Run's context
// ends (SIGTERM), the agent stops accepting tunnels, keeps the control
// stream up and lets the open tunnels finish for at most
// tunnel.shutdown_grace_seconds before it cancels them.
package conn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"regexp"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/clock"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/health"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/tunnelauth"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
	"github.com/zenit-hosting-de/zenitdeck/proto/tunnel"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// Timing defaults.
const (
	WelcomeTimeout    = 30 * time.Second
	KeepaliveInterval = 30 * time.Second
	KeepaliveTimeout  = 10 * time.Second
	RenewalRetry      = 10 * time.Minute
	ClockSkewWarning  = 30 * time.Second
	// tunnelDrain bounds how long a closed tunnel waits for the panel to end
	// the stream before it is canceled; after the shutdown grace period it
	// also bounds the wait for the canceled tunnels to end.
	tunnelDrain   = 10 * time.Second
	stableSession = 10 * time.Second
	// After the shutdown grace period the remaining tunnels are closed
	// (TunnelClose with reasonShuttingDown) and get shutdownCloseWait to
	// end; then their streams are canceled and Run waits at most
	// shutdownCancelWait more. Both are short so that grace plus these stay
	// below the default pod terminationGracePeriodSeconds.
	shutdownCloseWait  = 2 * time.Second
	shutdownCancelWait = time.Second
)

var errCertRenewed = errors.New("certificate renewed")

// reasonShuttingDown is sent to the panel for tunnels refused or canceled
// because the agent stops.
const reasonShuttingDown = "cluster agent shutting down"

var streamIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Store persists identity changes (implemented by state.Store).
type Store interface {
	SaveCertificate(ctx context.Context, certPEM, caPEM []byte) error
	SaveIdentity(ctx context.Context, id identity.Identity) error
}

// TunnelConn is a verified tunnel handed to the HTTP server.
type TunnelConn struct {
	*tunnel.Conn
	Grant *tunnelauth.Grant
}

// ConnContext is the http.Server ConnContext hook that puts the grant of a
// TunnelConn into the request context.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*TunnelConn); ok {
		return tunnelauth.WithGrant(ctx, tc.Grant)
	}
	return ctx
}

// Options configures a Client.
type Options struct {
	Config     config.Config
	Material   *identity.Material
	Store      Store
	Verifier   *security.Verifier
	Authorizer *tunnelauth.Authorizer
	Clock      *clock.Clock
	Health     *health.Checker
	// Deliver hands an accepted tunnel to the HTTP server (tunnel.Listener.Deliver).
	Deliver     func(ctx context.Context, c net.Conn) error
	Version     string
	Logger      *slog.Logger
	DialOptions []grpc.DialOption
}

// Client is the control connection. Run it once.
type Client struct {
	opts Options
	log  *slog.Logger
	sem  chan struct{}

	// tunnels counts the open tunnels independently of the control session.
	tunnels tunnelSet
	// closeCtx is canceled when the shutdown grace period is over: every
	// open tunnel is then closed with reasonShuttingDown.
	closeCtx     context.Context
	closeTunnels context.CancelFunc
	// tunnelCtx is the parent of every tunnel stream; it is canceled
	// shortly after closeCtx, for tunnels that did not end on the close.
	tunnelCtx   context.Context
	stopTunnels context.CancelFunc

	mu       sync.Mutex
	material *identity.Material
	lastCSR  time.Time
	current  *session
}

// tunnelSet counts open tunnels and refuses new ones once closed.
type tunnelSet struct {
	mu      sync.Mutex
	closing bool
	n       int
	idle    chan struct{} // closed when closing and n == 0
}

func (t *tunnelSet) acquire() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	t.n++
	return true
}

func (t *tunnelSet) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.n--
	if t.n == 0 && t.idle != nil {
		close(t.idle)
		t.idle = nil
	}
}

// close refuses new tunnels and returns a channel that is closed once no
// tunnel is open any more, with the number of tunnels open now.
func (t *tunnelSet) close() (<-chan struct{}, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ch := make(chan struct{})
	if t.closing {
		// Only one drain: a second close just waits as well.
		if t.idle == nil {
			close(ch)
			return ch, 0
		}
		return t.idle, t.n
	}
	t.closing = true
	if t.n == 0 {
		close(ch)
	} else {
		t.idle = ch
	}
	return ch, t.n
}

func (t *tunnelSet) draining() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closing
}

// Open returns the number of open tunnels.
func (c *Client) Open() int {
	c.tunnels.mu.Lock()
	defer c.tunnels.mu.Unlock()
	return c.tunnels.n
}

// link is a gRPC connection shared by a control session and the tunnels
// opened on it. It is closed when the last user released it, so that a
// reconnect of the control stream does not cut open tunnels.
type link struct {
	cc   *grpc.ClientConn
	mu   sync.Mutex
	refs int
}

func (l *link) acquire() {
	l.mu.Lock()
	l.refs++
	l.mu.Unlock()
}

func (l *link) release() {
	l.mu.Lock()
	l.refs--
	last := l.refs == 0
	l.mu.Unlock()
	if last {
		_ = l.cc.Close()
	}
}

// New returns a Client.
func New(opts Options) (*Client, error) {
	if opts.Material == nil || opts.Store == nil || opts.Verifier == nil || opts.Authorizer == nil ||
		opts.Clock == nil || opts.Health == nil || opts.Deliver == nil {
		return nil, errors.New("conn: incomplete options")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	tctx, stop := context.WithCancel(context.Background())
	cctx, closeAll := context.WithCancel(context.Background())
	return &Client{
		opts: opts, log: opts.Logger, material: opts.Material,
		sem:       make(chan struct{}, opts.Config.Tunnel.MaxConcurrent),
		tunnelCtx: tctx, stopTunnels: stop,
		closeCtx: cctx, closeTunnels: closeAll,
	}, nil
}

func (c *Client) mat() *identity.Material {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.material
}

// Run connects and reconnects until ctx ends. Then it refuses new tunnels,
// waits up to tunnel.shutdown_grace_seconds for the open ones to end,
// cancels the rest and closes the control stream last: the panel ends all
// tunnels of an agent whose control stream is gone. Run returns ctx.Err()
// once every tunnel and session goroutine has stopped.
func (c *Client) Run(ctx context.Context) error {
	sctx, stopSessions := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSessions()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.loop(sctx)
	}()
	<-ctx.Done()
	c.drain(c.opts.Config.ShutdownGrace())
	stopSessions()
	<-done
	return ctx.Err()
}

// drain refuses new tunnels and waits up to grace for the open ones, then
// closes and cancels them and waits (bounded) until they released their
// resources.
func (c *Client) drain(grace time.Duration) {
	defer c.stopTunnels()
	defer c.closeTunnels()
	idle, n := c.tunnels.close()
	if n == 0 {
		return
	}
	c.log.Info("shutting down: waiting for open tunnels", "tunnels", n, "grace", grace)
	if s := c.currentSession(); s != nil {
		_ = s.send(event("shutdown", fmt.Sprintf("cluster agent shutting down, draining %d tunnel(s) for up to %s", n, grace)))
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-idle:
		c.log.Info("all tunnels ended")
		return
	case <-t.C:
	}
	c.log.Warn("shutdown grace period over: closing open tunnels", "tunnels", c.Open())
	c.closeTunnels()
	if waitFor(idle, shutdownCloseWait) {
		return
	}
	c.stopTunnels()
	if !waitFor(idle, shutdownCancelWait) {
		c.log.Warn("tunnels did not end after cancel", "tunnels", c.Open())
	}
}

// waitFor reports whether ch was closed within d.
func waitFor(ch <-chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-t.C:
		return false
	}
}

func (c *Client) currentSession() *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *Client) setCurrent(s *session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = s
}

// loop runs control sessions until ctx ends. While draining it does not
// reconnect: a new control stream cannot bring back tunnels the panel
// already dropped, and new tunnels are refused anyway.
func (c *Client) loop(ctx context.Context) {
	attempt := 0
	for {
		start := time.Now()
		err := c.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if c.tunnels.draining() {
			<-ctx.Done()
			return
		}
		if errors.Is(err, errCertRenewed) {
			c.log.Info("reconnecting with renewed certificate")
			attempt = 0
			continue
		}
		if time.Since(start) > stableSession {
			attempt = 0
		}
		d := backoff(attempt)
		attempt++
		c.log.Warn("control stream ended", "err", err, "retry_in", d.Round(time.Millisecond), "open_tunnels", c.Open())
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func backoff(attempt int) time.Duration {
	d := time.Second
	for i := 0; i < attempt && d < time.Minute; i++ {
		d *= 2
	}
	d = min(d, time.Minute)
	return d/2 + time.Duration(rand.Float64()*float64(d/2)) //nolint:gosec // jitter only
}

func (c *Client) endpoint() string {
	if c.opts.Config.AgentEndpoint != "" {
		return c.opts.Config.AgentEndpoint
	}
	return c.mat().Identity.GatewayEndpoint
}

func (c *Client) dial() (*grpc.ClientConn, error) {
	m := c.mat()
	cert, err := m.TLSCertificate()
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	if cert.Leaf != nil && c.opts.Clock.Now().After(cert.Leaf.NotAfter) {
		c.log.Error("client certificate expired; the cluster must be imported again", "not_after", cert.Leaf.NotAfter)
	}
	pool, err := m.PinnedPool(c.opts.Config.CAFingerprint)
	if err != nil {
		return nil, err
	}
	ep := c.endpoint()
	host, _, err := net.SplitHostPort(ep)
	if err != nil {
		return nil, fmt.Errorf("agent endpoint: %w", err)
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, RootCAs: pool, ServerName: host,
	}
	dialOpts := append([]grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: KeepaliveInterval, Timeout: KeepaliveTimeout, PermitWithoutStream: true}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(8 << 20)),
	}, c.opts.DialOptions...)
	return grpc.NewClient(ep, dialOpts...)
}

type session struct {
	c      *Client
	ctx    context.Context
	cancel context.CancelCauseFunc
	link   *link
	client clusteragentv1.ClusterAgentGatewayServiceClient
	stream grpc.BidiStreamingClient[clusteragentv1.ClusterAgentMessage, clusteragentv1.ClusterPanelMessage]
	sendMu sync.Mutex
	seq    uint64
}

func (s *session) send(m *clusteragentv1.ClusterAgentMessage) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.stream.Send(m)
}

func (c *Client) session(ctx context.Context) error {
	cc, err := c.dial()
	if err != nil {
		return err
	}
	// The connection stays open for tunnels opened on it after this
	// session ended.
	l := &link{cc: cc, refs: 1}
	defer l.release()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	client := clusteragentv1.NewClusterAgentGatewayServiceClient(cc)
	stream, err := client.Control(ctx)
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}
	s := &session{c: c, ctx: ctx, cancel: cancel, link: l, client: client, stream: stream}

	h := c.opts.Health.Last()
	if h == nil {
		h = c.opts.Health.Check(ctx)
	}
	mode := clusteragentv1.AgentMode_AGENT_MODE_FULL
	if c.opts.Config.ReadOnly() {
		mode = clusteragentv1.AgentMode_AGENT_MODE_READONLY
	}
	hello := &clusteragentv1.Hello{
		AgentVersion:              c.opts.Version,
		KubernetesVersion:         h.GetKubernetesVersion(),
		NodeCount:                 h.GetNodeCount(),
		Mode:                      mode,
		AgentTime:                 timestamppb.New(c.opts.Clock.Local()),
		ClusterId:                 c.opts.Config.ClusterID,
		ClockMaxCorrectionSeconds: uint32(c.opts.Config.Clock.MaxCorrectionSeconds), //nolint:gosec // validated 0..86400
		Health:                    h,
	}
	if err := s.send(&clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_Hello{Hello: hello}}); err != nil {
		return describe(c.log, fmt.Errorf("send hello: %w", err))
	}
	welcome, err := s.awaitWelcome()
	if err != nil {
		return describe(c.log, err)
	}
	interval, err := s.applyWelcome(welcome)
	if err != nil {
		return err
	}
	c.log.Info("connected to panel", "endpoint", c.endpoint(), "heartbeat_interval", interval, "open_tunnels", c.Open())
	c.setCurrent(s)
	defer c.setCurrent(nil)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); s.heartbeatLoop(interval) }()
	err = s.readLoop()
	cancel(err)
	wg.Wait()
	if cause := context.Cause(ctx); errors.Is(cause, errCertRenewed) {
		return errCertRenewed
	}
	return describe(c.log, err)
}

func describe(log *slog.Logger, err error) error {
	if status.Code(err) == codes.PermissionDenied {
		log.Error("panel rejected the cluster agent certificate; the cluster was probably removed - import it again", "err", err)
	}
	return err
}

func (s *session) awaitWelcome() (*clusteragentv1.Welcome, error) {
	timer := time.AfterFunc(WelcomeTimeout, func() { s.cancel(errors.New("timeout waiting for welcome")) })
	defer timer.Stop()
	msg, err := s.stream.Recv()
	if err != nil {
		if cause := context.Cause(s.ctx); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("receive welcome: %w", err)
	}
	w := msg.GetWelcome()
	if w == nil {
		return nil, errors.New("first panel message is not welcome")
	}
	return w, nil
}

func (s *session) applyWelcome(w *clusteragentv1.Welcome) (time.Duration, error) {
	c := s.c
	id := c.mat().Identity
	if w.GetAgentId() != id.AgentID {
		return 0, fmt.Errorf("welcome for agent %q, expected %q", w.GetAgentId(), id.AgentID)
	}
	if pt := w.GetPanelTime(); pt != nil {
		local := c.opts.Clock.Local()
		if !c.opts.Clock.Observe(pt.AsTime(), local) {
			c.log.Warn("clock offset to panel exceeds clock.max_correction_seconds; using local clock",
				"offset", c.opts.Clock.Measured())
		}
		if off := c.opts.Clock.Measured(); off > ClockSkewWarning || off < -ClockSkewWarning {
			_ = s.send(event("clock_skew", fmt.Sprintf("clock offset to panel: %s", off.Round(time.Second))))
		}
	}
	if sk := w.GetSignedSigningKeys(); sk != nil {
		if err := c.acceptKeySet(s.ctx, sk); err != nil {
			c.log.Warn("signing keys in welcome rejected", "err", err)
		}
	}
	interval := time.Duration(c.opts.Config.HeartbeatIntervalSeconds) * time.Second
	if v := w.GetHeartbeatIntervalSeconds(); v >= 1 && v <= 3600 {
		interval = time.Duration(v) * time.Second
	}
	return interval, nil
}

// acceptKeySet verifies a signed key set with the currently trusted keys and
// takes it over if it is newer than the last accepted set.
func (c *Client) acceptKeySet(ctx context.Context, sk *agentv1.SignedKeySet) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.material.Identity
	set, err := c.opts.Verifier.VerifyKeySet(sk, id.AgentID)
	if err != nil {
		return err
	}
	issued := set.GetIssuedAt().AsTime()
	if issued.Before(id.SigningKeysIssuedAt) {
		return fmt.Errorf("key set issued at %s is older than the accepted set (%s)", issued, id.SigningKeysIssuedAt)
	}
	if issued.Equal(id.SigningKeysIssuedAt) {
		return nil
	}
	if err := c.opts.Verifier.SetKeys(set.GetKeys()); err != nil {
		return err
	}
	id.SigningKeys = identity.SigningKeysFromProto(set.GetKeys())
	id.SigningKeysIssuedAt = issued
	m := *c.material
	m.Identity = id
	c.material = &m
	if err := c.opts.Store.SaveIdentity(ctx, id); err != nil {
		c.log.Error("persist signing keys", "err", err)
	}
	c.log.Info("signing keys updated", "issued_at", issued, "keys", len(id.SigningKeys))
	return nil
}

func (s *session) heartbeatLoop(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.seq++
		hb := &clusteragentv1.Heartbeat{Seq: s.seq, AgentTime: timestamppb.New(s.c.opts.Clock.Local()), Health: s.c.opts.Health.Last()}
		if err := s.send(&clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_Heartbeat{Heartbeat: hb}}); err != nil {
			s.cancel(fmt.Errorf("send heartbeat: %w", err))
			return
		}
		s.c.authorizerPrune()
		if s.c.tunnels.draining() {
			// A renewal would reconnect the control stream, and the panel
			// drops the tunnels of a disconnected agent.
			continue
		}
		if csr := s.c.renewalCSR(); csr != nil {
			if err := s.send(&clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_CertificateRequest{
				CertificateRequest: &agentv1.CertificateRequest{CsrPem: csr},
			}}); err != nil {
				s.cancel(err)
				return
			}
		}
	}
}

func (c *Client) authorizerPrune() { c.opts.Authorizer.Prune() }

// renewalCSR returns a CSR when the certificate is due for renewal and no
// request was sent within RenewalRetry.
func (c *Client) renewalCSR() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	cert, err := identity.ParseClientCertificate(c.material.CertPEM, c.material.Key)
	if err != nil {
		return nil
	}
	now := c.opts.Clock.Now()
	mono := c.opts.Clock.Local()
	if !identity.RenewalDue(cert.NotBefore, cert.NotAfter, now) || (!c.lastCSR.IsZero() && mono.Sub(c.lastCSR) < RenewalRetry) {
		return nil
	}
	csr, err := identity.CreateCSR(c.material.Key, c.material.Identity.AgentID)
	if err != nil {
		c.log.Error("create renewal CSR", "err", err)
		return nil
	}
	c.lastCSR = mono
	c.log.Info("requesting certificate renewal", "not_after", cert.NotAfter)
	return csr
}

func (s *session) readLoop() error {
	for {
		msg, err := s.stream.Recv()
		if err != nil {
			if cause := context.Cause(s.ctx); cause != nil {
				return cause
			}
			return err
		}
		switch m := msg.GetMsg().(type) {
		case *clusteragentv1.ClusterPanelMessage_TunnelOpen:
			// The tunnel owns a reference to the connection from here on.
			s.link.acquire()
			go s.handleTunnel(m.TunnelOpen)
		case *clusteragentv1.ClusterPanelMessage_SigningKeysUpdate:
			if err := s.c.acceptKeySet(s.ctx, m.SigningKeysUpdate.GetSignedSigningKeys()); err != nil {
				s.c.log.Warn("signing keys update rejected", "err", err)
			}
		case *clusteragentv1.ClusterPanelMessage_CertificateRenewal:
			if err := s.c.applyRenewal(s.ctx, m.CertificateRenewal); err != nil {
				s.c.log.Error("certificate renewal rejected", "err", err)
				continue
			}
			if s.c.tunnels.draining() {
				// Stored; used from the next start. Reconnecting now would
				// cut the draining tunnels on the panel side.
				continue
			}
			return errCertRenewed
		case *clusteragentv1.ClusterPanelMessage_Welcome:
			s.c.log.Warn("unexpected second welcome ignored")
		default:
			s.c.log.Warn("unknown panel message ignored")
		}
	}
}

// applyRenewal checks and stores a renewed certificate.
func (c *Client) applyRenewal(ctx context.Context, r *agentv1.CertificateRenewal) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.material
	cert, err := identity.ParseClientCertificate(r.GetCertificatePem(), m.Key)
	if err != nil {
		return err
	}
	caPEM := m.CAPEM
	if len(r.GetCaBundlePem()) > 0 {
		caPEM = r.GetCaBundlePem()
	}
	probe := identity.Material{CAPEM: caPEM}
	pool, err := probe.PinnedPool(c.opts.Config.CAFingerprint)
	if err != nil {
		return err
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("renewed certificate not issued by the pinned CA: %w", err)
	}
	if cert.Subject.CommonName != m.Identity.AgentID {
		return fmt.Errorf("renewed certificate for %q", cert.Subject.CommonName)
	}
	if err := c.opts.Store.SaveCertificate(ctx, r.GetCertificatePem(), r.GetCaBundlePem()); err != nil {
		return fmt.Errorf("persist renewed certificate: %w", err)
	}
	nm := *m
	nm.CertPEM = r.GetCertificatePem()
	nm.CAPEM = caPEM
	c.material = &nm
	c.log.Info("certificate renewed", "not_after", cert.NotAfter)
	return nil
}

func (s *session) reject(streamID, reason string) {
	_ = s.send(&clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_TunnelAck{
		TunnelAck: &clusteragentv1.TunnelAck{StreamId: streamID, Accepted: false, Reason: reason},
	}})
}

// handleTunnel opens the Tunnel stream for open. It is called with a
// reference to s.link that it releases when the tunnel ends. The tunnel's
// lifetime is bound to c.tunnelCtx, not to the control session.
func (s *session) handleTunnel(open *clusteragentv1.TunnelOpen) {
	c := s.c
	id := open.GetStreamId()
	if !streamIDRe.MatchString(id) {
		s.link.release()
		c.log.Warn("tunnel open with invalid stream id rejected")
		s.reject(truncateID(id), "invalid stream id")
		return
	}
	if !c.tunnels.acquire() {
		s.link.release()
		s.reject(id, reasonShuttingDown)
		return
	}
	select {
	case c.sem <- struct{}{}:
	default:
		c.tunnels.release()
		s.link.release()
		s.reject(id, "too many open tunnels")
		return
	}
	release := func() {
		<-c.sem
		s.link.release()
		c.tunnels.release()
	}
	grant, err := c.opts.Authorizer.Authorize(open.GetHeader(), id)
	if err != nil {
		release()
		c.log.Warn("tunnel rejected", "stream_id", id, "err", err)
		s.reject(id, err.Error())
		return
	}
	tctx, tcancel := context.WithCancel(c.tunnelCtx)
	ts, err := s.client.Tunnel(tctx)
	if err != nil {
		tcancel()
		release()
		c.log.Warn("open tunnel stream", "stream_id", id, "err", err)
		// Tell the panel right away instead of letting it wait for a
		// stream that never arrives.
		s.reject(id, "cluster agent could not open the tunnel stream")
		return
	}
	if err := ts.Send(&clusteragentv1.TunnelFrame{StreamId: id, Frame: &clusteragentv1.TunnelFrame_Hello{Hello: &clusteragentv1.TunnelHello{StreamId: id}}}); err != nil {
		tcancel()
		release()
		c.log.Warn("send tunnel hello", "stream_id", id, "err", err)
		s.reject(id, "cluster agent could not open the tunnel stream")
		return
	}
	// cctx ends when the shutdown grace period is over or the tunnel ended;
	// canceling it also drops its registration on c.closeCtx.
	cctx, ccancel := context.WithCancel(c.closeCtx)
	var tc *tunnel.Conn
	tc = tunnel.NewConn(ts, id, tunnel.Options{
		FrameBytes: c.opts.Config.Tunnel.FrameBytes,
		OnClose: func() {
			// Do not call ts.CloseSend() concurrently with an in-flight SendMsg
			// (gRPC-Go ClientStream forbids it); canceling tctx closes the stream
			// safely after waiting briefly for RecvDone.
			go func() {
				select {
				case <-tc.RecvDone():
				case <-time.After(tunnelDrain):
				}
				ccancel()
				tcancel()
				release()
			}()
		},
	})
	// After the shutdown grace period the Conn is closed: the panel gets a
	// TunnelClose with the reason and the HTTP request served on it ends.
	// If the stream is canceled first, the close still ends the request.
	// Both are no-ops once the Conn is closed.
	context.AfterFunc(cctx, func() { _ = tc.CloseWithError(reasonShuttingDown) })
	context.AfterFunc(tctx, func() { _ = tc.CloseWithError(reasonShuttingDown) })
	c.log.Debug("tunnel opened", "stream_id", id, "user", grant.User, "background", grant.Background, "requested_by", grant.RequestedBy, "audit_id", grant.AuditID)
	if err := c.opts.Deliver(tctx, &TunnelConn{Conn: tc, Grant: grant}); err != nil {
		_ = tc.CloseWithError(reasonShuttingDown)
	}
}

func truncateID(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

func event(kind, msg string) *clusteragentv1.ClusterAgentMessage {
	return &clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_Event{Event: &agentv1.Event{
		Kind: kind, Message: msg, Time: timestamppb.Now(),
	}}}
}
