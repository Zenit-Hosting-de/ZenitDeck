package conn

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/clock"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/health"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/testpki"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/tunnelauth"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
	"github.com/zenit-hosting-de/zenitdeck/proto/tunnel"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

func TestBackoffBounds(t *testing.T) {
	for attempt := range 40 {
		want := time.Second
		for i := 0; i < attempt && want < time.Minute; i++ {
			want *= 2
		}
		want = min(want, time.Minute)
		for range 50 {
			d := backoff(attempt)
			if d < want/2 || d > want {
				t.Fatalf("backoff(%d) = %s, want in [%s, %s]", attempt, d, want/2, want)
			}
		}
	}
}

// testClient builds a Client for a plaintext test gateway at endpoint; the
// mTLS material is valid but replaced by insecure transport credentials.
func testClient(t *testing.T, endpoint string, signer ed25519.PublicKey, dialOpts ...grpc.DialOption) (*Client, *tunnel.Listener) {
	t.Helper()
	ca := testpki.NewCA(t)
	now := time.Now()
	key, _ := identity.NewKey()
	material := &identity.Material{
		Key: key, CAPEM: ca.PEM,
		CertPEM: ca.Issue(t, key.Public(), testAgentID, nil, now.Add(-time.Minute), now.Add(time.Hour)),
		Identity: identity.Identity{
			AgentID: testAgentID, ClusterID: testClusterID, GatewayEndpoint: endpoint,
			SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: signer}}, SigningKeysIssuedAt: now.Add(-time.Hour),
		},
	}
	cfg := config.Default()
	cfg.CAFingerprint, cfg.ClusterID, cfg.Mode = ca.Fingerprint(), testClusterID, config.ModeFull
	verifier, err := security.NewVerifier(material.Identity.Proto())
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.New(10*time.Minute, nil)
	auth, err := tunnelauth.New(tunnelauth.Options{AgentID: testAgentID, ClusterID: testClusterID, Verifier: verifier, Clock: clk,
		Start: now.Add(-time.Minute), Skew: 30 * time.Second, MaxTTL: time.Minute, NonceMax: 100})
	if err != nil {
		t.Fatal(err)
	}
	ln := tunnel.NewListener()
	t.Cleanup(func() { _ = ln.Close() })
	c, err := New(Options{
		Config: cfg, Material: material, Store: &memStore{}, Verifier: verifier, Authorizer: auth, Clock: clk,
		Health: health.New(fake.NewClientset(), time.Second, nil), Deliver: ln.Deliver, Version: "test",
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		DialOptions: append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, dialOpts...),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, ln
}

func TestTunnelStreamFailureIsRejected(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	panel := &fakePanel{
		t:       t,
		welcome: &clusteragentv1.Welcome{AgentId: testAgentID, HeartbeatIntervalSeconds: 60},
		hello:   make(chan *clusteragentv1.Hello, 1), acks: make(chan *clusteragentv1.TunnelAck, 4),
		hbs: make(chan *clusteragentv1.Heartbeat, 1), opens: make(chan *clusteragentv1.TunnelOpen, 4), tunnels: make(chan *tunnel.Conn, 4),
	}
	gs := grpc.NewServer()
	clusteragentv1.RegisterClusterAgentGatewayServiceServer(gs, panel)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()
	defer close(panel.opens)

	// The Tunnel stream cannot be opened (e.g. transport broke right after
	// the TunnelOpen arrived).
	failTunnel := grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		if strings.HasSuffix(method, "/Tunnel") {
			return nil, errors.New("transport is closing")
		}
		return streamer(ctx, desc, cc, method, opts...)
	})
	client, _ := testClient(t, lis.Addr().String(), pub, failTunnel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	select {
	case <-panel.hello:
	case <-time.After(10 * time.Second):
		t.Fatal("no hello")
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	sh, err := security.SignTunnelHeader(priv, "k1", &clusteragentv1.TunnelHeader{
		ClusterId: testClusterID, AgentId: testAgentID, StreamId: "t-fail",
		ImpersonateUser: "zenitdeck:user:alice", IssuedAt: timestamppb.Now(),
		ExpiresAt: timestamppb.New(time.Now().Add(30 * time.Second)), Nonce: nonce,
	})
	if err != nil {
		t.Fatal(err)
	}
	panel.opens <- &clusteragentv1.TunnelOpen{StreamId: "t-fail", Header: sh}
	select {
	case a := <-panel.acks:
		if a.GetAccepted() || a.GetStreamId() != "t-fail" {
			t.Fatalf("ack %v", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("panel was not told that the tunnel failed")
	}
	// The concurrency slot was released.
	if n := len(client.sem); n != 0 {
		t.Fatalf("%d tunnel slots still held", n)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func TestRunStopsWhileBackingOff(t *testing.T) {
	// A closed port: every session fails immediately and Run backs off.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	client, _ := testClient(t, addr, pub)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func TestRenewalCSRUsesClockAndMonotonicCooldown(t *testing.T) {
	ca := testpki.NewCA(t)
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	localNow := base
	key, _ := identity.NewKey()
	// Certificate valid for 3h: renewal is due at base+2h.
	material := &identity.Material{
		Key:     key,
		CAPEM:   ca.PEM,
		CertPEM: ca.Issue(t, key.Public(), testAgentID, nil, base, base.Add(3*time.Hour)),
		Identity: identity.Identity{
			AgentID: testAgentID, ClusterID: testClusterID, GatewayEndpoint: "127.0.0.1:8443",
			SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: make([]byte, ed25519.PublicKeySize)}},
		},
	}
	cfg := config.Default()
	cfg.CAFingerprint, cfg.ClusterID = ca.Fingerprint(), testClusterID
	verifier, err := security.NewVerifier(material.Identity.Proto())
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.New(10*time.Minute, func() time.Time { return localNow })
	auth, err := tunnelauth.New(tunnelauth.Options{
		AgentID: testAgentID, ClusterID: testClusterID, Verifier: verifier, Clock: clk,
		Start: base, Skew: 30 * time.Second, MaxTTL: time.Minute, NonceMax: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{
		Config: cfg, Material: material, Store: &memStore{}, Verifier: verifier, Authorizer: auth, Clock: clk,
		Health:  health.New(fake.NewClientset(), time.Second, nil),
		Deliver: func(context.Context, net.Conn) error { return nil },
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Local clock is 5m before the 2/3 mark; corrected panel clock is +8m past it.
	localNow = base.Add(2*time.Hour - 5*time.Minute)
	if !clk.Observe(localNow.Add(8*time.Minute), localNow) {
		t.Fatal("expected +8m offset to be applied")
	}
	if csr := c.renewalCSR(); len(csr) == 0 {
		t.Fatal("expected renewal CSR when corrected clock is past 2/3 lifetime")
	}

	// Immediately calling again is suppressed by RenewalRetry.
	localNow = localNow.Add(RenewalRetry - time.Second)
	if csr := c.renewalCSR(); csr != nil {
		t.Fatal("expected renewal CSR to be rate-limited within RenewalRetry")
	}

	// After RenewalRetry local time elapses, a backward offset shift from +8m
	// to -2m must NOT block the retry cooldown (lastCSR tracks local clock).
	localNow = localNow.Add(time.Second)
	if !clk.Observe(localNow.Add(-2*time.Minute), localNow) {
		t.Fatal("expected -2m offset to be applied")
	}
	// Still past the 2/3 mark on corrected clock: 2h - 5m + 10m - 2m = 2h + 3m.
	if csr := c.renewalCSR(); len(csr) == 0 {
		t.Fatal("expected renewal CSR retry after RenewalRetry despite offset shifting backwards")
	}
}
