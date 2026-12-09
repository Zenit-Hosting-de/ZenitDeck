package tunnel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

func connectAs(t *testing.T, g *Gateway, agentID, clusterID uuid.UUID, serial string) *agentConn {
	t.Helper()
	c := testConn(clusterID, serial)
	c.info.AgentID = agentID
	if !g.connect(context.Background(), c, &clusteragentv1.Hello{}) {
		t.Fatal("connect")
	}
	return c
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSessionLifecycle checks that the session of an agent outlives its
// control streams, remembers a bounded number of serials and is removed
// after the reconnect grace.
func TestSessionLifecycle(t *testing.T) {
	g := New(nil, nil, nil, nil, quiet(), Options{ReconnectGrace: 200 * time.Millisecond})
	agent, cluster := uuid.New(), uuid.New()

	c1 := connectAs(t, g, agent, cluster, "s1")
	s := c1.sess
	if !s.acquire(10) { // an open tunnel
		t.Fatal("acquire")
	}
	// Reconnect after the old stream ended (orphan, then reattach).
	g.unregister(c1, quiet())
	if g.sessionCount() != 1 || s.ctx.Err() != nil {
		t.Fatal("session ended with its control stream")
	}
	c2 := connectAs(t, g, agent, cluster, "s2")
	if c2.sess != s {
		t.Fatal("reconnect of the same agent got a new session")
	}
	// Replacement while the old stream is still running.
	c3 := connectAs(t, g, agent, cluster, "s3")
	g.unregister(c2, quiet())
	if c3.sess != s || s.ctx.Err() != nil {
		t.Fatal("replacement cut the session")
	}
	g.mu.RLock()
	serials := append([]string(nil), s.serials...)
	g.mu.RUnlock()
	if len(serials) != maxSessionSerials || serials[0] != "s2" || serials[1] != "s3" {
		t.Fatalf("serials %v", serials)
	}

	// No reconnect: the session is cut after the grace, with its tunnels.
	g.unregister(c3, quiet())
	waitFor(t, "session not cut after the grace", func() bool { return s.ctx.Err() != nil })
	if !errors.Is(context.Cause(s.ctx), errReconnectTimeout) {
		t.Fatalf("cause %v", context.Cause(s.ctx))
	}
	if g.sessionCount() != 0 {
		t.Fatal("session still registered")
	}
}

// TestSessionSuperseded checks that another agent of the same cluster cuts
// the session of the previous one (re-import), even while it is orphaned.
func TestSessionSuperseded(t *testing.T) {
	g := New(nil, nil, nil, nil, quiet(), Options{ReconnectGrace: time.Hour})
	cluster := uuid.New()
	old := connectAs(t, g, uuid.New(), cluster, "a")
	s := old.sess
	g.unregister(old, quiet())
	if s.ctx.Err() != nil {
		t.Fatal("orphaned session cut early")
	}
	next := connectAs(t, g, uuid.New(), cluster, "b")
	if !errors.Is(context.Cause(s.ctx), errAgentSuperseded) {
		t.Fatalf("old session: %v", context.Cause(s.ctx))
	}
	if g.sessionCount() != 1 || next.sess == s {
		t.Fatal("sessions not replaced")
	}
	g.Disconnect(cluster)
	if !errors.Is(context.Cause(next.sess.ctx), errDisconnectedByP) || g.sessionCount() != 0 {
		t.Fatal("Disconnect did not cut the session")
	}
}

// TestPendingAcrossReconnect checks that opens pending on a replaced
// control stream stay valid, and fail at once when the stream ended
// without successor.
func TestPendingAcrossReconnect(t *testing.T) {
	g := New(nil, nil, nil, nil, quiet(), Options{ReconnectGrace: time.Hour})
	agent, cluster := uuid.New(), uuid.New()
	c1 := connectAs(t, g, agent, cluster, "s1")
	s := c1.sess
	p1, ok := s.addPending("one", c1)
	if !ok {
		t.Fatal("add pending")
	}
	c2 := connectAs(t, g, agent, cluster, "s2")
	g.unregister(c1, quiet())
	if _, ok := s.addPending("late", c1); ok {
		t.Fatal("pending open accepted on an ended stream")
	}
	select {
	case <-p1.gone:
		t.Fatal("pending open of a replaced stream failed")
	default:
	}
	if !s.claim("one", &tunnelStream{ended: make(chan struct{})}) {
		t.Fatal("claim after replacement")
	}

	p2, _ := s.addPending("two", c2)
	g.unregister(c2, quiet())
	select {
	case <-p2.gone:
	default:
		t.Fatal("pending open did not fail with its stream")
	}
	if s.pendingCount() != 0 {
		t.Fatalf("%d pending opens left", s.pendingCount())
	}
}
