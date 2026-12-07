// Package tunneltest runs a tunnel.Gateway on an in-process mTLS gRPC server
// together with a fake cluster agent that verifies the signed tunnel headers
// like the real one and forwards each tunnel to an upstream API server
// (an httptest server or a real cluster), applying the impersonation of the
// header. It is used by the tests of the Kubernetes packages.
package tunneltest

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// HeaderBackground is set by the fake agent on background requests (a real
// agent uses its ServiceAccount token instead).
const HeaderBackground = "X-Zenitdeck-Test-Background"

// Options configures the environment.
type Options struct {
	// Upstream dials the API server for one tunnel (required).
	Upstream func(ctx context.Context) (net.Conn, error)
	// UpstreamHost is the Host header sent upstream.
	UpstreamHost string
	// UpstreamHeader is added to every upstream request (e.g. a bearer token).
	UpstreamHeader http.Header
	// Reject, if set, makes the agent refuse a tunnel (TunnelAck) when it
	// returns a non-empty reason.
	Reject func(h *clusteragentv1.TunnelHeader) string
	// Mode of the cluster (default full).
	Mode string
	// Gateway options.
	Gateway tunnel.Options
	// Sink receives status changes (optional).
	Sink tunnel.StatusSink
}

// Env is a running gateway with a connected fake cluster agent.
type Env struct {
	Gateway   *tunnel.Gateway
	Factory   *tunnel.Factory
	ClusterID uuid.UUID
	AgentID   uuid.UUID
	Signer    *keystore.Signer
	CA        *pki.CA

	mu      sync.Mutex
	headers []*clusteragentv1.TunnelHeader
	agent   *fakeAgent
	addr    string
	opts    Options
	tlsCli  *tls.Config
}

// Headers returns the verified tunnel headers the agent received.
func (e *Env) Headers() []*clusteragentv1.TunnelHeader {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*clusteragentv1.TunnelHeader(nil), e.headers...)
}

// Disconnect stops the fake agent (its control stream ends).
func (e *Env) Disconnect() { e.agent.stop() }

// HTTPUpstream returns Options.Upstream for an http:// test server URL.
func HTTPUpstream(serverURL string) (func(ctx context.Context) (net.Conn, error), string) {
	host := strings.TrimPrefix(strings.TrimPrefix(serverURL, "http://"), "https://")
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", host)
	}, host
}

type store struct {
	cert    sqlc.AgentCert
	agent   sqlc.ClusterAgent
	cluster sqlc.K8sCluster
}

func (s *store) GetAgentCert(_ context.Context, serial string) (sqlc.AgentCert, error) {
	if serial != s.cert.Serial {
		return sqlc.AgentCert{}, pgx.ErrNoRows
	}
	return s.cert, nil
}

func (s *store) GetClusterAgent(_ context.Context, id uuid.UUID) (sqlc.ClusterAgent, error) {
	if id != s.agent.ID {
		return sqlc.ClusterAgent{}, pgx.ErrNoRows
	}
	return s.agent, nil
}

func (s *store) GetK8sCluster(_ context.Context, id uuid.UUID) (sqlc.K8sCluster, error) {
	if id != s.cluster.ID {
		return sqlc.K8sCluster{}, pgx.ErrNoRows
	}
	return s.cluster, nil
}

// Start starts the gateway and connects the fake agent. Everything stops
// with the test.
func Start(t testing.TB, opts Options) *Env {
	t.Helper()
	if opts.Mode == "" {
		opts.Mode = "full"
	}
	caData, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(caData)
	if err != nil {
		t.Fatal(err)
	}
	_, signKey, _ := ed25519.GenerateKey(rand.Reader)
	signer := keystore.NewSigner(signKey)

	clusterID, agentID := uuid.New(), uuid.New()
	clientCert, serial := issueClientCert(t, ca, agentID)
	st := &store{
		cert:    sqlc.AgentCert{Serial: serial, AgentID: agentID, AgentKind: pki.KindCluster, NotAfter: time.Now().Add(time.Hour)},
		agent:   sqlc.ClusterAgent{ID: agentID, K8sClusterID: clusterID},
		cluster: sqlc.K8sCluster{ID: clusterID, Name: "test", AgentMode: opts.Mode, Status: "offline"},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw := tunnel.New(st, signer, opts.Sink, nil, log, opts.Gateway)

	serverCert, err := ca.IssueServerCert([]string{"localhost", "127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool(),
		Certificates: []tls.Certificate{serverCert}, NextProtos: []string{"h2"},
	})))
	clusteragentv1.RegisterClusterAgentGatewayServiceServer(srv, gw)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	ctx, cancel := context.WithCancel(context.Background())
	go gw.Run(ctx)
	t.Cleanup(func() {
		cancel()
		gw.Shutdown()
		srv.Stop()
	})

	env := &Env{Gateway: gw, Factory: &tunnel.Factory{Dialer: gw}, ClusterID: clusterID, AgentID: agentID,
		Signer: signer, CA: ca, addr: ln.Addr().String(), opts: opts,
		tlsCli: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: ca.Pool(), Certificates: []tls.Certificate{clientCert}, ServerName: "localhost"}}
	env.connect(t)
	return env
}

