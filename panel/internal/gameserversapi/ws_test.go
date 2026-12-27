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
	mu      sync.Mutex
	e       []audit.Entry
	failFor string
	onWrite func(e audit.Entry)
}

func (m *memAudit) Write(_ context.Context, e audit.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failFor != "" && e.Action == m.failFor {
		return errors.New("audit down")
	}
	if m.onWrite != nil {
		m.onWrite(e)
	}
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
	mu     sync.Mutex
	st     *fakeStream
	claims ConsoleClaims
}

func (o *fakeOpener) Open(_ context.Context, c ConsoleClaims, _ string) (terminal.AgentStream, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.claims = c
	if o.st == nil {
		return newFakeStream(), nil
	}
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

func TestConsoleWebSocketSecurity(t *testing.T) {
	t.Run("start audit failure fails closed before opening stream", func(t *testing.T) {
		user := uuid.New()
		p := auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}
		cfg := gameservers.DefaultConfig()
		tickets := NewTicketStore(cfg.Console)
		opener := &fakeOpener{st: newFakeStream()}
		al := &memAudit{failFor: "gameserver.console.start"}
		var h *WSHandler
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
		defer srv.Close()
		var err error
		h, err = NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: fakeSessions{p: p}, Opener: opener, Audit: al})
		if err != nil {
			t.Fatal(err)
		}
		tk, _, _ := tickets.Issue(ConsoleClaims{UserID: user, Username: "alice", Role: auth.RoleOperator, ServerID: uuid.New(),
			InstanceID: uuid.New(), InstanceName: "mc1", SessionHash: HashSession("sess"), ClientIP: "127.0.0.1"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=sess"}}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+tk, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		_, _, err = c.Read(ctx)
		if websocket.CloseStatus(err) != websocket.StatusInternalError {
			t.Fatalf("close = %v, want %d", err, websocket.StatusInternalError)
		}
		if opener.claims.InstanceName != "" {
			t.Fatal("console opener called despite failed start audit")
		}
		h.Wait()
	})

	t.Run("input audit failure fails closed before forwarding command", func(t *testing.T) {
		user := uuid.New()
		p := auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}
		cfg := gameservers.DefaultConfig()
		tickets := NewTicketStore(cfg.Console)
		opener := &fakeOpener{st: newFakeStream()}
		al := &memAudit{failFor: "gameserver.console.input"}
		var h *WSHandler
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
		defer srv.Close()
		var err error
		h, err = NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: fakeSessions{p: p}, Opener: opener, Audit: al})
		if err != nil {
			t.Fatal(err)
		}
		tk, _, _ := tickets.Issue(ConsoleClaims{UserID: user, Username: "alice", Role: auth.RoleOperator, ServerID: uuid.New(),
			InstanceID: uuid.New(), InstanceName: "mc1", SessionHash: HashSession("sess"), ClientIP: "127.0.0.1"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=sess"}}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+tk, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		if _, _, err := c.Read(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"input","data":"stop"}`)); err != nil {
			t.Fatal(err)
		}
		_, _, err = c.Read(ctx)
		if websocket.CloseStatus(err) != websocket.StatusInternalError {
			t.Fatalf("close = %v, want %d", err, websocket.StatusInternalError)
		}
		h.Wait()
		select {
		case got := <-opener.st.sent:
			t.Fatalf("command %q forwarded despite failed audit", got)
		default:
		}
	})

	t.Run("active stream cap enforced", func(t *testing.T) {
		user := uuid.New()
		p := auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}
		cfg := gameservers.DefaultConfig()
		tickets := NewTicketStore(cfg.Console)
		opener := &fakeOpener{st: newFakeStream()}
		var h *WSHandler
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
		defer srv.Close()
		var err error
		h, err = NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: fakeSessions{p: p}, Opener: opener, Audit: &memAudit{}, MaxActive: 1})
		if err != nil {
			t.Fatal(err)
		}
		issue := func() string {
			tk, _, err := tickets.Issue(ConsoleClaims{UserID: user, Username: "alice", Role: auth.RoleOperator, ServerID: uuid.New(),
				InstanceID: uuid.New(), InstanceName: "mc1", SessionHash: HashSession("sess"), ClientIP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			return tk
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=sess"}}
		c1, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("second dial = %v %v, want 429", resp, err)
		}
		_ = c1.Close(websocket.StatusNormalClosure, "")
		h.Wait()
	})

	t.Run("shutdown closes active and rejects new without WaitGroup race", func(t *testing.T) {
		user := uuid.New()
		p := auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}
		cfg := gameservers.DefaultConfig()
		cfg.Console.MaxTickets = 100
		cfg.Console.MaxTicketsPerUser = 100
		tickets := NewTicketStore(cfg.Console)
		var h *WSHandler
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
		defer srv.Close()
		var err error
		h, err = NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: fakeSessions{p: p},
			Opener: &fakeOpener{}, Audit: &memAudit{}, MaxActive: 10})
		if err != nil {
			t.Fatal(err)
		}
		issue := func() string {
			tk, _, err := tickets.Issue(ConsoleClaims{UserID: user, Username: "alice", Role: auth.RoleOperator, ServerID: uuid.New(),
				InstanceID: uuid.New(), InstanceName: "mc1", SessionHash: HashSession("sess"), ClientIP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			return tk
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=sess"}}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		_, _, _ = c.Read(ctx)
		readErr := make(chan error, 1)
		go func() {
			for {
				if _, _, err := c.Read(ctx); err != nil {
					readErr <- err
					return
				}
			}
		}()
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cc, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
				if err == nil {
					_ = cc.Close(websocket.StatusNormalClosure, "")
				}
			}()
		}
		time.Sleep(5 * time.Millisecond)
		if err := h.Shutdown(ctx); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		wg.Wait()
		if err := <-readErr; websocket.CloseStatus(err) != closeShutdown {
			t.Fatalf("active console close = %v, want %d", err, closeShutdown)
		}
		_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("dial after shutdown = %v %v, want 503", resp, err)
		}
	})

	t.Run("audit strips NUL bytes", func(t *testing.T) {
		user := uuid.New()
		p := auth.Principal{UserID: user, Username: "al\x00ice", Role: auth.RoleOperator, MFA: true}
		cfg := gameservers.DefaultConfig()
		tickets := NewTicketStore(cfg.Console)
		al := &memAudit{}
		var h *WSHandler
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
		defer srv.Close()
		var err error
		h, err = NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: fakeSessions{p: p},
			Opener: &fakeOpener{st: newFakeStream()}, Audit: al})
		if err != nil {
			t.Fatal(err)
		}
		tk, _, _ := tickets.Issue(ConsoleClaims{UserID: user, Username: "al\x00ice", Role: auth.RoleOperator, ServerID: uuid.New(),
			InstanceID: uuid.New(), InstanceName: "mc\x001", SessionHash: HashSession("sess"), ClientIP: "127.0.0.1"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=sess"}}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+ConsolePath+"?ticket="+tk, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		_, _, _ = c.Read(ctx)
		_ = c.Close(websocket.StatusNormalClosure, "")
		h.Wait()
		al.mu.Lock()
		defer al.mu.Unlock()
		if len(al.e) == 0 || strings.ContainsRune(al.e[0].Actor, 0) || strings.ContainsRune(al.e[0].Details["name"].(string), 0) {
			t.Fatalf("NUL byte leaked to audit: %+v", al.e)
		}
	})
}
