package terminal

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

type fakeServers map[uuid.UUID]string

func (f fakeServers) ServerName(_ context.Context, id uuid.UUID) (string, error) {
	n, ok := f[id]
	if !ok {
		return "", ErrServerNotFound
	}
	return n, nil
}

type fakeAgents map[uuid.UUID]*agentv1.Capabilities // nil value: connected without caps

func (f fakeAgents) IsConnected(id uuid.UUID) bool { _, ok := f[id]; return ok }

func (f fakeAgents) Capabilities(id uuid.UUID) (*agentv1.Capabilities, bool) {
	c, ok := f[id]
	return c, ok && c != nil
}

type svcEnv struct {
	svc     *Service
	tickets *TicketStore
	store   *memStore
	audit   *memAudit
	now     time.Time
	srv     struct{ online, offline, noTerm, unknown uuid.UUID }
}

func newSvcEnv(t *testing.T, mutate func(*Config)) *svcEnv {
	t.Helper()
	cfg := DefaultConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	e := &svcEnv{tickets: NewTicketStore(30*time.Second, 10, 5), store: newMemStore(), audit: &memAudit{},
		now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	e.tickets.now = func() time.Time { return e.now }
	e.srv.online, e.srv.offline, e.srv.noTerm, e.srv.unknown = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var err error
	e.svc, err = NewService(ServiceOptions{
		Config: cfg, Tickets: e.tickets, Store: e.store, Sealer: testSealer(t),
		Servers: fakeServers{e.srv.online: "web1", e.srv.offline: "db1", e.srv.noTerm: "vault1"},
		Agents:  fakeAgents{e.srv.online: {Terminal: true}, e.srv.noTerm: {Terminal: false}},
		Audit:   e.audit, FreshMFAWindow: 10 * time.Minute, Now: func() time.Time { return e.now },
		SessionToken: func(context.Context) string { return "sess-token" },
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func principal(role auth.Role, mfaAge time.Duration, now time.Time) auth.Principal {
	return auth.Principal{UserID: uuid.New(), Username: "u-" + role.String(), Role: role, MFA: true, MFAAt: now.Add(-mfaAge)}
}

func callCtx(p auth.Principal) context.Context {
	return web.WithClientIP(auth.WithPrincipal(context.Background(), p), "198.51.100.7")
}

func TestCreateTerminalTicket(t *testing.T) {
	tests := []struct {
		name       string
		cfg        func(*Config)
		role       auth.Role
		mfaAge     time.Duration
		server     string // "online", "offline", "noterm", "unknown", "bad"
		cols, rows uint32
		loginUser  string
		wantCode   connect.Code // 0 = success
		wantResult string
	}{
		{name: "admin ok", role: auth.RoleAdmin, server: "online", loginUser: "deploy", wantResult: audit.ResultOK},
		{name: "operator denied by default", role: auth.RoleOperator, server: "online", wantCode: connect.CodePermissionDenied, wantResult: audit.ResultDenied},
		{name: "operator allowed when configured", cfg: func(c *Config) { c.MinRole = "operator" }, role: auth.RoleOperator, server: "online", wantResult: audit.ResultOK},
		{name: "readonly never", cfg: func(c *Config) { c.MinRole = "operator" }, role: auth.RoleReadonly, server: "online", wantCode: connect.CodePermissionDenied, wantResult: audit.ResultDenied},
		{name: "stale second factor", role: auth.RoleAdmin, mfaAge: 11 * time.Minute, server: "online", wantCode: connect.CodePermissionDenied, wantResult: audit.ResultDenied},
		{name: "disabled", cfg: func(c *Config) { c.Enabled = false }, role: auth.RoleAdmin, server: "online", wantCode: connect.CodeFailedPrecondition, wantResult: audit.ResultDenied},
		{name: "invalid server id", role: auth.RoleAdmin, server: "bad", wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultError},
		{name: "unknown server", role: auth.RoleAdmin, server: "unknown", wantCode: connect.CodeNotFound, wantResult: audit.ResultError},
		{name: "offline server", role: auth.RoleAdmin, server: "offline", wantCode: connect.CodeUnavailable, wantResult: audit.ResultError},
		{name: "terminal disabled by local policy", role: auth.RoleAdmin, server: "noterm", wantCode: connect.CodeFailedPrecondition, wantResult: audit.ResultDenied},
		{name: "size too large", role: auth.RoleAdmin, server: "online", cols: 1001, wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultError},
		{name: "invalid login user", role: auth.RoleAdmin, server: "online", loginUser: "root; rm -rf /", wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultError},
		{name: "uppercase login user", role: auth.RoleAdmin, server: "online", loginUser: "Admin", wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSvcEnv(t, tt.cfg)
			p := principal(tt.role, tt.mfaAge, e.now)
			ids := map[string]string{"online": e.srv.online.String(), "offline": e.srv.offline.String(),
				"noterm": e.srv.noTerm.String(), "unknown": e.srv.unknown.String(), "bad": "not-a-uuid"}
			resp, err := e.svc.CreateTerminalTicket(callCtx(p), connect.NewRequest(&apiv1.CreateTerminalTicketRequest{
				ServerId: ids[tt.server], Cols: tt.cols, Rows: tt.rows, LoginUser: tt.loginUser,
			}))
			entries := e.audit.find("terminal.ticket.create")
			if len(entries) != 1 || entries[0].Result != tt.wantResult {
				t.Fatalf("audit = %+v", entries)
			}
			if tt.wantCode != 0 {
				if connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("err = %v, want %v", err, tt.wantCode)
				}
				if e.tickets.Len() != 0 {
					t.Fatal("ticket issued on error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			m := resp.Msg
			if m.GetWebsocketPath() != WebSocketPath || !m.GetExpiresAt().AsTime().Equal(e.now.Add(30*time.Second)) {
				t.Fatalf("resp = %v", m)
			}
			c, err := e.tickets.Redeem(m.GetTicket(), RedeemCheck{SessionToken: "sess-token", ClientIP: "198.51.100.7", UserID: p.UserID})
			if err != nil {
				t.Fatal(err)
			}
			if c.ServerID != e.srv.online || c.ServerName != "web1" || c.Cols != 80 || c.Rows != 24 || c.LoginUser != tt.loginUser {
				t.Fatalf("claims = %+v", c)
			}
		})
	}
}

func TestCreateTerminalTicketAuditFailureRevokes(t *testing.T) {
	e := newSvcEnv(t, nil)
	e.audit.fail = true
	_, err := e.svc.CreateTerminalTicket(callCtx(principal(auth.RoleAdmin, 0, e.now)), connect.NewRequest(&apiv1.CreateTerminalTicketRequest{ServerId: e.srv.online.String()}))
	if connect.CodeOf(err) != connect.CodeInternal || e.tickets.Len() != 0 {
		t.Fatalf("err = %v, tickets = %d", err, e.tickets.Len())
	}
}

func TestListSessions(t *testing.T) {
	e := newSvcEnv(t, nil)
	admin := principal(auth.RoleAdmin, 0, e.now)
	op := principal(auth.RoleOperator, 0, e.now)
	for i := range 5 {
		u := admin
		if i%2 == 1 {
			u = op
		}
		id, _ := uuid.NewV7()
		_ = e.store.CreateSession(context.Background(), Session{ID: id, UserID: u.UserID, Username: u.Username, ServerID: e.srv.online, ServerName: "web1", Cols: 80, Rows: 24, StartedAt: e.now})
		time.Sleep(2 * time.Millisecond) // distinct UUIDv7 timestamps
	}
	tests := []struct {
		name     string
		p        auth.Principal
		req      *apiv1.ListTerminalSessionsRequest
		want     int
		wantNext bool
		wantCode connect.Code
	}{
		{name: "admin sees all", p: admin, req: &apiv1.ListTerminalSessionsRequest{}, want: 5},
		{name: "admin paged", p: admin, req: &apiv1.ListTerminalSessionsRequest{PageSize: 2}, want: 2, wantNext: true},
		{name: "admin filters user", p: admin, req: &apiv1.ListTerminalSessionsRequest{UserId: op.UserID.String()}, want: 2},
		{name: "operator sees own", p: op, req: &apiv1.ListTerminalSessionsRequest{}, want: 2},
		{name: "operator cannot list others", p: op, req: &apiv1.ListTerminalSessionsRequest{UserId: admin.UserID.String()}, wantCode: connect.CodePermissionDenied},
		{name: "bad server id", p: admin, req: &apiv1.ListTerminalSessionsRequest{ServerId: "x"}, wantCode: connect.CodeInvalidArgument},
		{name: "bad page token", p: admin, req: &apiv1.ListTerminalSessionsRequest{PageToken: "!!"}, wantCode: connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := e.svc.ListSessions(callCtx(tt.p), connect.NewRequest(tt.req))
			if tt.wantCode != 0 {
				if connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(resp.Msg.GetSessions()) != tt.want || (resp.Msg.GetNextPageToken() != "") != tt.wantNext {
				t.Fatalf("resp = %v", resp.Msg)
			}
			if tt.wantNext {
				// Follow the pages until the end without duplicates.
				seen := map[string]bool{}
				for _, s := range resp.Msg.GetSessions() {
					seen[s.GetId()] = true
				}
				tok := resp.Msg.GetNextPageToken()
				for tok != "" {
					r, err := e.svc.ListSessions(callCtx(tt.p), connect.NewRequest(&apiv1.ListTerminalSessionsRequest{PageSize: 2, PageToken: tok}))
					if err != nil {
						t.Fatal(err)
					}
					for _, s := range r.Msg.GetSessions() {
						if seen[s.GetId()] {
							t.Fatalf("duplicate %s", s.GetId())
						}
						seen[s.GetId()] = true
					}
					tok = r.Msg.GetNextPageToken()
				}
				if len(seen) != 5 {
					t.Fatalf("paged through %d sessions", len(seen))
				}
			}
		})
	}
}

// TestGetRecording runs through a real Connect handler (server stream).
func TestGetRecording(t *testing.T) {
	e := newSvcEnv(t, nil)
	sid, _ := uuid.NewV7()
	_ = e.store.CreateSession(context.Background(), Session{ID: sid, Username: "alice", ServerID: e.srv.online, ServerName: "web1", Cols: 80, Rows: 24, StartedAt: e.now})
	r, err := NewRecorder(RecorderOptions{SessionID: sid, Sealer: e.svc.o.Sealer, Store: e.store, Header: CastHeader{Width: 80, Height: 24}, ChunkBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	r.Output(bytes.Repeat([]byte("0123456789"), 2000))
	r.Input([]byte("exit\r"))
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	var current auth.Principal
	mux := http.NewServeMux()
	path, h := apiv1connect.NewTerminalServiceHandler(e.svc)
	mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(callCtx(current)))
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := apiv1connect.NewTerminalServiceClient(srv.Client(), srv.URL)

	tests := []struct {
		name     string
		p        auth.Principal
		session  string
		wantCode connect.Code
		wantRes  string
	}{
		{name: "admin", p: principal(auth.RoleAdmin, time.Minute, e.now), session: sid.String(), wantRes: audit.ResultOK},
		{name: "operator denied", p: principal(auth.RoleOperator, 0, e.now), session: sid.String(), wantCode: connect.CodePermissionDenied, wantRes: audit.ResultDenied},
		{name: "admin stale mfa", p: principal(auth.RoleAdmin, time.Hour, e.now), session: sid.String(), wantCode: connect.CodePermissionDenied, wantRes: audit.ResultDenied},
		{name: "unknown session", p: principal(auth.RoleAdmin, 0, e.now), session: uuid.NewString(), wantCode: connect.CodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current = tt.p
			before := len(e.audit.find("terminal.recording.read"))
			st, err := client.GetRecording(context.Background(), connect.NewRequest(&apiv1.GetTerminalRecordingRequest{SessionId: tt.session}))
			if err != nil {
				t.Fatal(err)
			}
			var data bytes.Buffer
			for st.Receive() {
				data.Write(st.Msg().GetData())
			}
			err = st.Err()
			if tt.wantCode != 0 {
				if connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("err = %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				_, evs := parseCast(t, data.Bytes())
				if len(joinStream(evs, EventOutput)) != 20000 || joinStream(evs, EventInput) != "exit\r" {
					t.Fatalf("recording events = %d", len(evs))
				}
			}
			entries := e.audit.find("terminal.recording.read")
			if tt.wantRes == "" {
				if len(entries) != before {
					t.Fatalf("unexpected audit entry")
				}
				return
			}
			if len(entries) != before+1 || entries[len(entries)-1].Result != tt.wantRes {
				t.Fatalf("audit = %+v", entries)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr bool
	}{
		{name: "defaults", mutate: func(*Config) {}},
		{name: "operator", mutate: func(c *Config) { c.MinRole = "operator" }},
		{name: "readonly role", mutate: func(c *Config) { c.MinRole = "readonly" }, wantErr: true},
		{name: "ticket ttl too long", mutate: func(c *Config) { c.TicketTTL = Duration{Duration: 2 * time.Minute} }, wantErr: true},
		{name: "recording cap too small", mutate: func(c *Config) { c.MaxRecordingBytes = 1000 }, wantErr: true},
		{name: "bad term", mutate: func(c *Config) { c.Term = "xterm 256" }, wantErr: true},
		{name: "per user above global", mutate: func(c *Config) { c.MaxTicketsPerUser = c.MaxTickets + 1 }, wantErr: true},
		{name: "ping too short", mutate: func(c *Config) { c.PingInterval = Duration{Duration: time.Millisecond} }, wantErr: true},
		{name: "end session on limit", mutate: func(c *Config) { c.OnRecordingLimit = RecordingLimitEndSession }},
		{name: "unknown limit mode", mutate: func(c *Config) { c.OnRecordingLimit = "drop" }, wantErr: true},
		{name: "input reserve too small", mutate: func(c *Config) { c.MaxRecordingInputBytes = 1024 }, wantErr: true},
		{name: "input reserve too large", mutate: func(c *Config) { c.MaxRecordingInputBytes = 2 << 30 }, wantErr: true},
		{name: "retention off", mutate: func(c *Config) { c.RecordingRetention = Duration{} }},
		{name: "retention too short", mutate: func(c *Config) { c.RecordingRetention = Duration{Duration: time.Hour} }, wantErr: true},
		{name: "cleanup interval too short", mutate: func(c *Config) { c.CleanupInterval = Duration{Duration: time.Second} }, wantErr: true},
		{name: "cleanup batch zero", mutate: func(c *Config) { c.CleanupBatchSize = 0 }, wantErr: true},
		{name: "cleanup batch too large", mutate: func(c *Config) { c.CleanupBatchSize = 10001 }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mutate(&c)
			if err := c.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestValidateLoginUser(t *testing.T) {
	for _, tt := range []struct {
		in string
		ok bool
	}{
		{"", true}, {"root", true}, {"deploy-user", true}, {"_svc.web", true}, {"a1234567890123456789012345678901", true},
		{"a12345678901234567890123456789012", false}, {"1abc", false}, {"Root", false}, {"a b", false}, {"../x", false}, {"-x", false},
	} {
		if err := ValidateLoginUser(tt.in); (err == nil) != tt.ok {
			t.Errorf("%q: err = %v", tt.in, err)
		}
	}
}
