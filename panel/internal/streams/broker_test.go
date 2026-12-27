package streams

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// gatewayStub delegates Stream to the broker like the real gateway will.
type gatewayStub struct {
	agentv1.UnimplementedAgentGatewayServiceServer
	b *Broker
}

func (g gatewayStub) Stream(s agentv1.AgentGatewayService_StreamServer) error {
	return g.b.HandleStream(s)
}

// fakeIdentify reads the agent id from metadata instead of a client certificate.
func fakeIdentify(ctx context.Context) (uuid.UUID, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	v := md.Get("x-agent-id")
	if len(v) != 1 {
		return uuid.Nil, errors.New("no identity")
	}
	return uuid.Parse(v[0])
}

type harness struct {
	t      *testing.T
	b      *Broker
	client agentv1.AgentGatewayServiceClient

	mu     sync.Mutex
	onOpen func(agentID uuid.UUID, o *agentv1.OpenStream)
	online map[uuid.UUID]bool

	metrics *telemetry.Metrics
}

func testConfig() Config {
	c := DefaultConfig()
	c.OpenTimeout = Duration{time.Second}
	c.MaxPerAgent = 2
	c.MaxPerUser = 3
	c.MaxFrameBytes = 4096
	return c
}

func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	h := &harness{t: t, online: map[uuid.UUID]bool{}, metrics: telemetry.New()}
	b, err := NewBroker(Options{Config: cfg, Identify: fakeIdentify, Metrics: h.metrics, Send: func(agentID uuid.UUID, m *agentv1.PanelMessage) bool {
		h.mu.Lock()
		ok, fn := h.online[agentID], h.onOpen
		h.mu.Unlock()
		if !ok {
			return false
		}
		if fn != nil && m.GetOpenStream() != nil {
			go fn(agentID, m.GetOpenStream())
		}
		return true
	}})
	if err != nil {
		t.Fatal(err)
	}
	h.b = b
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	agentv1.RegisterAgentGatewayServiceServer(srv, gatewayStub{b: b})
	go func() { _ = srv.Serve(lis) }()
	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close(); srv.Stop() })
	h.client = agentv1.NewAgentGatewayServiceClient(cc)
	return h
}

func (h *harness) setOnline(id uuid.UUID) {
	h.mu.Lock()
	h.online[id] = true
	h.mu.Unlock()
}

func (h *harness) setOnOpen(fn func(agentID uuid.UUID, o *agentv1.OpenStream)) {
	h.mu.Lock()
	h.onOpen = fn
	h.mu.Unlock()
}

// dial opens a data stream as agent id.
func (h *harness) dial(ctx context.Context, id uuid.UUID) agentv1.AgentGatewayService_StreamClient {
	ctx = metadata.AppendToOutgoingContext(ctx, "x-agent-id", id.String())
	cs, err := h.client.Stream(ctx)
	if err != nil {
		h.t.Error(err)
		return nil
	}
	return cs
}

func hello(o *agentv1.OpenStream) *agentv1.StreamFrame {
	return &agentv1.StreamFrame{StreamId: o.GetStreamId(), Frame: &agentv1.StreamFrame_Hello{Hello: &agentv1.StreamHello{
		StreamId: o.GetStreamId(), Purpose: o.GetPurpose(), ActionId: "act-1",
	}}}
}

func openReq(agentID uuid.UUID, user string) OpenRequest {
	return OpenRequest{AgentID: agentID, User: user, Purpose: agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW,
		Authorization: &agentv1.SignedAction{Payload: []byte("x")}, ActionID: "act-1"}
}

func journalFrame(msg string) *agentv1.StreamFrame {
	return &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Journal{Journal: &agentv1.JournalEntries{
		Entries: []*agentv1.JournalEntry{{Message: msg}},
	}}}
}

// agentResult carries what the fake agent observed.
type agentResult struct {
	err    error
	frames []*agentv1.StreamFrame
}

