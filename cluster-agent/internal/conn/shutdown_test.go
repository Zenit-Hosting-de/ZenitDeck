package conn

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/proto/security"
	"github.com/zenit-hosting-de/zenitdeck/proto/tunnel"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// control is one control stream of the agent as seen by drainPanel.
type control struct {
	open func(*clusteragentv1.TunnelOpen)
	kill func()
	done <-chan struct{}
}

// drainPanel is a fake panel whose control streams can be cut; tunnels are
// served by the embedded fakePanel and, like a panel that keeps tunnels
// across reconnects, are independent of the control stream.
type drainPanel struct {
	*fakePanel
	controls chan control
}

func (p *drainPanel) Control(s grpc.BidiStreamingServer[clusteragentv1.ClusterAgentMessage, clusteragentv1.ClusterPanelMessage]) error {
	if _, err := s.Recv(); err != nil {
		return err
	}
	if err := s.Send(&clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_Welcome{Welcome: p.welcome}}); err != nil {
		return err
	}
	kill := make(chan struct{})
	done := make(chan struct{})
	sendCh := make(chan *clusteragentv1.TunnelOpen)
	recvErr := make(chan struct{})
	go func() {
		defer close(recvErr)
		for {
			m, err := s.Recv()
			if err != nil {
				return
			}
			if a := m.GetTunnelAck(); a != nil {
				p.acks <- a
			}
		}
	}()
	var once sync.Once
	p.controls <- control{
		open: func(o *clusteragentv1.TunnelOpen) {
			select {
			case sendCh <- o:
			case <-done:
			}
		},
		kill: func() { once.Do(func() { close(kill) }) },
		done: done,
	}
	defer close(done)
	for {
		select {
		case o := <-sendCh:
			_ = s.Send(&clusteragentv1.ClusterPanelMessage{Msg: &clusteragentv1.ClusterPanelMessage_TunnelOpen{TunnelOpen: o}})
		case <-kill:
			return errors.New("control stream cut")
		case <-recvErr:
			return nil
		}
	}
}

type drainEnv struct {
	t      *testing.T
	panel  *drainPanel
	client *Client
	ln     *tunnel.Listener
	priv   ed25519.PrivateKey
	cancel context.CancelFunc
	runErr chan error
}

func newDrainEnv(t *testing.T, graceSeconds int) *drainEnv {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	panel := &drainPanel{
		fakePanel: &fakePanel{
			t:       t,
			welcome: &clusteragentv1.Welcome{AgentId: testAgentID, HeartbeatIntervalSeconds: 60},
			acks:    make(chan *clusteragentv1.TunnelAck, 8), tunnels: make(chan *tunnel.Conn, 8),
		},
		controls: make(chan control, 4),
	}
	gs := grpc.NewServer()
	clusteragentv1.RegisterClusterAgentGatewayServiceServer(gs, panel)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	client, ln := testClient(t, lis.Addr().String(), pub)
	client.opts.Config.Tunnel.ShutdownGraceSeconds = graceSeconds
	ctx, cancel := context.WithCancel(context.Background())
	e := &drainEnv{t: t, panel: panel, client: client, ln: ln, priv: priv, cancel: cancel, runErr: make(chan error, 1)}
	go func() { e.runErr <- client.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-e.runErr:
		case <-time.After(time.Minute):
		}
	})
	return e
}

func (e *drainEnv) control() control {
	e.t.Helper()
	select {
	case c := <-e.panel.controls:
		return c
	case <-time.After(10 * time.Second):
		e.t.Fatal("agent did not connect")
	}
	return control{}
}

