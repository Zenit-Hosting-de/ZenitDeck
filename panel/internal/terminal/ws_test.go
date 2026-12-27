package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const testOrigin = "https://deck.example.test"

// fakeAuth maps session tokens to principals; tests change it while a
// terminal runs to simulate logout, lock or role changes.
type fakeAuth struct {
	mu       sync.Mutex
	sessions map[string]auth.Principal
	touched  int // Authenticate calls (activity recorded)
	checked  int // Revalidate calls
}

func (f *fakeAuth) lookup(token string, touch bool) (auth.Principal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if touch {
		f.touched++
	} else {
		f.checked++
	}
	p, ok := f.sessions[token]
	if !ok {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	return p, nil
}

func (f *fakeAuth) Authenticate(_ context.Context, token string) (auth.Principal, error) {
	return f.lookup(token, true)
}

func (f *fakeAuth) Revalidate(_ context.Context, token string) (auth.Principal, error) {
	return f.lookup(token, false)
}

func (f *fakeAuth) set(token string, p *auth.Principal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p == nil {
		delete(f.sessions, token)
		return
	}
	f.sessions[token] = *p
}

func (f *fakeAuth) counts() (touched, checked int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.touched, f.checked
}

type wsEnv struct {
	t       *testing.T
	srv     *httptest.Server
	h       *WSHandler
	tickets *TicketStore
	store   *memStore
	audit   *memAudit
	opener  *fakeOpener
	stream  *fakeStream
	admin   auth.Principal
	server  uuid.UUID
	auth    *fakeAuth
	metrics *telemetry.Metrics
}

func newWSEnv(t *testing.T, mutate func(*Config)) *wsEnv {
	t.Helper()
	return newWSEnvRecheck(t, mutate, 0)
}

func newWSEnvRecheck(t *testing.T, mutate func(*Config), recheck time.Duration) *wsEnv {
	t.Helper()
	cfg := DefaultConfig()
	cfg.PingInterval = Duration{}
	if mutate != nil {
		mutate(&cfg)
	}
	e := &wsEnv{
		t: t, tickets: NewTicketStore(cfg.TicketTTL.Duration, 10, 5), store: newMemStore(), audit: &memAudit{},
		stream: newFakeStream(), server: uuid.New(), metrics: telemetry.New(),
		admin: auth.Principal{UserID: uuid.New(), Username: "alice", Role: auth.RoleAdmin, MFA: true, MFAAt: time.Now()},
	}
	e.opener = &fakeOpener{stream: e.stream}
	operator := auth.Principal{UserID: uuid.New(), Username: "bob", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()}
	pending := auth.Principal{UserID: uuid.New(), Username: "carol", Role: auth.RoleAdmin}
	e.auth = &fakeAuth{sessions: map[string]auth.Principal{
		"admin-session": e.admin, "operator-session": operator, "pending-session": pending,
	}}
	var err error
	e.h, err = NewWSHandler(WSOptions{
		Config: cfg, PublicURL: testOrigin, Tickets: e.tickets, Auth: e.auth,
		Opener: e.opener, Store: e.store, Sealer: testSealer(t), Audit: e.audit,
		RecheckInterval: recheck, Metrics: e.metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+WebSocketPath, e.h)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		e.stream.Close()
		_ = e.h.Shutdown(context.Background())
		e.srv.Close()
	})
	return e
}

