package containersapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

type fakeAuth struct{ p auth.Principal }

func (f fakeAuth) Authenticate(_ context.Context, token string) (auth.Principal, error) {
	if token != "tok" {
		return auth.Principal{}, errors.New("no")
	}
	return f.p, nil
}
func (f fakeAuth) Revalidate(ctx context.Context, token string) (auth.Principal, error) {
	return f.Authenticate(ctx, token)
}

// echoStream echoes data frames and ends with exit code 7 on "exit".
type echoStream struct {
	in     chan *agentv1.StreamFrame
	closed chan struct{}
}

func (s *echoStream) Send(f *agentv1.StreamFrame) error {
	if d := f.GetData(); d != nil {
		if string(d.GetData()) == "exit" {
			s.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{ExitCode: 7}}}
		} else {
			s.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: append([]byte("echo:"), d.GetData()...)}}}
		}
	}
	return nil
}

func (s *echoStream) Recv() (*agentv1.StreamFrame, error) {
	select {
	case f := <-s.in:
		return f, nil
	case <-s.closed:
		return nil, errors.New("closed")
	}
}

func (s *echoStream) Close() {
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
}

type fakeOpener struct {
	claims chan StreamClaims
	err    error
}

func (o *fakeOpener) Open(_ context.Context, c StreamClaims, _ string) (terminal.AgentStream, error) {
	o.claims <- c
	if o.err != nil {
		return nil, o.err
	}
	st := &echoStream{in: make(chan *agentv1.StreamFrame, 10), closed: make(chan struct{})}
	if c.Kind == apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS {
		st.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("log line\n")}}}
	}
	return st, nil
}

func TestWSHandler(t *testing.T) {
	user := uuid.New()
	tests := []struct {
		name      string
		kind      apiv1.ContainerStreamKind
		path      string
		role      auth.Role
		openErr   error
		badOrigin bool
		wantHTTP  int
		cfg       func(*containers.Config)
		run       func(t *testing.T, ctx context.Context, c *websocket.Conn)
	}{
		{name: "exec echo and exit", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC, path: ExecPath, role: auth.RoleAdmin,
			run: func(t *testing.T, ctx context.Context, c *websocket.Conn) {
				if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":100,"rows":40}`)); err != nil {
					t.Fatal(err)
				}
				if err := c.Write(ctx, websocket.MessageBinary, []byte("ls")); err != nil {
					t.Fatal(err)
				}
				_, b, err := c.Read(ctx)
				if err != nil || string(b) != "echo:ls" {
					t.Fatalf("read %q %v", b, err)
				}
				_ = c.Write(ctx, websocket.MessageBinary, []byte("exit"))
				_, b, err = c.Read(ctx)
				var m wsMessage
				if err != nil || json.Unmarshal(b, &m) != nil || m.Type != "exit" || m.Code != 7 {
					t.Fatalf("exit message %q %v", b, err)
				}
				// The end is a clean close, not a dropped connection (1006).
				if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
					t.Fatalf("close after exit: %v", err)
				}
			}},
		{name: "exec idle timeout with blocked reader", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC, path: ExecPath, role: auth.RoleAdmin,
			cfg: func(c *containers.Config) { c.Streams.IdleTimeout.Duration = 200 * time.Millisecond },
			run: func(t *testing.T, ctx context.Context, c *websocket.Conn) {
				_, _, err := c.Read(ctx)
				if websocket.CloseStatus(err) != closeIdle {
					t.Fatalf("close %v, want %d", err, closeIdle)
				}
			}},
		{name: "logs max duration with blocked reader", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: LogsPath, role: auth.RoleOperator,
			cfg: func(c *containers.Config) {
				c.Streams.MaxDuration.Duration = 300 * time.Millisecond
				c.Streams.IdleTimeout.Duration = 100 * time.Millisecond
			},
			run: func(t *testing.T, ctx context.Context, c *websocket.Conn) {
				if _, b, err := c.Read(ctx); err != nil || string(b) != "log line\n" {
					t.Fatalf("read %q %v", b, err)
				}
				_, _, err := c.Read(ctx)
				if websocket.CloseStatus(err) != closeMax {
					t.Fatalf("close %v, want %d", err, closeMax)
				}
			}},
		{name: "logs", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: LogsPath, role: auth.RoleOperator,
			run: func(t *testing.T, ctx context.Context, c *websocket.Conn) {
				_, b, err := c.Read(ctx)
				if err != nil || string(b) != "log line\n" {
					t.Fatalf("read %q %v", b, err)
				}
			}},
		{name: "logs readonly denied", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: LogsPath, role: auth.RoleReadonly, wantHTTP: http.StatusForbidden},
		{name: "ticket for other path", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: ExecPath, role: auth.RoleAdmin, wantHTTP: http.StatusForbidden},
		{name: "exec role lost", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC, path: ExecPath, role: auth.RoleOperator, wantHTTP: http.StatusForbidden},
		{name: "cross origin", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: LogsPath, role: auth.RoleAdmin, badOrigin: true, wantHTTP: http.StatusForbidden},
		{name: "open fails", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: LogsPath, role: auth.RoleAdmin, openErr: errors.New("agent offline"),
			run: func(t *testing.T, ctx context.Context, c *websocket.Conn) {
				_, _, err := c.Read(ctx)
				if websocket.CloseStatus(err) != closeOpenFailed {
					t.Fatalf("close %v", err)
				}
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := containers.DefaultConfig()
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			tickets := NewTicketStore(30*time.Second, 10, 10)
			al := &memAudit{}
			op := &fakeOpener{claims: make(chan StreamClaims, 1), err: tc.openErr}
			var srv *httptest.Server
			mux := http.NewServeMux()
			srv = httptest.NewServer(mux)
			defer srv.Close()
			h, err := NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets,
				Auth: fakeAuth{p: auth.Principal{UserID: user, Username: "alice", Role: tc.role, MFA: true}}, Opener: op, Audit: al, Log: quietLog()})
			if err != nil {
				t.Fatal(err)
			}
			mux.Handle(LogsPath, h)
			mux.Handle(ExecPath, h)
			ticket, _, err := tickets.Issue(StreamClaims{Kind: tc.kind, UserID: user, Username: "alice", ServerID: uuid.New(), ContainerID: "web",
				Command: []string{"/bin/sh"}, SessionHash: HashSession("tok"), ClientIP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			origin := srv.URL
			if tc.badOrigin {
				origin = "https://evil.example"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			hdr := http.Header{"Origin": {origin}, "Cookie": {auth.SessionCookie + "=tok"}}
			c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+tc.path+"?ticket="+ticket, &websocket.DialOptions{HTTPHeader: hdr})
			if tc.wantHTTP != 0 {
				if err == nil || resp == nil || resp.StatusCode != tc.wantHTTP {
					t.Fatalf("dial: %v %v", resp, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			tc.run(t, ctx, c)
			_ = c.Close(websocket.StatusNormalClosure, "")
			// Start and end are audited.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && h.Active() > 0 {
				time.Sleep(10 * time.Millisecond)
			}
			h.Wait()
			al.mu.Lock()
			defer al.mu.Unlock()
			if len(al.entries) == 0 || al.entries[0].Action != "container.stream.start" {
				t.Fatalf("audit %+v", al.entries)
			}
			if tc.openErr == nil && al.entries[len(al.entries)-1].Action != "container.stream.end" {
				t.Fatalf("audit %+v", al.entries)
			}
		})
	}
}

