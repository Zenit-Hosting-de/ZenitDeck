package streams

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// panelServer is a minimal in-process gateway that records stream frames.
type panelServer struct {
	agentv1.UnimplementedAgentGatewayServiceServer
	mu      sync.Mutex
	streams []*serverStream
	opened  chan *serverStream
}

type serverStream struct {
	mu     sync.Mutex
	frames []*agentv1.StreamFrame
	send   chan *agentv1.StreamFrame // frames the panel sends to the agent
	closed chan struct{}             // agent closed its send side
	end    chan struct{}             // test ends the RPC
}

func (s *serverStream) got() []*agentv1.StreamFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*agentv1.StreamFrame(nil), s.frames...)
}

func (p *panelServer) Stream(st grpc.BidiStreamingServer[agentv1.StreamFrame, agentv1.StreamFrame]) error {
	ss := &serverStream{send: make(chan *agentv1.StreamFrame, 8), closed: make(chan struct{}), end: make(chan struct{})}
	p.mu.Lock()
	p.streams = append(p.streams, ss)
	p.mu.Unlock()
	p.opened <- ss
	go func() {
		defer close(ss.closed)
		for {
			f, err := st.Recv()
			if err != nil {
				return
			}
			ss.mu.Lock()
			ss.frames = append(ss.frames, f)
			ss.mu.Unlock()
		}
	}()
	for {
		select {
		case f := <-ss.send:
			if err := st.Send(f); err != nil {
				return err
			}
		case <-ss.closed:
			return nil
		case <-ss.end:
			return nil
		}
	}
}

func startPanel(t *testing.T) (*panelServer, *grpc.ClientConn) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	ps := &panelServer{opened: make(chan *serverStream, 8)}
	agentv1.RegisterAgentGatewayServiceServer(srv, ps)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return ps, cc
}

// fakeFollower emits one batch, then waits for cancellation (or returns err).
type fakeFollower struct {
	batches  int
	finish   error // returned after emitting if non-nil
	canceled chan struct{}
}

func (f *fakeFollower) Follow(ctx context.Context, jf *agentv1.JournalFollow, emit journal.EmitFunc) error {
	for i := 0; i < f.batches; i++ {
		if err := emit(&agentv1.JournalEntries{Entries: []*agentv1.JournalEntry{{Message: jf.GetGrep()}}}); err != nil {
			return err
		}
	}
	if f.finish != nil {
		return f.finish
	}
	<-ctx.Done()
	if f.canceled != nil {
		close(f.canceled)
	}
	return ctx.Err()
}

func followEnv(id string) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: id, Action: &agentv1.ActionEnvelope_JournalFollow{JournalFollow: &agentv1.JournalFollow{Grep: "x"}}}
}

// verifyAs returns a VerifyFunc that accepts and returns env.
func verifyAs(env *agentv1.ActionEnvelope) VerifyFunc {
	return func(*agentv1.SignedAction) (*agentv1.ActionEnvelope, error) { return env, nil }
}

