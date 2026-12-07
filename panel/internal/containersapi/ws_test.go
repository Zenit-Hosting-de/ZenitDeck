package containersapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
		{name: "logs max duration with blocked reader", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: LogsPath, role: auth.RoleReadonly,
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
		{name: "logs", kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, path: LogsPath, role: auth.RoleReadonly,
			run: func(t *testing.T, ctx context.Context, c *websocket.Conn) {
				_, b, err := c.Read(ctx)
				if err != nil || string(b) != "log line\n" {
					t.Fatalf("read %q %v", b, err)
				}
			}},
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
