package gameserversapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeSessions struct{ p auth.Principal }

func (f fakeSessions) Authenticate(_ context.Context, token string) (auth.Principal, error) {
	if token != "sess" {
		return auth.Principal{}, errors.New("no session")
	}
	return f.p, nil
}
func (f fakeSessions) Revalidate(ctx context.Context, token string) (auth.Principal, error) {
	return f.Authenticate(ctx, token)
}

type memAudit struct {
	mu sync.Mutex
	e  []audit.Entry
}

func (m *memAudit) Write(_ context.Context, e audit.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.e = append(m.e, e)
	return nil
}

func (m *memAudit) actions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, e := range m.e {
		out = append(out, e.Action+"/"+e.Result)
	}
	return out
}

// fakeStream echoes input lines back as output.
type fakeStream struct {
	in     chan *agentv1.StreamFrame
	once   sync.Once
	closed chan struct{}
	sent   chan string
}

func newFakeStream() *fakeStream {
	s := &fakeStream{in: make(chan *agentv1.StreamFrame, 8), closed: make(chan struct{}), sent: make(chan string, 8)}
	s.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("[Server] started\n")}}}
	return s
}

func (s *fakeStream) Send(f *agentv1.StreamFrame) error {
	if d := f.GetData(); d != nil {
		s.sent <- string(d.GetData())
		s.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("> " + string(d.GetData()))}}}
	}
	return nil
}

func (s *fakeStream) Recv() (*agentv1.StreamFrame, error) {
	select {
	case f := <-s.in:
		return f, nil
	case <-s.closed:
		return nil, errors.New("closed")
	}
}

func (s *fakeStream) Close() { s.once.Do(func() { close(s.closed) }) }

type fakeOpener struct {
	st     *fakeStream
	claims ConsoleClaims
}

func (o *fakeOpener) Open(_ context.Context, c ConsoleClaims, _ string) (terminal.AgentStream, error) {
	o.claims = c
	return o.st, nil
}

func TestConsoleWebSocket(t *testing.T) {
	user := uuid.New()
	p := auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}
	cfg := gameservers.DefaultConfig()
	tickets := NewTicketStore(cfg.Console)
	opener := &fakeOpener{st: newFakeStream()}
	al := &memAudit{}

	var h *WSHandler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	var err error
	h, err = NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: fakeSessions{p: p}, Opener: opener, Audit: al})
	if err != nil {
		t.Fatal(err)
	}
	issue := func() string {
		tk, _, err := tickets.Issue(ConsoleClaims{UserID: user, Username: "alice", Role: auth.RoleOperator, ServerID: uuid.New(),
			InstanceID: uuid.New(), InstanceName: "mc1", TailLines: 10, SessionHash: HashSession("sess"), ClientIP: "127.0.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + ConsolePath

	rejectTests := []struct {
		name   string
		origin string
		cookie string
		ticket string
		status int
	}{
		{"foreign origin", "https://evil.example", "sess", issue(), http.StatusForbidden},
		{"no session", srv.URL, "", issue(), http.StatusUnauthorized},
		{"bad ticket", srv.URL, "sess", "zdgt_nope", http.StatusForbidden},
	}
	for _, tc := range rejectTests {
		hdr := http.Header{"Origin": {tc.origin}}
		if tc.cookie != "" {
			hdr.Set("Cookie", auth.SessionCookie+"="+tc.cookie)
		}
		_, resp, err := websocket.Dial(context.Background(), wsURL+"?ticket="+tc.ticket, &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != tc.status {
			t.Fatalf("%s: %v %v", tc.name, resp, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=sess"}}
	c, _, err := websocket.Dial(ctx, wsURL+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	read := func() string {
		typ, b, err := c.Read(ctx)
		if err != nil || typ != websocket.MessageBinary {
			t.Fatalf("read %v %v", typ, err)
		}
		return string(b)
	}
	if got := read(); got != "[Server] started\n" {
		t.Fatalf("output %q", got)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"input","data":"list"}`)); err != nil {
		t.Fatal(err)
	}
	if got := <-opener.st.sent; got != "list\n" {
		t.Fatalf("forwarded %q", got)
	}
	if got := read(); got != "> list\n" {
		t.Fatalf("echo %q", got)
	}
	if opener.claims.InstanceName != "mc1" || opener.claims.TailLines != 10 {
		t.Fatalf("claims %+v", opener.claims)
	}
	// Protocol violation (raw binary input) closes the console.
	if err := c.Write(ctx, websocket.MessageBinary, []byte("stop\n")); err != nil {
		t.Fatal(err)
	}
	_, _, err = c.Read(ctx)
	if websocket.CloseStatus(err) != closeProtocol {
		t.Fatalf("close %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.Active() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	got := strings.Join(al.actions(), ",")
	for _, want := range []string{"gameserver.console.start/denied", "gameserver.console.start/ok", "gameserver.console.input/ok", "gameserver.console.end/ok"} {
		if !strings.Contains(got, want) {
			t.Errorf("audit %s missing in %s", want, got)
		}
	}
}

// The console end reasons reach the browser as close codes while the reader
// goroutine is blocked in Read (canceling the read context would drop the
// connection with 1006 instead).
func TestConsoleWebSocketCloseCodes(t *testing.T) {
	tests := []struct {
		name string
		cfg  func(*gameservers.Config)
		act  func(st *fakeStream)
		want websocket.StatusCode
	}{
		{"idle timeout", func(c *gameservers.Config) { c.Console.IdleTimeout.Duration = 200 * time.Millisecond }, nil, closeIdle},
		{"max duration", func(c *gameservers.Config) {
			// Checked before the idle timeout on the first tick.
			c.Console.MaxDuration.Duration = 100 * time.Millisecond
			c.Console.IdleTimeout.Duration = 200 * time.Millisecond
		}, nil, closeMax},
		{"server stopped", nil, func(st *fakeStream) {
			st.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{}}}
		}, websocket.StatusNormalClosure},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			user := uuid.New()
			p := auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}
			cfg := gameservers.DefaultConfig()
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			tickets := NewTicketStore(cfg.Console)
			opener := &fakeOpener{st: newFakeStream()}
			var h *WSHandler
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
			defer srv.Close()
			var err error
			h, err = NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: fakeSessions{p: p}, Opener: opener, Audit: &memAudit{}})
			if err != nil {
				t.Fatal(err)
			}
			tk, _, err := tickets.Issue(ConsoleClaims{UserID: user, Username: "alice", Role: auth.RoleOperator, ServerID: uuid.New(),
				InstanceID: uuid.New(), InstanceName: "mc1", SessionHash: HashSession("sess"), ClientIP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=sess"}}
			c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+tk, &websocket.DialOptions{HTTPHeader: hdr})
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			if _, _, err := c.Read(ctx); err != nil { // "[Server] started"
				t.Fatal(err)
			}
			if tc.act != nil {
				tc.act(opener.st)
			}
			for {
				_, _, err := c.Read(ctx)
				if err == nil {
					continue // exit message
				}
				if got := websocket.CloseStatus(err); got != tc.want {
					t.Fatalf("close %v (%d), want %d", err, got, tc.want)
				}
				break
			}
			h.Wait()
		})
	}
}