func openReq(id string) *agentv1.OpenStream {
	return &agentv1.OpenStream{StreamId: id, Purpose: agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, Authorization: &agentv1.SignedAction{Payload: []byte("x")}}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOpenRejections(t *testing.T) {
	tests := []struct {
		name       string
		req        *agentv1.OpenStream
		verify     VerifyFunc
		prefill    int // streams already open
		wantReason string
		wantAction string
	}{
		{
			name: "verification failed",
			req:  openReq("s1"),
			verify: func(*agentv1.SignedAction) (*agentv1.ActionEnvelope, error) {
				return &agentv1.ActionEnvelope{ActionId: "a1"}, errors.New("nonce already used")
			},
			wantReason: "nonce already used", wantAction: "a1",
		},
		{name: "missing authorization", req: &agentv1.OpenStream{StreamId: "s1", Purpose: agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW}, verify: verifyAs(followEnv("a1")), wantReason: ReasonBadRequest},
		{name: "bad stream id", req: openReq("bad id/"), verify: verifyAs(followEnv("a1")), wantReason: ReasonBadRequest, wantAction: "a1"},
		{name: "unregistered purpose", req: &agentv1.OpenStream{StreamId: "s1", Purpose: agentv1.StreamPurpose_STREAM_PURPOSE_TERMINAL, Authorization: &agentv1.SignedAction{}},
			verify: verifyAs(followEnv("a1")), wantReason: ReasonUnsupported, wantAction: "a1"},
		{name: "kind does not match purpose", req: openReq("s1"),
			verify:     verifyAs(&agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}}}),
			wantReason: ReasonPurposeKind, wantAction: "a1"},
		{name: "duplicate id", req: openReq("s0"), verify: verifyAs(followEnv("a1")), prefill: 1, wantReason: ReasonDuplicate, wantAction: "a1"},
		{name: "too many", req: openReq("s9"), verify: verifyAs(followEnv("a1")), prefill: 2, wantReason: ReasonTooManyStreams, wantAction: "a1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, cc := startPanel(t)
			m, err := NewManager(Config{MaxConcurrent: 2}, nil)
			if err != nil {
				t.Fatal(err)
			}
			m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, LogFollowHandler{Journal: &fakeFollower{}})
			ctx, cancel := context.WithCancel(context.Background())
			defer func() { cancel(); m.CloseAll() }()
			for i := 0; i < tt.prefill; i++ {
				id := "s" + string(rune('0'+i))
				if ack, err := m.Open(ctx, cc, openReq(id), verifyAs(followEnv("p"+id))); err != nil || ack.GetStatus() != agentv1.AckStatus_ACK_STATUS_ACCEPTED {
					t.Fatalf("prefill: %v %v", ack, err)
				}
			}
			ack, err := m.Open(ctx, cc, tt.req, tt.verify)
			if err == nil {
				t.Fatal("expected rejection")
			}
			if ack.GetStatus() != agentv1.AckStatus_ACK_STATUS_REJECTED || !strings.Contains(ack.GetReason(), tt.wantReason) || ack.GetActionId() != tt.wantAction {
				t.Fatalf("ack %v", ack)
			}
			if m.Active() != tt.prefill {
				t.Fatalf("active = %d", m.Active())
			}
		})
	}
}

func TestLogFollowPanelClose(t *testing.T) {
	ps, cc := startPanel(t)
	m, _ := NewManager(Config{}, nil)
	ff := &fakeFollower{batches: 2, canceled: make(chan struct{})}
	m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, LogFollowHandler{Journal: ff})

	ack, err := m.Open(context.Background(), cc, openReq("st-1"), verifyAs(followEnv("act-7")))
	if err != nil || ack.GetStatus() != agentv1.AckStatus_ACK_STATUS_ACCEPTED || ack.GetActionId() != "act-7" {
		t.Fatalf("ack %v err %v", ack, err)
	}
	ss := <-ps.opened
	waitFor(t, func() bool { return len(ss.got()) >= 3 })
	frames := ss.got()
	h := frames[0].GetHello()
	if h == nil || h.GetStreamId() != "st-1" || h.GetActionId() != "act-7" || h.GetPurpose() != agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW {
		t.Fatalf("first frame %v", frames[0])
	}
	for _, f := range frames[1:3] {
		if f.GetStreamId() != "st-1" || f.GetJournal().GetEntries()[0].GetMessage() != "x" {
			t.Fatalf("frame %v", f)
		}
	}
	if m.Active() != 1 {
		t.Fatalf("active %d", m.Active())
	}
	// Panel closes the stream -> handler context canceled -> stream released.
	ss.send <- &agentv1.StreamFrame{StreamId: "st-1", Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{}}}
	select {
	case <-ff.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("handler not canceled")
	}
	waitFor(t, func() bool { return m.Active() == 0 })
}