func (e *wsEnv) issue(p auth.Principal, session, ip string) string {
	e.t.Helper()
	ticket, _, err := e.tickets.Issue(TicketClaims{
		UserID: p.UserID, Username: p.Username, ServerID: e.server, ServerName: "web1", Cols: 100, Rows: 30,
		LoginUser: "deploy", SessionHash: HashSession(session), ClientIP: ip,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return ticket
}

func (e *wsEnv) dial(ticket, session, origin string) (*websocket.Conn, *http.Response, error) {
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	if session != "" {
		h.Set("Cookie", auth.SessionCookie+"="+session)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(e.srv.URL, "http") + WebSocketPath + "?ticket=" + ticket
	return websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
}

func readMsg(t *testing.T, c *websocket.Conn) (websocket.MessageType, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return typ, b
}

func readControl(t *testing.T, c *websocket.Conn) controlMessage {
	t.Helper()
	typ, b := readMsg(t, c)
	if typ != websocket.MessageText {
		t.Fatalf("expected control message, got binary %q", b)
	}
	var m controlMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func agentFrame(t *testing.T, s *fakeStream) *agentv1.StreamFrame {
	t.Helper()
	select {
	case f := <-s.toAgent:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("no frame to agent")
	}
	return nil
}

func waitEnded(t *testing.T, st *memStore) Session {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		for _, s := range st.sessions {
			if s.EndedAt != nil {
				st.mu.Unlock()
				return s
			}
		}
		st.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("session did not end")
	return Session{}
}

func waitAudit(t *testing.T, a *memAudit, action string) audit.Entry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if es := a.find(action); len(es) > 0 {
			return es[len(es)-1]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no audit entry %s", action)
	return audit.Entry{}
}

func TestWSSessionLifecycle(t *testing.T) {
	e := newWSEnv(t, nil)
	c, _, err := e.dial(e.issue(e.admin, "admin-session", "127.0.0.1"), "admin-session", testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()

	ready := readControl(t, c)
	if ready.Type != "ready" || ready.SessionID == "" {
		t.Fatalf("ready = %+v", ready)
	}
	if p := e.opener.params[0]; p.ServerID != e.server || p.LoginUser != "deploy" || p.Cols != 100 || p.Rows != 30 || p.Username != "alice" || p.Term != "xterm-256color" {
		t.Fatalf("open params = %+v", p)
	}
	start := waitAudit(t, e.audit, "terminal.session.start")
	if start.Result != audit.ResultOK || start.Actor != "alice" || start.IP != "127.0.0.1" || start.TargetID != e.server.String() || start.Details["login_user"] != "deploy" {
		t.Fatalf("start audit = %+v", start)
	}

	ctx := context.Background()
	// Binary input.
	if err := c.Write(ctx, websocket.MessageBinary, []byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	if f := agentFrame(t, e.stream); string(f.GetData().GetData()) != "ls\r" {
		t.Fatalf("frame = %v", f)
	}
	// Text input control message.
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"input","data":"pwd\r"}`)); err != nil {
		t.Fatal(err)
	}
	if f := agentFrame(t, e.stream); string(f.GetData().GetData()) != "pwd\r" {
		t.Fatalf("frame = %v", f)
	}
	// Resize.
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":132,"rows":43}`)); err != nil {
		t.Fatal(err)
	}
	if f := agentFrame(t, e.stream); f.GetResize().GetCols() != 132 || f.GetResize().GetRows() != 43 {
		t.Fatalf("frame = %v", f)
	}
	// Output.
	e.stream.fromAgent <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte("a.txt\r\n")}}}
	if typ, b := readMsg(t, c); typ != websocket.MessageBinary || string(b) != "a.txt\r\n" {
		t.Fatalf("output = %v %q", typ, b)
	}
	// Shell exits.
	e.stream.fromAgent <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{ExitCode: 3}}}
	exit := readControl(t, c)
	if exit.Type != "exit" || exit.Code == nil || *exit.Code != 3 {
		t.Fatalf("exit = %+v", exit)
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, _, err := c.Read(rctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("close = %v", err)
	}

	s := waitEnded(t, e.store)
	if s.ExitCode == nil || *s.ExitCode != 3 || s.EndReason != ReasonExit || s.InputBytes != 7 || s.OutputBytes != 7 || s.ServerName != "web1" {
		t.Fatalf("session = %+v", s)
	}
	end := waitAudit(t, e.audit, "terminal.session.end")
	if end.Result != audit.ResultOK || end.Details["exit_code"] != int32(3) || end.Details["output_bytes"] != int64(7) || end.Details["reason"] != ReasonExit {
		t.Fatalf("end audit = %+v", end)
	}
	if _, ok := end.Details["duration_seconds"]; !ok {
		t.Fatal("no duration in end audit")
	}

	// The recording contains input, resize and output.
	var buf bytes.Buffer
	if err := ReadRecording(ctx, e.store, e.h.o.Sealer, s.ID, 0, func(b []byte) error { buf.Write(b); return nil }); err != nil {
		t.Fatal(err)
	}
	h, evs := parseCast(t, buf.Bytes())
	if h.Width != 100 || h.Height != 30 {
		t.Fatalf("header = %+v", h)
	}
	if joinStream(evs, EventInput) != "ls\rpwd\r" || joinStream(evs, EventOutput) != "a.txt\r\n" || joinStream(evs, EventResize) != "132x43" {
		t.Fatalf("events = %+v", evs)
	}
	if last := evs[len(evs)-1]; last.code != EventMarker || last.data != "session ended: exit" {
		t.Fatalf("last event = %+v", last)
	}
}