// Reconnect starts a new fake agent connection (after Disconnect).
func (e *Env) Reconnect(t testing.TB) { e.connect(t) }

func (e *Env) connect(t testing.TB) {
	t.Helper()
	verifier, err := security.NewVerifier(e.Signer.PublicKeys())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(e.addr, grpc.WithTransportCredentials(credentials.NewTLS(e.tlsCli)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &fakeAgent{env: e, client: clusteragentv1.NewClusterAgentGatewayServiceClient(conn), verifier: verifier,
		cancel: cancel, conn: conn, nonces: map[string]bool{}}
	e.mu.Lock()
	e.agent = a
	e.mu.Unlock()
	t.Cleanup(a.stop)
	ctrl, err := a.client.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mode := clusteragentv1.AgentMode_AGENT_MODE_FULL
	if e.opts.Mode == "readonly" {
		mode = clusteragentv1.AgentMode_AGENT_MODE_READONLY
	}
	if err := ctrl.Send(&clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_Hello{Hello: &clusteragentv1.Hello{
		AgentVersion: "test", ClusterId: e.ClusterID.String(), Mode: mode,
		Health: &clusteragentv1.Health{ApiServerReachable: true, KubernetesVersion: "v1.33.0", NodeCount: 1, ReadyNodeCount: 1},
	}}}); err != nil {
		t.Fatal(err)
	}
	m, err := ctrl.Recv()
	if err != nil || m.GetWelcome() == nil {
		t.Fatalf("no welcome: %v", err)
	}
	if _, err := verifier.VerifyKeySet(m.GetWelcome().GetSignedSigningKeys(), e.AgentID.String()); err != nil {
		t.Fatalf("welcome key set: %v", err)
	}
	go a.run(ctx, ctrl)
	deadline := time.Now().Add(5 * time.Second)
	for !e.Gateway.IsConnected(e.ClusterID) {
		if time.Now().After(deadline) {
			t.Fatal("fake agent did not connect")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type fakeAgent struct {
	env      *Env
	client   clusteragentv1.ClusterAgentGatewayServiceClient
	verifier *security.Verifier
	cancel   context.CancelFunc
	conn     *grpc.ClientConn
	once     sync.Once
	mu       sync.Mutex
	nonces   map[string]bool
}

func (a *fakeAgent) stop() {
	a.once.Do(func() {
		a.cancel()
		_ = a.conn.Close()
	})
}

func (a *fakeAgent) run(ctx context.Context, ctrl clusteragentv1.ClusterAgentGatewayService_ControlClient) {
	var smu sync.Mutex
	send := func(m *clusteragentv1.ClusterAgentMessage) {
		smu.Lock()
		defer smu.Unlock()
		_ = ctrl.Send(m)
	}
	go func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		var seq uint64
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				seq++
				send(&clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_Heartbeat{Heartbeat: &clusteragentv1.Heartbeat{Seq: seq,
					Health: &clusteragentv1.Health{ApiServerReachable: true, KubernetesVersion: "v1.33.0", NodeCount: 1, ReadyNodeCount: 1}}}})
			}
		}
	}()
	for {
		m, err := ctrl.Recv()
		if err != nil {
			return
		}
		open := m.GetTunnelOpen()
		if open == nil {
			continue
		}
		h, reason := a.check(open)
		if reason == "" && a.env.opts.Reject != nil {
			reason = a.env.opts.Reject(h)
		}
		if reason != "" {
			send(&clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_TunnelAck{TunnelAck: &clusteragentv1.TunnelAck{
				StreamId: open.GetStreamId(), Reason: reason}}})
			continue
		}
		a.env.mu.Lock()
		a.env.headers = append(a.env.headers, h)
		a.env.mu.Unlock()
		go a.serveTunnel(ctx, h)
	}
}