func TestHandlerEndSendsClose(t *testing.T) {
	tests := []struct {
		name     string
		finish   error
		wantCode int32
		wantErr  string
	}{
		{"journalctl exited", errors.New("journalctl exited"), 1, "journalctl exited"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps, cc := startPanel(t)
			m, _ := NewManager(Config{}, nil)
			m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, LogFollowHandler{Journal: &fakeFollower{batches: 1, finish: tt.finish}})
			if _, err := m.Open(context.Background(), cc, openReq("s"), verifyAs(followEnv("a"))); err != nil {
				t.Fatal(err)
			}
			ss := <-ps.opened
			<-ss.closed
			frames := ss.got()
			last := frames[len(frames)-1].GetClose()
			if len(frames) != 3 || last == nil || last.GetExitCode() != tt.wantCode || last.GetError() != tt.wantErr {
				t.Fatalf("frames %v", frames)
			}
			waitFor(t, func() bool { return m.Active() == 0 })
		})
	}
}

func TestCloseAll(t *testing.T) {
	ps, cc := startPanel(t)
	m, _ := NewManager(Config{}, nil)
	ff := &fakeFollower{canceled: make(chan struct{})}
	m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, LogFollowHandler{Journal: ff})
	if _, err := m.Open(context.Background(), cc, openReq("s"), verifyAs(followEnv("a"))); err != nil {
		t.Fatal(err)
	}
	<-ps.opened
	m.CloseAll()
	if m.Active() != 0 {
		t.Fatal("still active")
	}
}

func TestRegisterPanics(t *testing.T) {
	tests := []struct {
		name string
		do   func(m *Manager)
	}{
		{"unspecified", func(m *Manager) { m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_UNSPECIFIED, LogFollowHandler{}) }},
		{"duplicate", func(m *Manager) {
			m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, LogFollowHandler{})
			m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, LogFollowHandler{})
		}},
		{"unknown kind", func(m *Manager) { m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_TERMINAL, badKind{}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := NewManager(Config{}, nil)
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic")
				}
			}()
			tt.do(m)
		})
	}
}

type badKind struct{ LogFollowHandler }

func (badKind) Kind() string { return "nope" }

type nonDrainingHandler struct {
	release chan struct{}
}

func (nonDrainingHandler) Kind() string { return "journal_follow" }

func (h nonDrainingHandler) Serve(context.Context, *agentv1.ActionEnvelope, *Stream) (int32, error) {
	<-h.release
	return 0, nil
}

func TestReadOnlyStreamFloodThenClose(t *testing.T) {
	ps, cc := startPanel(t)
	m, _ := NewManager(Config{CloseTimeoutSeconds: 10}, nil)
	ff := &fakeFollower{batches: 1, canceled: make(chan struct{})}
	m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, LogFollowHandler{Journal: ff})

	if _, err := m.Open(context.Background(), cc, openReq("ro"), verifyAs(followEnv("a1"))); err != nil {
		t.Fatal(err)
	}
	ss := <-ps.opened
	for i := 0; i < incomingBuffer*3; i++ {
		ss.send <- &agentv1.StreamFrame{StreamId: "ro", Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("x")}}}
	}
	ss.send <- &agentv1.StreamFrame{StreamId: "ro", Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{}}}
	select {
	case <-ff.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("read-only stream stalled after incoming flood")
	}
	waitFor(t, func() bool { return m.Active() == 0 })
}

func TestHandlerExitWithFullIncomingBufferDoesNotStall(t *testing.T) {
	ps, cc := startPanel(t)
	m, _ := NewManager(Config{CloseTimeoutSeconds: 10}, nil)
	rel := make(chan struct{})
	m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, nonDrainingHandler{release: rel})

	if _, err := m.Open(context.Background(), cc, openReq("nd"), verifyAs(followEnv("a2"))); err != nil {
		t.Fatal(err)
	}
	ss := <-ps.opened
	// Fill s.in completely so the recv goroutine blocks on s.in <- f.
	for i := 0; i < incomingBuffer+16; i++ {
		ss.send <- &agentv1.StreamFrame{StreamId: "nd", Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("x")}}}
	}
	// Let the frames queue into the recv goroutine before the handler exits.
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	close(rel)
	select {
	case <-ss.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("agent did not close send side promptly")
	}
	waitFor(t, func() bool { return m.Active() == 0 })
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("close stalled for %s", d)
	}
	frames := ss.got()
	if len(frames) == 0 || frames[len(frames)-1].GetClose() == nil {
		t.Fatalf("missing StreamClose frame: %v", frames)
	}
}