func TestOpen(t *testing.T) {
	agent := uuid.New()
	other := uuid.New()

	type tc struct {
		name    string
		online  bool
		agent   func(h *harness, id uuid.UUID, o *agentv1.OpenStream, res chan<- agentResult)
		wantErr error
		// wantAgentCode is the status the fake agent's stream ends with (when it dialed).
		wantAgentCode codes.Code
		check         func(t *testing.T, s *Stream)
	}
	tests := []tc{
		{
			name: "ok exchange and close", online: true,
			agent: func(h *harness, id uuid.UUID, o *agentv1.OpenStream, res chan<- agentResult) {
				cs := h.dial(context.Background(), id)
				_ = cs.Send(hello(o))
				_ = cs.Send(journalFrame("line 1"))
				f, err := cs.Recv()
				if err != nil {
					res <- agentResult{err: err}
					return
				}
				_, err = cs.Recv() // panel closes
				res <- agentResult{err: err, frames: []*agentv1.StreamFrame{f}}
			},
			wantAgentCode: codes.OK,
			check: func(t *testing.T, s *Stream) {
				f, err := s.Recv()
				if err != nil || f.GetJournal().GetEntries()[0].GetMessage() != "line 1" {
					t.Fatalf("recv = %v, %v", f, err)
				}
				if err := s.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("hi")}}}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
				s.Close()
			},
		},
		{name: "agent offline", online: false, wantErr: ErrNotConnected},
		{
			name: "agent never connects", online: true,
			agent:   func(*harness, uuid.UUID, *agentv1.OpenStream, chan<- agentResult) {},
			wantErr: ErrOpenTimeout,
		},
		{
			name: "different agent identity", online: true,
			agent: func(h *harness, _ uuid.UUID, o *agentv1.OpenStream, res chan<- agentResult) {
				cs := h.dial(context.Background(), other)
				_ = cs.Send(hello(o))
				_, err := cs.Recv()
				res <- agentResult{err: err}
			},
			wantErr: ErrIdentityMismatch, wantAgentCode: codes.PermissionDenied,
		},
		{
			name: "unknown stream id", online: true,
			agent: func(h *harness, id uuid.UUID, o *agentv1.OpenStream, res chan<- agentResult) {
				cs := h.dial(context.Background(), id)
				f := hello(o)
				f.GetHello().StreamId, f.StreamId = strings.Repeat("0", 32), ""
				_ = cs.Send(f)
				_, err := cs.Recv()
				res <- agentResult{err: err}
			},
			wantErr: ErrOpenTimeout, wantAgentCode: codes.PermissionDenied,
		},
		{
			name: "first frame is not hello", online: true,
			agent: func(h *harness, id uuid.UUID, _ *agentv1.OpenStream, res chan<- agentResult) {
				cs := h.dial(context.Background(), id)
				_ = cs.Send(journalFrame("x"))
				_, err := cs.Recv()
				res <- agentResult{err: err}
			},
			wantErr: ErrOpenTimeout, wantAgentCode: codes.InvalidArgument,
		},
		{
			name: "purpose mismatch", online: true,
			agent: func(h *harness, id uuid.UUID, o *agentv1.OpenStream, res chan<- agentResult) {
				cs := h.dial(context.Background(), id)
				f := hello(o)
				f.GetHello().Purpose = agentv1.StreamPurpose_STREAM_PURPOSE_TERMINAL
				_ = cs.Send(f)
				_, err := cs.Recv()
				res <- agentResult{err: err}
			},
			wantErr: errors.New("stream hello does not match the request"), wantAgentCode: codes.InvalidArgument,
		},
		{
			name: "rejected by agent", online: true,
			agent: func(h *harness, id uuid.UUID, _ *agentv1.OpenStream, _ chan<- agentResult) {
				h.b.Reject(id, "act-1", "capability disabled")
			},
			wantErr: ErrRejected,
		},
		{
			name: "agent ends stream: buffered frames then EOF", online: true,
			agent: func(h *harness, id uuid.UUID, o *agentv1.OpenStream, res chan<- agentResult) {
				cs := h.dial(context.Background(), id)
				_ = cs.Send(hello(o))
				_ = cs.Send(journalFrame("a"))
				_ = cs.Send(journalFrame("b"))
				_ = cs.CloseSend()
				_, err := cs.Recv()
				res <- agentResult{err: err}
			},
			wantAgentCode: codes.OK,
			check: func(t *testing.T, s *Stream) {
				var got []string
				for {
					f, err := s.Recv()
					if err != nil {
						if !errors.Is(err, io.EOF) {
							t.Fatalf("err = %v, want EOF", err)
						}
						break
					}
					got = append(got, f.GetJournal().GetEntries()[0].GetMessage())
				}
				if strings.Join(got, ",") != "a,b" {
					t.Fatalf("got %v", got)
				}
				s.Close()
			},
		},
		{
			name: "frame too large from agent", online: true,
			agent: func(h *harness, id uuid.UUID, o *agentv1.OpenStream, res chan<- agentResult) {
				cs := h.dial(context.Background(), id)
				_ = cs.Send(hello(o))
				_ = cs.Send(journalFrame(strings.Repeat("x", 8192)))
				_, err := cs.Recv()
				res <- agentResult{err: err}
			},
			wantAgentCode: codes.ResourceExhausted,
			check: func(t *testing.T, s *Stream) {
				if _, err := s.Recv(); !errors.Is(err, ErrFrameTooLarge) {
					t.Fatalf("err = %v", err)
				}
				if err := s.Send(journalFrame(strings.Repeat("x", 8192))); !errors.Is(err, ErrFrameTooLarge) {
					t.Fatalf("send err = %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, testConfig())
			if tt.online {
				h.setOnline(agent)
			}
			res := make(chan agentResult, 1)
			dialed := tt.wantAgentCode != codes.OK || tt.check != nil
			if tt.agent != nil {
				h.setOnOpen(func(id uuid.UUID, o *agentv1.OpenStream) {
					if o.GetStreamId() == "" || len(o.GetStreamId()) != 32 || o.GetAuthorization() == nil {
						t.Errorf("bad OpenStream %v", o)
					}
					tt.agent(h, id, o, res)
				})
			}
			s, err := h.b.Open(context.Background(), openReq(agent, "u1"))
			if tt.wantErr != nil {
				if err == nil || (!errors.Is(err, tt.wantErr) && err.Error() != tt.wantErr.Error()) {
					t.Fatalf("Open err = %v, want %v", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if tt.check != nil {
				tt.check(t, s)
			}
			if dialed {
				select {
				case r := <-res:
					code := status.Code(r.err)
					if errors.Is(r.err, io.EOF) {
						code = codes.OK
					}
					if code != tt.wantAgentCode {
						t.Fatalf("agent stream ended with %v, want %v", r.err, tt.wantAgentCode)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("fake agent did not finish")
				}
			}
			waitCounts(t, h.b, 0, 0)
			h.b.mu.Lock()
			if len(h.b.perAgent) != 0 || len(h.b.perUser) != 0 || len(h.b.byAction) != 0 {
				t.Errorf("slots not released: %v %v %v", h.b.perAgent, h.b.perUser, h.b.byAction)
			}
			h.b.mu.Unlock()
		})
	}
}

func waitCounts(t *testing.T, b *Broker, wantPending, wantActive int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		p, a := b.Counts()
		if p == wantPending && a == wantActive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("counts = %d pending, %d active; want %d, %d", p, a, wantPending, wantActive)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// autoAgent answers every OpenStream with a hello and keeps the stream open
// until the panel ends it.
func autoAgent(h *harness) func(uuid.UUID, *agentv1.OpenStream) {
	return func(id uuid.UUID, o *agentv1.OpenStream) {
		cs := h.dial(context.Background(), id)
		if cs == nil {
			return
		}
		_ = cs.Send(hello(o))
		for {
			if _, err := cs.Recv(); err != nil {
				return
			}
		}
	}
}

func TestLimits(t *testing.T) {
	a1, a2 := uuid.New(), uuid.New()
	tests := []struct {
		name  string
		opens []OpenRequest
		want  []error
	}{
		{
			name:  "per agent",
			opens: []OpenRequest{openReq(a1, "u1"), openReq(a1, "u2"), openReq(a1, "u3")},
			want:  []error{nil, nil, ErrLimit},
		},
		{
			name:  "per user",
			opens: []OpenRequest{openReq(a1, "u1"), openReq(a2, "u1"), openReq(a2, "u1"), openReq(a1, "u1")},
			want:  []error{nil, nil, nil, ErrLimit},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.MaxPerAgent = 2
			cfg.MaxPerUser = 3
			h := newHarness(t, cfg)
			h.setOnline(a1)
			h.setOnline(a2)
			h.setOnOpen(autoAgent(h))
			var open []*Stream
			for i, r := range tt.opens {
				s, err := h.b.Open(context.Background(), r)
				if !errors.Is(err, tt.want[i]) {
					t.Fatalf("open %d: err = %v, want %v", i, err, tt.want[i])
				}
				if s != nil {
					open = append(open, s)
				}
			}
			if got := testutil.ToFloat64(h.metrics.StreamOpenFailures.WithLabelValues(telemetry.StreamOpenLimit)); got != 1 {
				t.Fatalf("data_stream_open_failures_total{reason=\"limit\"} = %v", got)
			}
			for _, s := range open {
				s.Close()
			}
			waitCounts(t, h.b, 0, 0)
			// Slots are free again.
			s, err := h.b.Open(context.Background(), tt.opens[len(tt.opens)-1])
			if err != nil {
				t.Fatalf("open after close: %v", err)
			}
			s.Close()
		})
	}
}

func TestTimeouts(t *testing.T) {
	agent := uuid.New()
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr error
	}{
		{name: "idle", mutate: func(c *Config) { c.IdleTimeout = Duration{100 * time.Millisecond} }, wantErr: ErrIdleTimeout},
		{name: "max duration", mutate: func(c *Config) { c.IdleTimeout = Duration{0}; c.MaxDuration = Duration{150 * time.Millisecond} }, wantErr: ErrMaxDuration},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			tt.mutate(&cfg)
			h := newHarness(t, cfg)
			h.setOnline(agent)
			h.setOnOpen(autoAgent(h))
			s, err := h.b.Open(context.Background(), openReq(agent, "u"))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := s.Recv(); done <- err }()
			select {
			case err := <-done:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("stream not closed")
			}
			waitCounts(t, h.b, 0, 0)
		})
	}
}