// check performs the checks of the real agent (signature, binding, window, nonce).
func (a *fakeAgent) check(open *clusteragentv1.TunnelOpen) (*clusteragentv1.TunnelHeader, string) {
	h, err := a.verifier.VerifyTunnelHeader(open.GetHeader())
	if err != nil {
		return nil, "signature: " + err.Error()
	}
	now := time.Now()
	switch {
	case h.GetClusterId() != a.env.ClusterID.String():
		return h, "cluster id"
	case h.GetAgentId() != a.env.AgentID.String():
		return h, "agent id"
	case h.GetStreamId() != open.GetStreamId():
		return h, "stream id"
	case now.Before(h.GetIssuedAt().AsTime().Add(-30*time.Second)) || now.After(h.GetExpiresAt().AsTime().Add(30*time.Second)):
		return h, "time window"
	case h.GetExpiresAt().AsTime().Sub(h.GetIssuedAt().AsTime()) > 60*time.Second:
		return h, "ttl"
	case len(h.GetNonce()) != 16:
		return h, "nonce"
	case h.GetReadOnlyBackground() == (h.GetImpersonateUser() != ""):
		return h, "identity"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nonces[string(h.GetNonce())] {
		return h, "replay"
	}
	a.nonces[string(h.GetNonce())] = true
	return h, ""
}

// frameReader turns received TunnelData frames into a byte stream.
type frameReader struct {
	stream clusteragentv1.ClusterAgentGatewayService_TunnelClient
	buf    []byte
}

func (r *frameReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		f, err := r.stream.Recv()
		if err != nil {
			return 0, io.EOF
		}
		switch {
		case f.GetData() != nil:
			r.buf = f.GetData().GetData()
		case f.GetHalfClose() != nil, f.GetClose() != nil:
			return 0, io.EOF
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (a *fakeAgent) serveTunnel(ctx context.Context, h *clusteragentv1.TunnelHeader) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := a.client.Tunnel(ctx)
	if err != nil {
		return
	}
	var smu sync.Mutex
	send := func(f *clusteragentv1.TunnelFrame) error {
		smu.Lock()
		defer smu.Unlock()
		f.StreamId = h.GetStreamId()
		return st.Send(f)
	}
	if err := send(&clusteragentv1.TunnelFrame{Frame: &clusteragentv1.TunnelFrame_Hello{Hello: &clusteragentv1.TunnelHello{StreamId: h.GetStreamId()}}}); err != nil {
		return
	}
	closeWith := func(msg string) {
		_ = send(&clusteragentv1.TunnelFrame{Frame: &clusteragentv1.TunnelFrame_Close{Close: &clusteragentv1.TunnelClose{Error: msg}}})
		_ = st.CloseSend()
	}
	in := bufio.NewReader(&frameReader{stream: st})
	req, err := http.ReadRequest(in)
	if err != nil {
		closeWith("read request: " + err.Error())
		return
	}
	for k := range req.Header {
		if strings.HasPrefix(strings.ToLower(k), "impersonate-") || strings.EqualFold(k, "Authorization") {
			req.Header.Del(k)
		}
	}
	if h.GetReadOnlyBackground() {
		if !tunnel.IsReadRequest(req) {
			closeWith("background identity is read-only")
			return
		}
		req.Header.Set(HeaderBackground, "true")
	} else {
		req.Header.Set("Impersonate-User", h.GetImpersonateUser())
		for _, g := range h.GetImpersonateGroups() {
			req.Header.Add("Impersonate-Group", g)
		}
	}
	for k, vs := range a.env.opts.UpstreamHeader {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Host = a.env.opts.UpstreamHost
	up, err := a.env.opts.Upstream(ctx)
	if err != nil {
		closeWith("dial upstream: " + err.Error())
		return
	}
	defer up.Close()
	if err := req.Write(up); err != nil {
		closeWith("write upstream: " + err.Error())
		return
	}
	// After the request, copy raw bytes in both directions (covers the
	// response and an upgraded stream).
	go func() {
		_, _ = io.Copy(up, in)
		if cw, ok := up.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	buf := make([]byte, 16<<10)
	for {
		n, err := up.Read(buf)
		if n > 0 {
			if serr := send(&clusteragentv1.TunnelFrame{Frame: &clusteragentv1.TunnelFrame_Data{Data: &clusteragentv1.TunnelData{Data: append([]byte(nil), buf[:n]...)}}}); serr != nil {
				return
			}
		}
		if err != nil {
			closeWith("")
			return
		}
	}
}

func issueClientCert(t testing.TB, ca *pki.CA, agentID uuid.UUID) (tls.Certificate, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_ = pub
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "zenitdeck-cluster-agent"}}, priv)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := ca.SignAgentCSR(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), agentID, pki.KindCluster, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(issued.PEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	return cert, issued.Serial
}

// ErrNoUpstream is returned by an Upstream that is not configured.
var ErrNoUpstream = errors.New("no upstream")