type downgradeAuth struct {
	authRole  auth.Role
	revalRole atomic.Int32
	userID    uuid.UUID
	username  string
}

func (a *downgradeAuth) Authenticate(_ context.Context, token string) (auth.Principal, error) {
	if token != "tok" {
		return auth.Principal{}, errors.New("no")
	}
	return auth.Principal{UserID: a.userID, Username: a.username, Role: a.authRole, MFA: true}, nil
}

func (a *downgradeAuth) Revalidate(_ context.Context, token string) (auth.Principal, error) {
	if token != "tok" {
		return auth.Principal{}, errors.New("no")
	}
	return auth.Principal{UserID: a.userID, Username: a.username, Role: auth.Role(a.revalRole.Load()), MFA: true}, nil
}

func TestWSHandlerSecurity(t *testing.T) {
	t.Run("logs role downgraded on revalidate", func(t *testing.T) {
		user := uuid.New()
		da := &downgradeAuth{authRole: auth.RoleOperator, userID: user, username: "alice"}
		da.revalRole.Store(int32(auth.RoleReadonly))
		cfg := containers.DefaultConfig()
		cfg.Streams.IdleTimeout.Duration = 50 * time.Millisecond
		tickets := NewTicketStore(30*time.Second, 10, 10)
		op := &fakeOpener{claims: make(chan StreamClaims, 1)}
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		defer srv.Close()
		h, err := NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets, Auth: da, Opener: op,
			Audit: &memAudit{}, Log: quietLog(), RecheckInterval: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		mux.Handle(LogsPath, h)
		ticket, _, err := tickets.Issue(StreamClaims{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, UserID: user,
			Username: "alice", ServerID: uuid.New(), ContainerID: "web", SessionHash: HashSession("tok"), ClientIP: "127.0.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=tok"}}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+ticket, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		_, _, _ = c.Read(ctx) // initial log line
		_, _, err = c.Read(ctx)
		if websocket.CloseStatus(err) != closeSession {
			t.Fatalf("close = %v, want %d", err, closeSession)
		}
		h.Wait()
	})

	t.Run("start audit failure fails closed before opening stream", func(t *testing.T) {
		user := uuid.New()
		cfg := containers.DefaultConfig()
		tickets := NewTicketStore(30*time.Second, 10, 10)
		al := &memAudit{fail: true}
		op := &fakeOpener{claims: make(chan StreamClaims, 1)}
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		defer srv.Close()
		h, err := NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets,
			Auth:   fakeAuth{p: auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}},
			Opener: op, Audit: al, Log: quietLog()})
		if err != nil {
			t.Fatal(err)
		}
		mux.Handle(LogsPath, h)
		ticket, _, _ := tickets.Issue(StreamClaims{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, UserID: user,
			Username: "alice", ServerID: uuid.New(), ContainerID: "web", SessionHash: HashSession("tok"), ClientIP: "127.0.0.1"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=tok"}}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+ticket, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		_, _, err = c.Read(ctx)
		if websocket.CloseStatus(err) != websocket.StatusInternalError {
			t.Fatalf("close = %v, want %d", err, websocket.StatusInternalError)
		}
		if len(op.claims) != 0 {
			t.Fatal("stream opener was called despite failed audit write")
		}
		h.Wait()
	})

	t.Run("active stream cap enforced", func(t *testing.T) {
		user := uuid.New()
		cfg := containers.DefaultConfig()
		tickets := NewTicketStore(30*time.Second, 10, 10)
		op := &fakeOpener{claims: make(chan StreamClaims, 2)}
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		defer srv.Close()
		h, err := NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets,
			Auth:   fakeAuth{p: auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}},
			Opener: op, Audit: &memAudit{}, Log: quietLog(), MaxActive: 1})
		if err != nil {
			t.Fatal(err)
		}
		mux.Handle(LogsPath, h)
		issue := func() string {
			tk, _, err := tickets.Issue(StreamClaims{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, UserID: user,
				Username: "alice", ServerID: uuid.New(), ContainerID: "web", SessionHash: HashSession("tok"), ClientIP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			return tk
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=tok"}}
		c1, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("second dial = %v %v, want 429", resp, err)
		}
		_ = c1.Close(websocket.StatusNormalClosure, "")
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && h.Active() > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		c2, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatalf("third dial after close failed: %v", err)
		}
		_ = c2.Close(websocket.StatusNormalClosure, "")
		h.Wait()
	})

	t.Run("shutdown closes active and rejects new without WaitGroup race", func(t *testing.T) {
		user := uuid.New()
		cfg := containers.DefaultConfig()
		tickets := NewTicketStore(30*time.Second, 100, 100)
		op := &fakeOpener{claims: make(chan StreamClaims, 100)}
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		defer srv.Close()
		h, err := NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets,
			Auth:   fakeAuth{p: auth.Principal{UserID: user, Username: "alice", Role: auth.RoleOperator, MFA: true}},
			Opener: op, Audit: &memAudit{}, Log: quietLog(), MaxActive: 10})
		if err != nil {
			t.Fatal(err)
		}
		mux.Handle(LogsPath, h)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=tok"}}
		issue := func() string {
			tk, _, err := tickets.Issue(StreamClaims{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, UserID: user,
				Username: "alice", ServerID: uuid.New(), ContainerID: "web", SessionHash: HashSession("tok"), ClientIP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			return tk
		}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		_, _, _ = c.Read(ctx) // ensure stream is active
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
				cc, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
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
			t.Fatalf("active stream close = %v, want %d", err, closeShutdown)
		}
		_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+issue(), &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("dial after shutdown = %v %v, want 503", resp, err)
		}
	})

	t.Run("audit strips NUL bytes", func(t *testing.T) {
		user := uuid.New()
		cfg := containers.DefaultConfig()
		tickets := NewTicketStore(30*time.Second, 10, 10)
		al := &memAudit{}
		op := &fakeOpener{claims: make(chan StreamClaims, 1)}
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		defer srv.Close()
		h, err := NewWSHandler(WSOptions{Config: cfg, PublicURL: srv.URL, Tickets: tickets,
			Auth:   fakeAuth{p: auth.Principal{UserID: user, Username: "al\x00ice", Role: auth.RoleOperator, MFA: true}},
			Opener: op, Audit: al, Log: quietLog()})
		if err != nil {
			t.Fatal(err)
		}
		mux.Handle(LogsPath, h)
		ticket, _, _ := tickets.Issue(StreamClaims{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, UserID: user,
			Username: "al\x00ice", ServerID: uuid.New(), ContainerID: "web\x001", SessionHash: HashSession("tok"), ClientIP: "127.0.0.1"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hdr := http.Header{"Origin": {srv.URL}, "Cookie": {auth.SessionCookie + "=tok"}}
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+LogsPath+"?ticket="+ticket, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		_, _, _ = c.Read(ctx)
		_ = c.Close(websocket.StatusNormalClosure, "")
		h.Wait()
		al.mu.Lock()
		defer al.mu.Unlock()
		if len(al.entries) == 0 || strings.ContainsRune(al.entries[0].Actor, 0) || strings.ContainsRune(al.entries[0].Details["container"].(string), 0) {
			t.Fatalf("NUL byte leaked to audit: %+v", al.entries)
		}
	})
}
