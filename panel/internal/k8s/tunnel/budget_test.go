package tunnel

import (
	"context"
	"crypto/x509"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/logthrottle"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// recSink records the sink calls in order; disconnected blocks until
// release is closed when block is set.
type recSink struct {
	mu      sync.Mutex
	events  []string
	beats   int
	block   bool
	entered chan struct{}
	release chan struct{}
}

func (s *recSink) add(e string) {
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
}

func (s *recSink) AgentConnected(_ context.Context, a AgentInfo, _ *clusteragentv1.Hello) {
	s.add("online:" + a.Serial)
}

func (s *recSink) AgentHeartbeat(context.Context, AgentInfo, *clusteragentv1.Health) {
	s.mu.Lock()
	s.beats++
	s.mu.Unlock()
}

func (s *recSink) AgentDisconnected(_ context.Context, a AgentInfo) {
	if s.block {
		close(s.entered)
		<-s.release
	}
	s.add("offline:" + a.Serial)
}

func (s *recSink) snapshot() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...), s.beats
}

type countRenewer struct {
	mu    sync.Mutex
	calls int
}

func (r *countRenewer) Renew(context.Context, uuid.UUID, *x509.Certificate, []byte) (*agentv1.CertificateRenewal, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return &agentv1.CertificateRenewal{}, nil
}

func (r *countRenewer) RetirePredecessors(context.Context, uuid.UUID, string) error { return nil }

func testConn(clusterID uuid.UUID, serial string) *agentConn {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &agentConn{
		info:   AgentInfo{AgentID: uuid.New(), ClusterID: clusterID, Serial: serial},
		send:   make(chan *clusteragentv1.ClusterPanelMessage, 64),
		cancel: cancel, done: ctx.Done(), pending: map[string]*pendingTunnel{},
		warns: logthrottle.New(time.Minute, 5), dropWarns: logthrottle.New(time.Minute, 1),
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestMessageBudget checks that heartbeats and certificate requests that
// reach the database are limited per connection (SECURITY.md 4.8).
func TestMessageBudget(t *testing.T) {
	hb := &clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_Heartbeat{
		Heartbeat: &clusteragentv1.Heartbeat{Health: &clusteragentv1.Health{NodeCount: 1}}}}
	csr := &clusteragentv1.ClusterAgentMessage{Msg: &clusteragentv1.ClusterAgentMessage_CertificateRequest{
		CertificateRequest: &agentv1.CertificateRequest{CsrPem: []byte("x")}}}
	tests := []struct {
		name       string
		msg        *clusteragentv1.ClusterAgentMessage
		gaps       []time.Duration // time before each message
		wantPassed int
		kind       string
	}{
		{"heartbeat flood", hb, []time.Duration{0, time.Millisecond, time.Second, 2 * time.Second}, 1, dropHeartbeat},
		{"heartbeats at the interval", hb, []time.Duration{0, 15 * time.Second, 15 * time.Second}, 3, dropHeartbeat},
		{"heartbeat after half the interval", hb, []time.Duration{0, 7 * time.Second, 500 * time.Millisecond}, 2, dropHeartbeat},
		{"certificate request flood", csr, []time.Duration{0, time.Second, 30 * time.Second}, 1, dropCertRequest},
		{"certificate requests a minute apart", csr, []time.Duration{0, time.Minute, time.Minute}, 3, dropCertRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sink, ren := &recSink{}, &countRenewer{}
			g := New(nil, nil, sink, ren, quiet(), Options{HeartbeatInterval: 15 * time.Second})
			now := time.Unix(1_700_000_000, 0)
			g.now = func() time.Time { return now }
			c := testConn(uuid.New(), "s1")
			for _, gap := range tc.gaps {
				now = now.Add(gap)
				g.handle(context.Background(), quiet(), c, tc.msg)
			}
			_, beats := sink.snapshot()
			passed := beats
			if tc.kind == dropCertRequest {
				passed = ren.calls
			}
			if passed != tc.wantPassed {
				t.Fatalf("%d messages passed, want %d", passed, tc.wantPassed)
			}
			if got := testutil.ToFloat64(g.m.dropped.WithLabelValues(tc.kind)); int(got) != len(tc.gaps)-tc.wantPassed {
				t.Fatalf("dropped %v, want %d", got, len(tc.gaps)-tc.wantPassed)
			}
		})
	}
}

// TestReconnectStatusOrder checks that the offline write of an ending
// connection cannot overtake the online write of its successor.
func TestReconnectStatusOrder(t *testing.T) {
	sink := &recSink{}
	g := New(nil, nil, sink, nil, quiet(), Options{})
	cluster := uuid.New()
	old := testConn(cluster, "old")
	if !g.connect(context.Background(), old, &clusteragentv1.Hello{}) {
		t.Fatal("connect old")
	}

	sink.mu.Lock()
	sink.block, sink.entered, sink.release = true, make(chan struct{}), make(chan struct{})
	sink.mu.Unlock()
	go g.unregister(old, quiet())
	<-sink.entered // the old stream decided it is current and writes "offline"

	connected := make(chan struct{})
	next := testConn(cluster, "new")
	go func() {
		g.connect(context.Background(), next, &clusteragentv1.Hello{})
		close(connected)
	}()
	select {
	case <-connected:
		t.Fatal("new connection reported online before the old offline write finished")
	case <-time.After(50 * time.Millisecond):
	}
	close(sink.release)
	<-connected

	events, _ := sink.snapshot()
	want := []string{"online:old", "offline:old", "online:new"}
	if len(events) != len(want) {
		t.Fatalf("events %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events %v, want %v", events, want)
		}
	}
	if !g.IsConnected(cluster) {
		t.Fatal("new connection not registered")
	}

	// A replaced connection ending later writes nothing.
	sink.mu.Lock()
	sink.block = false
	sink.mu.Unlock()
	g.unregister(old, quiet())
	if events, _ := sink.snapshot(); len(events) != 3 {
		t.Fatalf("replaced connection wrote %v", events)
	}
}