func TestWSRejected(t *testing.T) {
	tests := []struct {
		name       string
		session    string
		ticketFor  string // session the ticket is bound to ("" = no ticket)
		ticketIP   string
		origin     string
		reuse      bool
		wantStatus int
		wantAudit  bool
	}{
		{name: "wrong origin", session: "admin-session", ticketFor: "admin-session", ticketIP: "127.0.0.1", origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{name: "no origin", session: "admin-session", ticketFor: "admin-session", ticketIP: "127.0.0.1", wantStatus: http.StatusForbidden},
		{name: "no session cookie", ticketFor: "admin-session", ticketIP: "127.0.0.1", origin: testOrigin, wantStatus: http.StatusUnauthorized},
		{name: "second factor pending", session: "pending-session", ticketFor: "pending-session", ticketIP: "127.0.0.1", origin: testOrigin, wantStatus: http.StatusUnauthorized},
		{name: "no ticket", session: "admin-session", origin: testOrigin, wantStatus: http.StatusForbidden, wantAudit: true},
		{name: "ticket of other session", session: "admin-session", ticketFor: "stolen-session", ticketIP: "127.0.0.1", origin: testOrigin, wantStatus: http.StatusForbidden, wantAudit: true},
		{name: "wrong client ip", session: "admin-session", ticketFor: "admin-session", ticketIP: "192.0.2.50", origin: testOrigin, wantStatus: http.StatusForbidden, wantAudit: true},
		{name: "reused ticket", session: "admin-session", ticketFor: "admin-session", ticketIP: "127.0.0.1", origin: testOrigin, reuse: true, wantStatus: http.StatusForbidden, wantAudit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newWSEnv(t, nil)
			ticket := ""
			if tt.ticketFor != "" {
				ticket = e.issue(e.admin, tt.ticketFor, tt.ticketIP)
			}
			if tt.reuse {
				c, _, err := e.dial(ticket, tt.session, tt.origin)
				if err != nil {
					t.Fatalf("first use: %v", err)
				}
				readControl(t, c)
				_ = c.Close(websocket.StatusNormalClosure, "")
				waitEnded(t, e.store)
			}
			_, resp, err := e.dial(ticket, tt.session, tt.origin)
			if err == nil {
				t.Fatal("connection accepted")
			}
			if resp == nil || resp.StatusCode != tt.wantStatus {
				t.Fatalf("resp = %v, want %d", resp, tt.wantStatus)
			}
			denied := 0
			for _, a := range e.audit.find("terminal.session.start") {
				if a.Result == audit.ResultDenied {
					denied++
				}
			}
			if (denied > 0) != tt.wantAudit {
				t.Fatalf("denied audit entries = %d", denied)
			}
			if len(e.opener.params) > map[bool]int{true: 1, false: 0}[tt.reuse] {
				t.Fatal("agent stream opened for a rejected request")
			}
		})
	}
}

func TestWSRoleRecheck(t *testing.T) {
	// Ticket created while the min role allowed operators is presented to a
	// handler requiring admin (e.g. after a configuration change).
	e := newWSEnv(t, nil)
	op := auth.Principal{UserID: uuid.Nil}
	for _, p := range e.auth.sessions {
		if p.Role == auth.RoleOperator {
			op = p
		}
	}
	_, resp, err := e.dial(e.issue(op, "operator-session", "127.0.0.1"), "operator-session", testOrigin)
	if err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("operator accepted: %v %v", err, resp)
	}
}

