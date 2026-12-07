package conn

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/clock"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/health"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/testpki"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/tunnelauth"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
	"github.com/zenit-hosting-de/zenitdeck/proto/tunnel"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

const (
	testAgentID   = "0190a1b2-0000-7000-8000-000000000001"
	testClusterID = "0190a1b2-0000-7000-8000-0000000000c1"
)

// fakePanel implements the panel side of ClusterAgentGatewayService.
type fakePanel struct {
	clusteragentv1.UnimplementedClusterAgentGatewayServiceServer
	t       *testing.T
	welcome *clusteragentv1.Welcome

	hello   chan *clusteragentv1.Hello
	acks    chan *clusteragentv1.TunnelAck
	hbs     chan *clusteragentv1.Heartbeat
	opens   chan *clusteragentv1.TunnelOpen
	tunnels chan *tunnel.Conn
}

func (p *fakePanel) Control(s grpc.BidiStreamingServer[clusteragentv1.ClusterAgentMessage, clusteragentv1.ClusterPanelMessage]) error {
	m, err := s.Recv()
	if err != nil {
		return err
	}
	p.hello <- m.GetHello()
	if err := s.Send(&clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_Welcome{Welcome: p.welcome}}); err != nil {
		return err
	}
	go func() {
		for o := range p.opens {
			_ = s.Send(&clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_TunnelOpen{TunnelOpen: o}})
		}
	}()
	for {
		m, err := s.Recv()
		if err != nil {
			return nil
		}
		switch {
		case m.GetTunnelAck() != nil:
			p.acks <- m.GetTunnelAck()
		case m.GetHeartbeat() != nil:
			select {
			case p.hbs <- m.GetHeartbeat():
			default:
			}
		}
	}
}

func (p *fakePanel) Tunnel(s grpc.BidiStreamingServer[clusteragentv1.TunnelFrame, clusteragentv1.TunnelFrame]) error {
	f, err := s.Recv()
	if err != nil || f.GetHello() == nil {
		p.t.Errorf("first tunnel frame %v, %v", f, err)
		return nil
	}
	done := make(chan struct{})
	c := tunnel.NewConn(s, f.GetHello().GetStreamId(), tunnel.Options{OnClose: func() { close(done) }})
	p.tunnels <- c
	select {
	case <-done:
	case <-c.RecvDone():
		<-done
	}
	return nil
}

type memStore struct {
	mu  sync.Mutex
	ids []identity.Identity
}

func (m *memStore) SaveCertificate(context.Context, []byte, []byte) error { return nil }
func (m *memStore) SaveIdentity(_ context.Context, id identity.Identity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ids = append(m.ids, id)
	return nil
}

type staticToken string

func (s staticToken) Token() (string, error) { return string(s), nil }

