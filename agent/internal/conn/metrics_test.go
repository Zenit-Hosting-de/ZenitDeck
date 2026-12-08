package conn

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/nonce"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/testpki"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// sampleAt returns a sample whose uptime encodes its sequence number.
func sampleAt(seq int) *agentv1.MetricSample {
	return &agentv1.MetricSample{Time: timestamppb.New(time.Unix(1_700_000_000+int64(seq), 0)), UptimeSeconds: uint64(seq)}
}

func TestMetricsSending(t *testing.T) {
	tests := []struct {
		name        string
		capacity    int
		backlog     int
		batchMax    int
		welcomeSecs uint32
		wantFirst   []int // uptime seqs of the flushed backlog, in order
		wantBatches int
		wantDropped string
	}{
		{name: "backlog in batches", capacity: 10, backlog: 5, batchMax: 2, welcomeSecs: 1,
			wantFirst: []int{0, 1, 2, 3, 4}, wantBatches: 3},
		{name: "full buffer reports drops", capacity: 3, backlog: 5, batchMax: 10, welcomeSecs: 1,
			wantFirst: []int{2, 3, 4}, wantBatches: 1, wantDropped: "2"},
		{name: "local interval when welcome has none", capacity: 4, backlog: 1, batchMax: 1, welcomeSecs: 0,
			wantFirst: []int{0}, wantBatches: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := metrics.NewBuffer(tt.capacity)
			for i := range tt.backlog {
				buf.Push(sampleAt(i))
			}
			gw, client := newMetricsTestClient(t, buf, tt.batchMax)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = client.Run(ctx); close(done) }()
			t.Cleanup(func() { cancel(); <-done })

			conn := <-gw.conns
			conn.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
			conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
				AgentId: "me", PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 60, MetricsIntervalSeconds: tt.welcomeSecs,
			}}}

			var got []int
			batches := 0
			dropped := ""
			for len(got) < len(tt.wantFirst) || (tt.wantDropped != "" && dropped == "") {
				m := conn.expect(t, "metrics", func(m *agentv1.AgentMessage) bool {
					return m.GetMetrics() != nil || m.GetEvent().GetKind() == "metrics_dropped"
				})
				if ev := m.GetEvent(); ev != nil {
					dropped = ev.GetAttributes()["count"]
					continue
				}
				batches++
				if n := len(m.GetMetrics().GetSamples()); n > tt.batchMax {
					t.Fatalf("batch of %d samples exceeds max %d", n, tt.batchMax)
				}
				for _, s := range m.GetMetrics().GetSamples() {
					got = append(got, int(s.GetUptimeSeconds()))
				}
			}
			if len(got) != len(tt.wantFirst) || batches != tt.wantBatches || dropped != tt.wantDropped {
				t.Fatalf("got samples %v in %d batches (dropped %q), want %v in %d (dropped %q)",
					got, batches, dropped, tt.wantFirst, tt.wantBatches, tt.wantDropped)
			}
			for i := range got {
				if got[i] != tt.wantFirst[i] {
					t.Fatalf("order: got %v want %v", got, tt.wantFirst)
				}
			}

			// Live samples pushed later are sent on the next tick.
			buf.Push(sampleAt(100))
			m := conn.expect(t, "live sample", func(m *agentv1.AgentMessage) bool { return m.GetMetrics() != nil })
			if s := m.GetMetrics().GetSamples(); len(s) != 1 || s[0].GetUptimeSeconds() != 100 {
				t.Fatalf("live batch %v", s)
			}

			// After a disconnect, samples collected meanwhile are flushed on the next Welcome.
			close(conn.done)
			buf.Push(sampleAt(200))
			conn2 := <-gw.conns
			conn2.expect(t, "hello after reconnect", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
			conn2.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
				AgentId: "me", PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 60, MetricsIntervalSeconds: tt.welcomeSecs,
			}}}
			m = conn2.expect(t, "buffered sample", func(m *agentv1.AgentMessage) bool { return m.GetMetrics() != nil })
			if s := m.GetMetrics().GetSamples(); len(s) == 0 || s[len(s)-1].GetUptimeSeconds() != 200 {
				t.Fatalf("reconnect batch %v", s)
			}
		})
	}
}

func newMetricsTestClient(t *testing.T, buf *metrics.Buffer, batchMax int) (*fakeGateway, *Client) {
	t.Helper()
	ca := testpki.NewCA(t, "ca")
	signPub, _, _ := ed25519.GenerateKey(rand.Reader)
	creds := credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{ca.ServerCert(t)},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool(),
	})
	gw := &fakeGateway{conns: make(chan *fakeConn, 4)}
	srv := grpc.NewServer(grpc.Creds(creds))
	agentv1.RegisterAgentGatewayServiceServer(srv, gw)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	store, _ := identity.NewStore(t.TempDir())
	key, _ := store.GenerateKey()
	_ = store.SaveCertificate(ca.Issue(t, key.Public(), "me", time.Now().Add(-time.Minute), 90*24*time.Hour))
	_ = store.SaveCABundle(ca.PEM())
	_ = store.SaveIdentity(identity.Identity{AgentID: "me", SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: signPub}}})
	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: lis.Addr().String(), CAFingerprint: ca.Fingerprint()}
	nc, _ := nonce.Open("")
	client, err := New(Options{
		Config: cfg, Store: store, Dispatcher: actions.NewDispatcher(), Nonces: nc,
		Inventory:       func(context.Context) *agentv1.Inventory { return &agentv1.Inventory{} },
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Backoff:         &Backoff{Min: 10 * time.Millisecond, Max: 50 * time.Millisecond},
		Metrics:         buf,
		MetricsInterval: time.Second,
		MetricsBatchMax: batchMax,
	})
	if err != nil {
		t.Fatal(err)
	}
	return gw, client
}

// TestInvalidUTF8DoesNotBreakConnection: a sample with a mount point that is
// not valid UTF-8 (e.g. the CP437 label of an automounted USB stick) used to
// fail the marshal in Send and tear down the connection on every metrics
// tick. It must be sent with U+FFFD instead, on the same connection.
func TestInvalidUTF8DoesNotBreakConnection(t *testing.T) {
	buf := metrics.NewBuffer(10)
	bad := sampleAt(1)
	bad.Disks = []*agentv1.DiskUsage{{Mountpoint: "/media/usb/K\x81CHE", Device: "/dev/sdb1"}}
	buf.Push(bad)
	gw, client := newMetricsTestClient(t, buf, 10)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = client.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	conn := <-gw.conns
	conn.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: "me", PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 60, MetricsIntervalSeconds: 1,
	}}}
	m := conn.expect(t, "metrics", func(m *agentv1.AgentMessage) bool { return m.GetMetrics() != nil })
	s := m.GetMetrics().GetSamples()
	if len(s) != 1 || len(s[0].GetDisks()) != 1 || s[0].GetDisks()[0].GetMountpoint() != "/media/usb/K�CHE" {
		t.Fatalf("samples = %v", s)
	}
	buf.Push(sampleAt(2))
	m = conn.expect(t, "next sample on the same connection", func(m *agentv1.AgentMessage) bool { return m.GetMetrics() != nil })
	if s := m.GetMetrics().GetSamples(); len(s) != 1 || s[0].GetUptimeSeconds() != 2 {
		t.Fatalf("samples = %v", s)
	}
}