func TestWSClientClose(t *testing.T) {
	e := newWSEnv(t, nil)
	c, _, err := e.dial(e.issue(e.admin, "admin-session", "127.0.0.1"), "admin-session", testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	readControl(t, c)
	_ = c.Close(websocket.StatusNormalClosure, "bye")
	// The agent is told to end the shell and the stream is closed.
	if f := agentFrame(t, e.stream); f.GetClose() == nil {
		t.Fatalf("frame = %v", f)
	}
	select {
	case <-e.stream.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("stream not closed")
	}
	if s := waitEnded(t, e.store); s.EndReason != ReasonClientClosed || s.ExitCode != nil {
		t.Fatalf("session = %+v", s)
	}
	if end := waitAudit(t, e.audit, "terminal.session.end"); end.Result != audit.ResultOK {
		t.Fatalf("end = %+v", end)
	}
}

func TestWSLimitsAndErrors(t *testing.T) {
	tests := []struct {
		name       string
		cfg        func(*Config)
		openErr    error
		act        func(e *wsEnv, c *websocket.Conn)
		wantReason string
		wantCode   websocket.StatusCode
		wantResult string
	}{
		{
			name:       "idle timeout",
			cfg:        func(c *Config) { c.IdleTimeout = Duration{Duration: 150 * time.Millisecond} },
			wantReason: ReasonIdleTimeout, wantCode: CloseIdleTimeout, wantResult: audit.ResultOK,
		},
		{
			name:       "agent rejects",
			openErr:    errors.Join(streams.ErrRejected, errors.New("policy: terminal disabled")),
			wantReason: ReasonOpenFailed, wantCode: CloseOpenFailed, wantResult: audit.ResultError,
		},
		{
			name: "invalid resize",
			act: func(_ *wsEnv, c *websocket.Conn) {
				_ = c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"resize","cols":0,"rows":5000}`))
			},
			wantReason: ReasonProtocolError, wantCode: CloseProtocolError, wantResult: audit.ResultError,
		},
		{
			name: "unknown control message",
			act: func(_ *wsEnv, c *websocket.Conn) {
				_ = c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"exec","data":"rm -rf /"}`))
			},
			wantReason: ReasonProtocolError, wantCode: CloseProtocolError, wantResult: audit.ResultError,
		},
		{
			name: "agent stream lost",
			act: func(e *wsEnv, _ *websocket.Conn) {
				close(e.stream.fromAgent)
			},
			wantReason: ReasonAgentClosed, wantCode: websocket.StatusNormalClosure, wantResult: audit.ResultOK,
		},
		{
			name: "panel shutdown",
			act: func(e *wsEnv, _ *websocket.Conn) {
				go func() { _ = e.h.Shutdown(context.Background()) }()
			},
			wantReason: ReasonShutdown, wantCode: CloseShutdown, wantResult: audit.ResultOK,
		},
		{
			name: "recording limit, end_session",
			cfg: func(c *Config) {
				c.MaxRecordingBytes = 1 << 20
				c.OnRecordingLimit = RecordingLimitEndSession
			},
			act:        func(e *wsEnv, _ *websocket.Conn) { floodOutput(e, 1<<20) },
			wantReason: ReasonRecordingLimit, wantCode: CloseRecordingLimit, wantResult: audit.ResultError,
		},
		{
			name: "recording limit, input_only: ends when the input reserve is used up",
			cfg: func(c *Config) {
				c.MaxRecordingBytes = 1 << 20
				c.MaxRecordingInputBytes = 64 << 10
			},
			act: func(e *wsEnv, c *websocket.Conn) {
				go func() { // the agent consumes the forwarded input
					for range e.stream.toAgent {
					}
				}()
				floodOutput(e, 1<<20)
				for { // output keeps flowing; wait for the truncation notice
					typ, b := readMsg(e.t, c)
					if typ == websocket.MessageText && strings.Contains(string(b), "recording truncated") {
						break
					}
				}
				for range 8 { // 8 x 16 KiB input > 64 KiB reserve
					if err := c.Write(context.Background(), websocket.MessageBinary, bytes.Repeat([]byte("a"), 16<<10)); err != nil {
						return
					}
				}
			},
			wantReason: ReasonRecordingLimit, wantCode: CloseRecordingLimit, wantResult: audit.ResultError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newWSEnv(t, tt.cfg)
			e.opener.err = tt.openErr
			c, _, err := e.dial(e.issue(e.admin, "admin-session", "127.0.0.1"), "admin-session", testOrigin)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			first := readControl(t, c)
			if tt.openErr != nil {
				if first.Type != "error" || !strings.Contains(first.Message, "rejected") {
					t.Fatalf("first = %+v", first)
				}
			} else if first.Type != "ready" {
				t.Fatalf("first = %+v", first)
			}
			if tt.act != nil {
				tt.act(e, c)
			}
			var closeErr error
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _, err := c.Read(ctx)
				cancel()
				if err != nil {
					closeErr = err
					break
				}
			}
			if got := websocket.CloseStatus(closeErr); got != tt.wantCode {
				t.Fatalf("close code = %v (%v), want %v", got, closeErr, tt.wantCode)
			}
			s := waitEnded(t, e.store)
			if s.EndReason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", s.EndReason, tt.wantReason)
			}
			if end := waitAudit(t, e.audit, "terminal.session.end"); end.Result != tt.wantResult {
				t.Fatalf("end audit = %+v", end)
			}
			if got := testutil.ToFloat64(e.metrics.TerminalSessions.WithLabelValues(tt.wantReason)); got != 1 {
				t.Fatalf("terminal_sessions_total{reason=%q} = %v", tt.wantReason, got)
			}
			if n := testutil.CollectAndCount(e.metrics.TerminalSessions); n != len(EndReasons) {
				t.Fatalf("%d reason series, want %d", n, len(EndReasons))
			}
		})
	}
}