func TestOpenContextCanceled(t *testing.T) {
	agent := uuid.New()
	h := newHarness(t, testConfig())
	h.setOnline(agent)
	ctx, cancel := context.WithCancel(context.Background())
	h.setOnOpen(func(uuid.UUID, *agentv1.OpenStream) { cancel() })
	if _, err := h.b.Open(ctx, openReq(agent, "u")); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	waitCounts(t, h.b, 0, 0)
}

func TestCloseAgent(t *testing.T) {
	agent := uuid.New()
	h := newHarness(t, testConfig())
	h.setOnline(agent)
	h.setOnOpen(autoAgent(h))
	s, err := h.b.Open(context.Background(), openReq(agent, "u"))
	if err != nil {
		t.Fatal(err)
	}
	h.b.CloseAgent(agent)
	if _, err := s.Recv(); !errors.Is(err, ErrAgentGone) {
		t.Fatalf("err = %v", err)
	}
	waitCounts(t, h.b, 0, 0)
}

func TestRejectOtherAgent(t *testing.T) {
	agent := uuid.New()
	h := newHarness(t, testConfig())
	h.setOnline(agent)
	got := make(chan bool, 1)
	h.setOnOpen(func(uuid.UUID, *agentv1.OpenStream) { got <- h.b.Reject(uuid.New(), "act-1", "x") })
	_, err := h.b.Open(context.Background(), openReq(agent, "u"))
	if !errors.Is(err, ErrOpenTimeout) {
		t.Fatalf("err = %v", err)
	}
	if <-got {
		t.Fatal("reject from another agent matched")
	}
}