func TestControlAndTunnelEndToEnd(t *testing.T) {
	ca := testpki.NewCA(t)
	now := time.Now()

	// Panel gateway with mTLS.
	srvKey, _ := identity.NewKey()
	srvKeyPEM, _ := identity.EncodeKey(srvKey)
	srvCert, err := tls.X509KeyPair(ca.Issue(t, srvKey.Public(), "gateway", []string{"127.0.0.1"}, now.Add(-time.Minute), now.Add(time.Hour)), srvKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(ca.Cert)

	// Panel signing keys: k1 is known from registration, k2 arrives in Welcome.
	pub1, priv1, _ := ed25519.GenerateKey(rand.Reader)
	pub2, priv2, _ := ed25519.GenerateKey(rand.Reader)
	keySet, err := security.SignKeySet(priv1, "k1", &agentv1.SigningKeySet{
		AgentId: testAgentID, IssuedAt: timestamppb.New(now),
		Keys: []*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub1}, {KeyId: "k2", PublicKey: pub2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	panel := &fakePanel{
		t:       t,
		welcome: &clusteragentv1.Welcome{AgentId: testAgentID, PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 1, SignedSigningKeys: keySet},
		hello:   make(chan *clusteragentv1.Hello, 1), acks: make(chan *clusteragentv1.TunnelAck, 4),
		hbs: make(chan *clusteragentv1.Heartbeat, 1), opens: make(chan *clusteragentv1.TunnelOpen, 4), tunnels: make(chan *tunnel.Conn, 4),
	}
	gs := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{srvCert}, ClientCAs: clientCAs, ClientAuth: tls.RequireAndVerifyClientCert,
	})))
	clusteragentv1.RegisterClusterAgentGatewayServiceServer(gs, panel)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()
	defer close(panel.opens)

	// Fake API server.
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/default/pods/p/exec" {
			websocket.Handler(func(ws *websocket.Conn) { _, _ = io.Copy(ws, ws) }).ServeHTTP(w, r)
			return
		}
		_, _ = io.WriteString(w, r.Method+" "+r.URL.Path+" as "+r.Header.Get("Impersonate-User")+" "+strings.Join(r.Header.Values("Impersonate-Group"), ",")+" auth="+r.Header.Get("Authorization"))
	}))
	defer backend.Close()

	// Agent.
	agentKey, _ := identity.NewKey()
	material := &identity.Material{
		Key: agentKey, CAPEM: ca.PEM,
		CertPEM: ca.Issue(t, agentKey.Public(), testAgentID, nil, now.Add(-time.Minute), now.Add(time.Hour)),
		Identity: identity.Identity{
			AgentID: testAgentID, ClusterID: testClusterID, GatewayEndpoint: lis.Addr().String(),
			SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: pub1}}, SigningKeysIssuedAt: now.Add(-time.Hour),
		},
	}
	cfg := config.Default()
	cfg.CAFingerprint, cfg.ClusterID, cfg.Mode = ca.Fingerprint(), testClusterID, config.ModeFull
	verifier, _ := security.NewVerifier(material.Identity.Proto())
	clk := clock.New(10*time.Minute, nil)
	auth, err := tunnelauth.New(tunnelauth.Options{AgentID: testAgentID, ClusterID: testClusterID, Verifier: verifier, Clock: clk,
		Start: now.Add(-time.Minute), Skew: 30 * time.Second, MaxTTL: time.Minute, NonceMax: 100})
	if err != nil {
		t.Fatal(err)
	}
	target, _ := url.Parse(backend.URL)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy, err := kubeproxy.New(kubeproxy.Options{Target: target, Token: staticToken("sa"), Logger: log,
		Transport: kubeproxy.NewTransport(backend.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs)})
	if err != nil {
		t.Fatal(err)
	}
	tl := tunnel.NewListener()
	hs := &http.Server{Handler: proxy, ConnContext: ConnContext, ReadHeaderTimeout: 5 * time.Second}
	hs.SetKeepAlivesEnabled(false)
	go func() { _ = hs.Serve(tl) }()
	defer hs.Close()

	store := &memStore{}
	client, err := New(Options{Config: cfg, Material: material, Store: store, Verifier: verifier, Authorizer: auth, Clock: clk,
		Health: health.New(fake.NewClientset(), time.Second, nil), Deliver: tl.Deliver, Version: "test", Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	select {
	case h := <-panel.hello:
		if h.GetClusterId() != testClusterID || h.GetMode() != clusteragentv1.AgentMode_AGENT_MODE_FULL || h.GetAgentVersion() != "test" {
			t.Fatalf("hello %v", h)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no hello")
	}
	select {
	case <-panel.hbs:
	case <-time.After(10 * time.Second):
		t.Fatal("no heartbeat")
	}
	store.mu.Lock()
	if len(store.ids) != 1 || len(store.ids[0].SigningKeys) != 2 {
		t.Fatalf("signing keys from welcome not persisted: %+v", store.ids)
	}
	store.mu.Unlock()

	header := func(stream string, key ed25519.PrivateKey, keyID string) *clusteragentv1.SignedTunnelHeader {
		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce)
		sh, err := security.SignTunnelHeader(key, keyID, &clusteragentv1.TunnelHeader{
			ClusterId: testClusterID, AgentId: testAgentID, StreamId: stream,
			ImpersonateUser: "zenitdeck:user:alice", ImpersonateGroups: []string{"zenitdeck:role:admin"},
			IssuedAt: timestamppb.New(time.Now()), ExpiresAt: timestamppb.New(time.Now().Add(50 * time.Second)), Nonce: nonce,
		})
		if err != nil {
			t.Fatal(err)
		}
		return sh
	}
	awaitTunnel := func(t *testing.T) *tunnel.Conn {
		select {
		case c := <-panel.tunnels:
			return c
		case a := <-panel.acks:
			t.Fatalf("tunnel rejected: %v", a)
		case <-time.After(10 * time.Second):
			t.Fatal("no tunnel")
		}
		return nil
	}

	t.Run("forged header is rejected", func(t *testing.T) {
		_, evil, _ := ed25519.GenerateKey(rand.Reader)
		panel.opens <- &clusteragentv1.TunnelOpen{StreamId: "t-forged", Header: header("t-forged", evil, "k2")}
		select {
		case a := <-panel.acks:
			if a.GetAccepted() || a.GetStreamId() != "t-forged" || !strings.Contains(a.GetReason(), "signature") {
				t.Fatalf("ack %v", a)
			}
		case <-panel.tunnels:
			t.Fatal("forged tunnel opened")
		case <-time.After(10 * time.Second):
			t.Fatal("no ack")
		}
	})

	t.Run("http request with key from welcome", func(t *testing.T) {
		panel.opens <- &clusteragentv1.TunnelOpen{StreamId: "t-1", Header: header("t-1", priv2, "k2")}
		c := awaitTunnel(t)
		defer c.Close()
		req, _ := http.NewRequest(http.MethodGet, "http://cluster/api/v1/namespaces/default/pods", nil)
		req.Header.Set("Impersonate-User", "system:admin")
		req.Header.Set("Authorization", "Bearer user-token")
		if err := req.Write(c); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "GET /api/v1/namespaces/default/pods as zenitdeck:user:alice zenitdeck:role:admin auth=Bearer sa" {
			t.Fatalf("body %q", body)
		}
	})

	t.Run("websocket upgrade over tunnel", func(t *testing.T) {
		panel.opens <- &clusteragentv1.TunnelOpen{StreamId: "t-2", Header: header("t-2", priv1, "k1")}
		c := awaitTunnel(t)
		defer c.Close()
		wsCfg, _ := websocket.NewConfig("ws://cluster/api/v1/namespaces/default/pods/p/exec?command=sh", "http://cluster")
		ws, err := websocket.NewClient(wsCfg, c)
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range []string{"ls", "exit"} {
			if _, err := ws.Write([]byte(msg)); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 16)
			n, err := ws.Read(buf)
			if err != nil || string(buf[:n]) != msg {
				t.Fatalf("echo %q %v", buf[:n], err)
			}
		}
	})

	t.Run("replayed header is rejected", func(t *testing.T) {
		sh := header("t-3", priv1, "k1")
		panel.opens <- &clusteragentv1.TunnelOpen{StreamId: "t-3", Header: sh}
		c := awaitTunnel(t)
		_ = c.Close()
		panel.opens <- &clusteragentv1.TunnelOpen{StreamId: "t-3", Header: sh}
		select {
		case a := <-panel.acks:
			if a.GetAccepted() || !strings.Contains(a.GetReason(), "replay") {
				t.Fatalf("ack %v", a)
			}
		case <-panel.tunnels:
			t.Fatal("replayed tunnel opened")
		case <-time.After(10 * time.Second):
			t.Fatal("no ack")
		}
	})
}