// floodOutput makes the agent send more than n bytes of output.
func floodOutput(e *wsEnv, n int) {
	chunk := bytes.Repeat([]byte("o"), 32<<10)
	for sent := 0; sent <= n; sent += len(chunk) {
		e.stream.fromAgent <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: chunk}}}
	}
}

func TestWSDisabled(t *testing.T) {
	e := newWSEnv(t, func(c *Config) { c.Enabled = false })
	_, resp, err := e.dial(e.issue(e.admin, "admin-session", "127.0.0.1"), "admin-session", testOrigin)
	if err == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("resp = %v %v", resp, err)
	}
}

func TestWSSessionRecheck(t *testing.T) {
	demoted := func(e *wsEnv) {
		p := e.admin
		p.Role = auth.RoleOperator
		e.auth.set("admin-session", &p)
	}
	tests := []struct {
		name   string
		change func(e *wsEnv)
		// wantEnd: the terminal must end with ReasonSessionEnded.
		wantEnd bool
	}{
		{name: "session still valid", change: func(*wsEnv) {}},
		{name: "logged out or locked", change: func(e *wsEnv) { e.auth.set("admin-session", nil) }, wantEnd: true},
		{name: "role below min_role", change: demoted, wantEnd: true},
		{name: "second factor lost", change: func(e *wsEnv) {
			p := e.admin
			p.MFA = false
			e.auth.set("admin-session", &p)
		}, wantEnd: true},
		{name: "token now belongs to another user", change: func(e *wsEnv) {
			p := e.admin
			p.UserID = uuid.New()
			e.auth.set("admin-session", &p)
		}, wantEnd: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newWSEnvRecheck(t, nil, 30*time.Millisecond)
			c, _, err := e.dial(e.issue(e.admin, "admin-session", "127.0.0.1"), "admin-session", testOrigin)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			if m := readControl(t, c); m.Type != "ready" {
				t.Fatalf("first = %+v", m)
			}
			tt.change(e)
			if !tt.wantEnd {
				// Several re-checks pass without ending the session; input
				// typed in between is recorded as session activity.
				if err := c.Write(context.Background(), websocket.MessageBinary, []byte("x")); err != nil {
					t.Fatal(err)
				}
				agentFrame(t, e.stream)
				time.Sleep(200 * time.Millisecond)
				if e.h.Active() != 1 {
					t.Fatal("valid session ended")
				}
				touched, checked := e.auth.counts()
				if touched < 2 || checked < 1 {
					t.Fatalf("authenticate calls = %d, revalidate calls = %d", touched, checked)
				}
				return
			}
			var closeErr error
			for closeErr == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _, closeErr = c.Read(ctx)
				cancel()
			}
			if got := websocket.CloseStatus(closeErr); got != CloseSessionEnded {
				t.Fatalf("close code = %v (%v)", got, closeErr)
			}
			if f := agentFrame(t, e.stream); f.GetClose() == nil {
				t.Fatalf("agent not told to close the shell: %v", f)
			}
			if s := waitEnded(t, e.store); s.EndReason != ReasonSessionEnded {
				t.Fatalf("reason = %q", s.EndReason)
			}
			if end := waitAudit(t, e.audit, "terminal.session.end"); end.Result != audit.ResultError || end.Details["reason"] != ReasonSessionEnded {
				t.Fatalf("end audit = %+v", end)
			}
		})
	}
}

func TestWSShutdownWaitGroupRace(t *testing.T) {
	for range 20 {
		e := newWSEnv(t, nil)
		const reqs = 5
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range reqs {
			ticket := e.issue(e.admin, "admin-session", "127.0.0.1")
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, _, err := e.dial(ticket, "admin-session", testOrigin)
				if err == nil {
					_ = c.CloseNow()
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = e.h.Shutdown(ctx)
		}()
		close(start)
		wg.Wait()
		if got := e.h.Active(); got != 0 {
			t.Fatalf("active sessions after shutdown = %d, want 0", got)
		}
	}
}