func TestOpenRequestValidation(t *testing.T) {
	h := newHarness(t, testConfig())
	valid := openReq(uuid.New(), "u")
	tests := []struct {
		name string
		mut  func(*OpenRequest)
	}{
		{"no agent", func(r *OpenRequest) { r.AgentID = uuid.Nil }},
		{"no purpose", func(r *OpenRequest) { r.Purpose = agentv1.StreamPurpose_STREAM_PURPOSE_UNSPECIFIED }},
		{"no authorization", func(r *OpenRequest) { r.Authorization = nil }},
		{"no action id", func(r *OpenRequest) { r.ActionID = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := valid
			tt.mut(&r)
			if _, err := h.b.Open(context.Background(), r); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*Config)
		ok   bool
	}{
		{"defaults", func(*Config) {}, true},
		{"open timeout too small", func(c *Config) { c.OpenTimeout = Duration{time.Millisecond} }, false},
		{"negative idle", func(c *Config) { c.IdleTimeout = Duration{-time.Second} }, false},
		{"frame too big", func(c *Config) { c.MaxFrameBytes = 16 << 20 }, false},
		{"no per agent", func(c *Config) { c.MaxPerAgent = 0 }, false},
		{"no per user", func(c *Config) { c.MaxPerUser = 0 }, false},
		{"no buffer", func(c *Config) { c.RecvBuffer = 0 }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mut(&c)
			if err := c.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
}

func TestDurationJSON(t *testing.T) {
	var d Duration
	if err := d.UnmarshalJSON([]byte(`"15s"`)); err != nil || d.Duration != 15*time.Second {
		t.Fatalf("%v %v", d, err)
	}
	if err := d.UnmarshalJSON([]byte(`15`)); err == nil {
		t.Fatal("number accepted")
	}
	b, _ := Duration{time.Minute}.MarshalJSON()
	if string(b) != `"1m0s"` {
		t.Fatalf("%s", b)
	}
}

func TestCloseAgentDuringRecvFirst(t *testing.T) {
	agent := uuid.New()
	h := newHarness(t, testConfig())
	h.setOnline(agent)

	dialed := make(chan struct{})
	release := make(chan struct{})
	agentErr := make(chan error, 1)
	h.setOnOpen(func(id uuid.UUID, o *agentv1.OpenStream) {
		cs := h.dial(context.Background(), id)
		close(dialed)
		<-release
		_ = cs.Send(hello(o))
		_, err := cs.Recv()
		agentErr <- err
	})

	openErr := make(chan error, 1)
	go func() {
		_, err := h.b.Open(context.Background(), openReq(agent, "u1"))
		openErr <- err
	}()
	select {
	case <-dialed:
	case <-time.After(2 * time.Second):
		t.Fatal("agent did not connect")
	}
	// CloseAgent runs while HandleStream is blocked inside recvFirst.
	h.b.CloseAgent(agent)
	select {
	case err := <-openErr:
		if !errors.Is(err, ErrAgentGone) {
			t.Fatalf("Open err = %v, want ErrAgentGone", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Open did not fail after CloseAgent")
	}
	close(release)
	select {
	case err := <-agentErr:
		if err == nil || (status.Code(err) != codes.Aborted && status.Code(err) != codes.PermissionDenied && status.Code(err) != codes.DeadlineExceeded) {
			t.Fatalf("agent stream err = %v, want rejection", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("agent stream did not terminate")
	}
	waitCounts(t, h.b, 0, 0)
}

func TestHandleStreamReidentifiesAfterHello(t *testing.T) {
	agent := uuid.New()
	h := newHarness(t, testConfig())
	h.setOnline(agent)

	var mu sync.Mutex
	calls := 0
	h.b.identify = func(ctx context.Context) (uuid.UUID, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n > 1 {
			return uuid.Nil, errors.New("revoked")
		}
		return fakeIdentify(ctx)
	}

	agentErr := make(chan error, 1)
	h.setOnOpen(func(id uuid.UUID, o *agentv1.OpenStream) {
		cs := h.dial(context.Background(), id)
		_ = cs.Send(hello(o))
		_, err := cs.Recv()
		agentErr <- err
	})
	_, err := h.b.Open(context.Background(), openReq(agent, "u1"))
	if !errors.Is(err, ErrOpenTimeout) {
		t.Fatalf("Open err = %v, want ErrOpenTimeout", err)
	}
	select {
	case err := <-agentErr:
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("agent stream err = %v, want PermissionDenied", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("agent stream did not terminate")
	}
	waitCounts(t, h.b, 0, 0)
}

func TestCloseAgentConcurrentWithHandleStream(t *testing.T) {
	h := newHarness(t, testConfig())
	for range 50 {
		agent := uuid.New()
		h.setOnline(agent)
		h.setOnOpen(autoAgent(h))
		var wg sync.WaitGroup
		wg.Add(2)
		var opened *Stream
		go func() {
			defer wg.Done()
			s, err := h.b.Open(context.Background(), openReq(agent, "u1"))
			if err == nil {
				opened = s
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(time.Millisecond)
			h.b.CloseAgent(agent)
		}()
		wg.Wait()
		if opened != nil {
			h.b.CloseAgent(agent)
			select {
			case <-opened.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("stream remained open after CloseAgent")
			}
		}
		waitCounts(t, h.b, 0, 0)
	}
}