func (e *drainEnv) openMsg(id string) *clusteragentv1.TunnelOpen {
	e.t.Helper()
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	sh, err := security.SignTunnelHeader(e.priv, "k1", &clusteragentv1.TunnelHeader{
		ClusterId: testClusterID, AgentId: testAgentID, StreamId: id,
		ImpersonateUser: "zenitdeck:user:alice", IssuedAt: timestamppb.Now(),
		ExpiresAt: timestamppb.New(time.Now().Add(30 * time.Second)), Nonce: nonce,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return &clusteragentv1.TunnelOpen{StreamId: id, Header: sh}
}

// open opens a tunnel and returns the panel and the agent end.
func (e *drainEnv) open(c control, id string) (panelEnd *tunnel.Conn, agentEnd net.Conn) {
	e.t.Helper()
	accepted := make(chan net.Conn, 1)
	go func() {
		ac, err := e.ln.Accept()
		if err == nil {
			accepted <- ac
		}
	}()
	c.open(e.openMsg(id))
	select {
	case panelEnd = <-e.panel.tunnels:
	case a := <-e.panel.acks:
		e.t.Fatalf("tunnel rejected: %v", a)
	case <-time.After(10 * time.Second):
		e.t.Fatal("no tunnel")
	}
	select {
	case agentEnd = <-accepted:
	case <-time.After(10 * time.Second):
		e.t.Fatal("tunnel not delivered")
	}
	return panelEnd, agentEnd
}

// roundTrip checks that data flows both ways through the tunnel.
func roundTrip(t *testing.T, panelEnd, agentEnd net.Conn, msg string) {
	t.Helper()
	check := func(w, r net.Conn, m string) {
		if _, err := w.Write([]byte(m)); err != nil {
			t.Fatalf("write %q: %v", m, err)
		}
		_ = r.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, len(m))
		if _, err := io.ReadFull(r, buf); err != nil || string(buf) != m {
			t.Fatalf("read %q: %q %v", m, buf, err)
		}
		_ = r.SetReadDeadline(time.Time{})
	}
	check(panelEnd, agentEnd, "to-agent:"+msg)
	check(agentEnd, panelEnd, "to-panel:"+msg)
}

func (e *drainEnv) waitIdle() {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for e.client.Open() != 0 || len(e.client.sem) != 0 {
		if time.Now().After(deadline) {
			e.t.Fatalf("%d tunnels, %d slots still held", e.client.Open(), len(e.client.sem))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// assertNoClientGoroutines fails if goroutines of the control client or of
// a gRPC client transport are still running (a link that was never closed
// keeps its http2Client goroutines).
func assertNoClientGoroutines(t *testing.T) {
	t.Helper()
	leaks := []string{"conn.(*Client)", "conn.(*session)", "transport.(*http2Client)"}
	deadline := time.Now().Add(10 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		var found []string
		for _, g := range bytes.Split(buf, []byte("\n\n")) {
			for _, l := range leaks {
				if bytes.Contains(g, []byte(l)) {
					found = append(found, string(g))
					break
				}
			}
		}
		if len(found) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("leaked goroutines:\n%s", strings.Join(found, "\n\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *drainEnv) awaitRun(within time.Duration) time.Duration {
	e.t.Helper()
	start := time.Now()
	select {
	case err := <-e.runErr:
		if !errors.Is(err, context.Canceled) {
			e.t.Fatalf("Run = %v", err)
		}
		e.runErr <- err // for the cleanup
	case <-time.After(within):
		e.t.Fatalf("Run did not return within %s", within)
	}
	return time.Since(start)
}

func TestTunnelSurvivesControlReconnect(t *testing.T) {
	e := newDrainEnv(t, 25)
	c1 := e.control()
	pe, ae := e.open(c1, "t-keep")
	roundTrip(t, pe, ae, "before")

	c1.kill()
	c2 := e.control() // reconnected
	<-c1.done
	roundTrip(t, pe, ae, "after reconnect")

	// New tunnels go through the new control stream.
	pe2, ae2 := e.open(c2, "t-new")
	roundTrip(t, pe2, ae2, "second")
	if n := e.client.Open(); n != 2 {
		t.Fatalf("open tunnels %d, want 2", n)
	}

	// Ending the old tunnel releases its slot and the old connection.
	_ = ae.Close()
	_ = pe.Close()
	_ = ae2.Close()
	_ = pe2.Close()
	e.waitIdle()

	e.cancel()
	e.awaitRun(5 * time.Second)
	assertNoClientGoroutines(t)
}

func TestShutdownDrainsOpenTunnels(t *testing.T) {
	e := newDrainEnv(t, 25)
	c := e.control()
	pe, ae := e.open(c, "t-watch")

	e.cancel()
	// Run waits for the tunnel; the control stream stays up and refuses new
	// tunnels.
	select {
	case err := <-e.runErr:
		t.Fatalf("Run returned with an open tunnel: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	c.open(e.openMsg("t-late"))
	select {
	case a := <-e.panel.acks:
		if a.GetAccepted() || a.GetStreamId() != "t-late" || a.GetReason() != reasonShuttingDown {
			t.Fatalf("ack %v", a)
		}
	case <-e.panel.tunnels:
		t.Fatal("tunnel accepted while shutting down")
	case <-time.After(10 * time.Second):
		t.Fatal("no ack")
	}
	select {
	case <-c.done:
		t.Fatal("control stream closed while draining")
	default:
	}
	roundTrip(t, pe, ae, "while draining")

	// The request ends; the panel closes its end when it sees the close.
	_ = ae.Close()
	_, _ = io.Copy(io.Discard, pe)
	_ = pe.Close()
	if d := e.awaitRun(5 * time.Second); d > 3*time.Second {
		t.Fatalf("Run took %s after the last tunnel ended", d)
	}
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("control stream not closed after shutdown")
	}
	e.waitIdle()
	assertNoClientGoroutines(t)
}

func TestShutdownClosesTunnelsAfterGrace(t *testing.T) {
	e := newDrainEnv(t, 1)
	c := e.control()
	pe, ae := e.open(c, "t-stuck")
	readErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, ae)
		readErr <- err
	}()

	start := time.Now()
	e.cancel()
	// The panel learns why the tunnel ended and closes its end, like the
	// gateway does on a TunnelClose.
	_ = pe.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err := io.Copy(io.Discard, pe)
	if d := time.Since(start); d < 900*time.Millisecond {
		t.Fatalf("tunnel closed after %s, before the grace period", d)
	}
	if !errors.Is(err, tunnel.ErrRemoteClosed) || !strings.Contains(err.Error(), reasonShuttingDown) {
		t.Fatalf("panel end: %v, want TunnelClose with %q", err, reasonShuttingDown)
	}
	_ = pe.Close()
	// Grace (1s) plus the panel's close, without the cancel fallback.
	if d := e.awaitRun(10 * time.Second); d > time.Second+shutdownCloseWait {
		t.Fatalf("Run took %s after the close", d)
	}
	select {
	case <-readErr:
	case <-time.After(5 * time.Second):
		t.Fatal("agent end of the tunnel still readable after close")
	}
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("control stream not closed after shutdown")
	}
	e.waitIdle()
	assertNoClientGoroutines(t)
}

// A panel that does not end the stream after TunnelClose cannot hold the
// shutdown beyond grace + shutdownCloseWait + shutdownCancelWait.
func TestShutdownCancelsUnresponsiveTunnels(t *testing.T) {
	e := newDrainEnv(t, 1)
	c := e.control()
	_, ae := e.open(c, "t-deaf")
	readErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, ae)
		readErr <- err
	}()

	start := time.Now()
	e.cancel()
	e.awaitRun(10 * time.Second)
	limit := time.Second + shutdownCloseWait + shutdownCancelWait + time.Second
	if d := time.Since(start); d < time.Second+shutdownCloseWait-100*time.Millisecond || d > limit {
		t.Fatalf("Run took %s, want grace + close wait (< %s)", d, limit)
	}
	select {
	case <-readErr:
	case <-time.After(5 * time.Second):
		t.Fatal("agent end of the tunnel still readable after cancel")
	}
	e.waitIdle()
	assertNoClientGoroutines(t)
}

func TestShutdownWithoutTunnelsIsImmediate(t *testing.T) {
	e := newDrainEnv(t, 25)
	c := e.control()
	e.cancel()
	if d := e.awaitRun(5 * time.Second); d > 2*time.Second {
		t.Fatalf("Run took %s without open tunnels", d)
	}
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("control stream not closed")
	}
	assertNoClientGoroutines(t)
}
