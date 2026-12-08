package gameserversapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// unitService is a Service without the gameservers backend: enough for every
// path that fails before the instance registry is touched.
func unitService(cfg gameservers.Config) (*Service, *txAudit) {
	al := &txAudit{}
	return &Service{o: Options{Audit: al, FreshMFAWindow: 5 * time.Minute, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		SessionToken: func(context.Context) string { return "sess" }}, cfg: cfg, now: time.Now}, al
}

func principalCtx(role auth.Role) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice", Role: role, MFA: true, MFAAt: time.Now()})
}

func TestToConnect(t *testing.T) {
	s, _ := unitService(gameservers.DefaultConfig())
	own := connect.NewError(connect.CodeAborted, errors.New("mine"))
	tests := []struct {
		name string
		in   error
		want connect.Code
	}{
		{"invalid", fmt.Errorf("%w: name", gameservers.ErrInvalid), connect.CodeInvalidArgument},
		{"not found", fmt.Errorf("%w: instance", gameservers.ErrNotFound), connect.CodeNotFound},
		{"conflict", fmt.Errorf("%w: port", gameservers.ErrConflict), connect.CodeAlreadyExists},
		{"stale version", fmt.Errorf("%w: changed meanwhile", gameservers.ErrStale), connect.CodeAborted},
		{"state", fmt.Errorf("%w: installing", gameservers.ErrState), connect.CodeFailedPrecondition},
		{"limit", fmt.Errorf("%w: 32", gameservers.ErrLimit), connect.CodeResourceExhausted},
		{"not connected", fmt.Errorf("%w: x", gameservers.ErrNotConnected), connect.CodeUnavailable},
		{"rejected", fmt.Errorf("%w: x", gameservers.ErrRejected), connect.CodeFailedPrecondition},
		{"deadline", context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{"canceled", context.Canceled, connect.CodeCanceled},
		{"connect error kept", own, connect.CodeAborted},
		{"unknown error is internal", errors.New("pq: password=secret"), connect.CodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := s.toConnect(tt.in)
			if connect.CodeOf(got) != tt.want {
				t.Fatalf("code %v, want %v (%v)", connect.CodeOf(got), tt.want, got)
			}
			if tt.want == connect.CodeInternal && strings.Contains(got.Error(), "secret") {
				t.Fatalf("internal error details leaked: %v", got)
			}
		})
	}
	if s.toConnect(nil) != nil {
		t.Fatal("nil error mapped to an error")
	}
	// The deadline message does not leak the internal context error text.
	if got := s.toConnect(fmt.Errorf("agent: %w", context.DeadlineExceeded)); !strings.Contains(got.Error(), "did not answer in time") {
		t.Fatalf("deadline: %v", got)
	}
}

func TestFailAuditsResult(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantResult string
		wantMsg    string
	}{
		{"denied", connect.NewError(connect.CodePermissionDenied, errors.New("nope")), audit.ResultDenied, "nope"},
		{"invalid", fmt.Errorf("%w: bad", gameservers.ErrInvalid), audit.ResultError, "invalid: bad"},
		{"internal error text is not audited", errors.New("db password=x"), audit.ResultError, "internal error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, al := unitService(gameservers.DefaultConfig())
			e := actorEntry(principalCtx(auth.RoleOperator), "gameserver.test", "gameserver", "x")
			_ = s.fail(context.Background(), e, tt.err)
			if len(al.e) != 1 {
				t.Fatalf("%d audit entries", len(al.e))
			}
			got := al.e[0]
			if got.Result != tt.wantResult || got.Error != tt.wantMsg || got.Actor != "alice" || !got.ActorUserID.Valid {
				t.Fatalf("audit %+v", got)
			}
		})
	}
}

func TestParseID(t *testing.T) {
	good := uuid.New()
	for _, tc := range []struct {
		in string
		ok bool
	}{{good.String(), true}, {"", false}, {"nope", false}, {uuid.Nil.String(), false}, {good.String() + "x", false}} {
		id, err := parseID(tc.in, "instance id")
		if (err == nil) != tc.ok {
			t.Errorf("parseID(%q) err = %v", tc.in, err)
		}
		if err != nil && (connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "invalid instance id")) {
			t.Errorf("parseID(%q) err = %v", tc.in, err)
		}
		if tc.ok && id != good {
			t.Errorf("parseID(%q) = %v", tc.in, id)
		}
	}
}

// handlerCalls invokes every handler with an instance / server id.
func handlerCalls(s *Service, id string) map[string]func(ctx context.Context) error {
	return map[string]func(ctx context.Context) error{
		"ListInstances": func(ctx context.Context) error {
			_, err := s.ListInstances(ctx, connect.NewRequest(&apiv1.ListGameserverInstancesRequest{ServerId: id}))
			return err
		},
		"GetInstance": func(ctx context.Context) error {
			_, err := s.GetInstance(ctx, connect.NewRequest(&apiv1.GetGameserverInstanceRequest{Id: id}))
			return err
		},
		"CreateInstance": func(ctx context.Context) error {
			_, err := s.CreateInstance(ctx, connect.NewRequest(&apiv1.CreateGameserverInstanceRequest{ServerId: id, Name: "mc1", TemplateId: "minecraft-java",
				Settings: map[string]string{"rcon_password": "hunter2hunter2"}}))
			return err
		},
		"UpdateInstance": func(ctx context.Context) error {
			_, err := s.UpdateInstance(ctx, connect.NewRequest(&apiv1.UpdateGameserverInstanceRequest{Id: id, Settings: map[string]string{"rcon_password": "hunter2hunter2"}}))
			return err
		},
		"DeleteInstance": func(ctx context.Context) error {
			_, err := s.DeleteInstance(ctx, connect.NewRequest(&apiv1.DeleteGameserverInstanceRequest{Id: id, ConfirmName: "mc1"}))
			return err
		},
		"StartInstance": func(ctx context.Context) error {
			_, err := s.StartInstance(ctx, connect.NewRequest(&apiv1.GameserverInstanceActionRequest{Id: id}))
			return err
		},
		"StopInstance": func(ctx context.Context) error {
			_, err := s.StopInstance(ctx, connect.NewRequest(&apiv1.GameserverInstanceActionRequest{Id: id}))
			return err
		},
		"RestartInstance": func(ctx context.Context) error {
			_, err := s.RestartInstance(ctx, connect.NewRequest(&apiv1.GameserverInstanceActionRequest{Id: id}))
			return err
		},
		"UpdateGame": func(ctx context.Context) error {
			_, err := s.UpdateGame(ctx, connect.NewRequest(&apiv1.UpdateGameRequest{Id: id}))
			return err
		},
		"CheckGameUpdates": func(ctx context.Context) error {
			_, err := s.CheckGameUpdates(ctx, connect.NewRequest(&apiv1.CheckGameUpdatesRequest{ServerId: id}))
			return err
		},
		"SendConsoleCommand": func(ctx context.Context) error {
			_, err := s.SendConsoleCommand(ctx, connect.NewRequest(&apiv1.SendGameserverConsoleCommandRequest{Id: id, Command: "list"}))
			return err
		},
		"CreateConsoleTicket": func(ctx context.Context) error {
			_, err := s.CreateConsoleTicket(ctx, connect.NewRequest(&apiv1.CreateGameserverConsoleTicketRequest{Id: id}))
			return err
		},
	}
}

// readOnly handlers are not audited.
var readOnlyHandlers = map[string]bool{"ListTemplates": true, "ListInstances": true, "GetInstance": true}

func TestDisabledRejectsEveryCall(t *testing.T) {
	cfg := gameservers.DefaultConfig()
	cfg.Enabled = false
	s, al := unitService(cfg)
	s.o.Tickets = newStore(time.Minute, 10, 10)
	ctx := principalCtx(auth.RoleAdmin)
	calls := handlerCalls(s, uuid.NewString())
	calls["ListTemplates"] = func(ctx context.Context) error {
		_, err := s.ListTemplates(ctx, connect.NewRequest(&apiv1.ListGameserverTemplatesRequest{}))
		return err
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			before := len(al.actions())
			if err := call(ctx); connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("err = %v, want Unavailable", err)
			}
			audited := len(al.actions()) - before
			if readOnlyHandlers[name] != (audited == 0) {
				t.Fatalf("%d audit entries (read-only %v)", audited, readOnlyHandlers[name])
			}
		})
	}
}

func TestInvalidIDsAreRejectedAndAudited(t *testing.T) {
	for _, raw := range []string{"not-a-uuid", uuid.Nil.String()} {
		s, al := unitService(gameservers.DefaultConfig())
		s.o.Tickets = newStore(time.Minute, 10, 10)
		// Stale MFA: DeleteInstance validates the id first (a malformed
		// request is not a denied dangerous action).
		ctx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice", Role: auth.RoleAdmin, MFA: true})
		for name, call := range handlerCalls(s, raw) {
			t.Run(raw+"/"+name, func(t *testing.T) {
				before := len(al.e)
				err := call(ctx)
				if connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Fatalf("err = %v, want InvalidArgument", err)
				}
				if readOnlyHandlers[name] {
					return
				}
				if len(al.e) != before+1 || al.e[before].Result != audit.ResultError {
					t.Fatalf("audit %v", al.actions()[before:])
				}
				for _, e := range al.e[before:] {
					if strings.Contains(fmt.Sprint(e.Details), "hunter2") {
						t.Fatalf("secret value in the audit details: %v", e.Details)
					}
				}
			})
		}
	}
}

// Secret setting values never reach the audit details, only their keys.
func TestAuditDetailsHoldSettingKeysOnly(t *testing.T) {
	s, al := unitService(gameservers.DefaultConfig())
	ctx := principalCtx(auth.RoleOperator)
	_, _ = s.CreateInstance(ctx, connect.NewRequest(&apiv1.CreateGameserverInstanceRequest{ServerId: "bad", Name: "mc1", TemplateId: "minecraft-java",
		Settings: map[string]string{"rcon_password": "hunter2hunter2", "motd": "hi"}}))
	_, _ = s.UpdateInstance(ctx, connect.NewRequest(&apiv1.UpdateGameserverInstanceRequest{Id: "bad", Settings: map[string]string{"rcon_password": "hunter2hunter2"}}))
	if len(al.e) != 2 {
		t.Fatalf("audit %v", al.actions())
	}
	for _, e := range al.e {
		d := fmt.Sprint(e.Details)
		if strings.Contains(d, "hunter2") || !strings.Contains(d, "rcon_password") {
			t.Fatalf("%s details %s", e.Action, d)
		}
	}
	if keys := al.e[0].Details["setting_keys"].([]string); strings.Join(keys, ",") != "motd,rcon_password" {
		t.Fatalf("keys not sorted: %v", keys)
	}
}

func TestConsoleRoleGuard(t *testing.T) {
	tests := []struct {
		name    string
		minRole string
		role    auth.Role
		want    connect.Code
		result  string
	}{
		{"readonly below operator", "operator", auth.RoleReadonly, connect.CodePermissionDenied, audit.ResultDenied},
		{"operator below admin", "admin", auth.RoleOperator, connect.CodePermissionDenied, audit.ResultDenied},
		{"no principal", "operator", auth.RoleNone, connect.CodePermissionDenied, audit.ResultDenied},
		{"broken min role", "root", auth.RoleAdmin, connect.CodeInternal, audit.ResultError},
		// Passes the role check, then fails on the (invalid) id.
		{"operator allowed", "operator", auth.RoleOperator, connect.CodeInvalidArgument, audit.ResultError},
		{"admin allowed", "admin", auth.RoleAdmin, connect.CodeInvalidArgument, audit.ResultError},
	}
	for _, tt := range tests {
		for _, h := range []string{"SendConsoleCommand", "CreateConsoleTicket"} {
			t.Run(tt.name+"/"+h, func(t *testing.T) {
				cfg := gameservers.DefaultConfig()
				cfg.Console.MinRole = tt.minRole
				s, al := unitService(cfg)
				s.o.Tickets = newStore(time.Minute, 10, 10)
				ctx := context.Background()
				if tt.role != auth.RoleNone {
					ctx = principalCtx(tt.role)
				}
				err := handlerCalls(s, "bad-id")[h](ctx)
				if connect.CodeOf(err) != tt.want {
					t.Fatalf("err = %v, want %v", err, tt.want)
				}
				if len(al.e) != 1 || al.e[0].Result != tt.result {
					t.Fatalf("audit %v", al.actions())
				}
			})
		}
	}
}

func TestCreateConsoleTicketWithoutStore(t *testing.T) {
	s, al := unitService(gameservers.DefaultConfig())
	_, err := s.CreateConsoleTicket(principalCtx(auth.RoleAdmin), connect.NewRequest(&apiv1.CreateGameserverConsoleTicketRequest{Id: uuid.NewString()}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(al.actions(), ","); got != "gameserver.console_ticket.create/error" {
		t.Fatalf("audit %s", got)
	}
}

func TestRequireFreshMFA(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	window := 5 * time.Minute
	tests := []struct {
		name string
		p    auth.Principal
		ok   bool
	}{
		{"just verified", auth.Principal{MFA: true, MFAAt: now}, true},
		{"at the window edge", auth.Principal{MFA: true, MFAAt: now.Add(-window)}, true},
		{"just outside the window", auth.Principal{MFA: true, MFAAt: now.Add(-window - time.Second)}, false},
		{"no verification time", auth.Principal{MFA: true}, false},
		{"no second factor", auth.Principal{MFA: false, MFAAt: now}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := unitService(gameservers.DefaultConfig())
			s.now = func() time.Time { return now }
			s.o.FreshMFAWindow = window
			err := s.requireFreshMFA(auth.WithPrincipal(context.Background(), tt.p))
			if tt.ok != (err == nil) {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
			if err != nil && (connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "fresh second factor required")) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	s, _ := unitService(gameservers.DefaultConfig())
	if err := s.requireFreshMFA(context.Background()); err == nil {
		t.Fatal("no principal passed the fresh MFA check")
	}
}

func TestHelpers(t *testing.T) {
	if got := keysOf(map[string]string{"b": "secret", "a": "x"}); strings.Join(got, ",") != "a,b" {
		t.Fatalf("keysOf = %v", got)
	}
	if got := keysOf(nil); got == nil || len(got) != 0 {
		t.Fatalf("keysOf(nil) = %#v (must be an empty list, not null, in the audit JSON)", got)
	}
	orig := map[string]any{"a": 1}
	cp := copyDetails(orig)
	cp["b"] = 2
	if _, ok := orig["b"]; ok || cp["a"] != 1 {
		t.Fatal("copyDetails shares the map")
	}
	if a := actor(principalCtx(auth.RoleOperator)); a.Name != "alice" || a.UserID == uuid.Nil {
		t.Fatalf("actor %+v", a)
	}
	if c := call(principalCtx(auth.RoleOperator), "aid"); c.RequestedBy != "alice" || c.AuditID != "aid" {
		t.Fatalf("call %+v", c)
	}
	if e := actorEntry(context.Background(), "x", "k", "id"); e.ActorUserID.Valid || e.Details == nil {
		t.Fatalf("anonymous entry %+v", e)
	}
}

// Every catalog setting type, instance state and run status has a proto
// value (an unmapped value would reach the UI as UNSPECIFIED).
func TestConversionTablesComplete(t *testing.T) {
	cat, err := gamecatalog.Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, tpl := range cat.List() {
		pt := templateToProto(tpl)
		if pt.GetId() != tpl.ID || len(pt.GetSettings()) != len(tpl.Settings) || len(pt.GetPorts()) != len(tpl.Ports) {
			t.Fatalf("%s: %v", tpl.ID, pt)
		}
		for _, st := range pt.GetSettings() {
			if st.GetType() == apiv1.GameserverSettingType_GAMESERVER_SETTING_TYPE_UNSPECIFIED {
				t.Errorf("%s.%s: unmapped setting type", tpl.ID, st.GetKey())
			}
		}
	}
	for _, st := range []string{gameservers.StateInstalling, gameservers.StateInstalled, gameservers.StateInstallFailed, gameservers.StateUpdating,
		gameservers.StateUpdateFailed, gameservers.StateUninstalling, gameservers.StateUninstallFailed} {
		if _, ok := states[st]; !ok {
			t.Errorf("state %s unmapped", st)
		}
	}
	for _, st := range []string{gameservers.StatusRunning, gameservers.StatusStopped, gameservers.StatusStarting, gameservers.StatusStopping,
		gameservers.StatusFailed, gameservers.StatusNotInstalled} {
		if _, ok := statuses[st]; !ok {
			t.Errorf("status %s unmapped", st)
		}
	}
}

// ---------------------------------------------------------------------------
// Ticket guard (TicketStore): single use, expiry, binding, limits
// ---------------------------------------------------------------------------

func TestTicketExpiryBoundary(t *testing.T) {
	user := uuid.New()
	claims := ConsoleClaims{UserID: user, SessionHash: HashSession("sess"), ClientIP: "10.0.0.1"}
	chk := RedeemCheck{SessionToken: "sess", ClientIP: "10.0.0.1", UserID: user, Path: ConsolePath}
	for _, tc := range []struct {
		name    string
		advance time.Duration
		want    error
	}{
		{"one nanosecond before expiry", 30*time.Second - time.Nanosecond, nil},
		{"exactly at expiry", 30 * time.Second, ErrTicketExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(30*time.Second, 10, 5)
			now := time.Now()
			s.now = func() time.Time { return now }
			tk, exp, err := s.Issue(claims)
			if err != nil {
				t.Fatal(err)
			}
			if !exp.Equal(now.Add(30 * time.Second)) {
				t.Fatalf("expires %v", exp)
			}
			now = now.Add(tc.advance)
			if _, err := s.Redeem(tk, chk); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestTicketFormatAndStorage(t *testing.T) {
	s := newStore(time.Minute, 100, 100)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		tk, _, err := s.Issue(ConsoleClaims{UserID: uuid.New()})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(tk, ticketPrefix) || len(tk) != len(ticketPrefix)+43 || seen[tk] {
			t.Fatalf("ticket %q (dup %v)", tk, seen[tk])
		}
		seen[tk] = true
	}
	// Only the SHA-256 of a ticket is kept.
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tickets) != len(seen) {
		t.Fatalf("%d stored, %d issued", len(s.tickets), len(seen))
	}
	for tk := range seen {
		if _, ok := s.tickets[sha256.Sum256([]byte(tk))]; !ok {
			t.Fatalf("ticket %q not stored by its hash", tk)
		}
	}
}

func TestTicketRevoke(t *testing.T) {
	s := newStore(time.Minute, 10, 1)
	user := uuid.New()
	tk, _, err := s.Issue(ConsoleClaims{UserID: user, SessionHash: HashSession("sess")})
	if err != nil {
		t.Fatal(err)
	}
	s.Revoke(tk)
	if _, err := s.Redeem(tk, RedeemCheck{SessionToken: "sess", UserID: user, Path: ConsolePath}); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("revoked ticket: %v", err)
	}
	// The revoked ticket no longer counts against the per-user limit.
	if _, _, err := s.Issue(ConsoleClaims{UserID: user}); err != nil {
		t.Fatalf("issue after revoke: %v", err)
	}
	s.Revoke("zdgt_unknown") // no-op
}

func TestTicketLimitsReleaseOnRedeemAndExpiry(t *testing.T) {
	s := newStore(time.Minute, 2, 1)
	now := time.Now()
	s.now = func() time.Time { return now }
	u1, u2, u3 := uuid.New(), uuid.New(), uuid.New()
	tk, _, err := s.Issue(ConsoleClaims{UserID: u1, SessionHash: HashSession("s1")})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Issue(ConsoleClaims{UserID: u1}); !errors.Is(err, ErrTooManyTickets) {
		t.Fatalf("per-user limit: %v", err)
	}
	// A redeemed ticket frees its slot (also a failed redeem: the ticket is
	// consumed).
	if _, err := s.Redeem(tk, RedeemCheck{SessionToken: "wrong", UserID: u1, Path: ConsolePath}); !errors.Is(err, ErrTicketMismatch) {
		t.Fatalf("redeem: %v", err)
	}
	if _, _, err := s.Issue(ConsoleClaims{UserID: u1}); err != nil {
		t.Fatalf("after redeem: %v", err)
	}
	if _, _, err := s.Issue(ConsoleClaims{UserID: u2}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Issue(ConsoleClaims{UserID: u3}); !errors.Is(err, ErrTooManyTickets) {
		t.Fatalf("global limit: %v", err)
	}
	// Expired tickets are purged on the next issue.
	now = now.Add(time.Minute)
	if _, _, err := s.Issue(ConsoleClaims{UserID: u3}); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	s.mu.Lock()
	n := len(s.tickets)
	s.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d tickets kept, want 1", n)
	}
}

// A ticket stolen by another user (or used from another session) is
// rejected and burnt: the owner cannot use it afterwards either.
func TestTicketBoundToUserAndSession(t *testing.T) {
	owner, thief := uuid.New(), uuid.New()
	s := newStore(time.Minute, 10, 10)
	cl := ConsoleClaims{UserID: owner, InstanceName: "mc1", SessionHash: HashSession("owner-sess"), ClientIP: "10.0.0.1"}
	ownerChk := RedeemCheck{SessionToken: "owner-sess", ClientIP: "10.0.0.1", UserID: owner, Path: ConsolePath}
	for _, chk := range []RedeemCheck{
		{SessionToken: "thief-sess", ClientIP: "10.0.0.1", UserID: thief, Path: ConsolePath},
		{SessionToken: "owner-sess", ClientIP: "10.0.0.1", UserID: thief, Path: ConsolePath},
		{SessionToken: "owner-sess-2", ClientIP: "10.0.0.1", UserID: owner, Path: ConsolePath},
		{SessionToken: "owner-sess", ClientIP: "10.0.0.1", UserID: owner, Path: ConsolePath + "/"},
	} {
		tk, _, err := s.Issue(cl)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Redeem(tk, chk); !errors.Is(err, ErrTicketMismatch) {
			t.Fatalf("%+v: %v", chk, err)
		}
		if _, err := s.Redeem(tk, ownerChk); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("burnt ticket usable by the owner: %v", err)
		}
	}
}

// Concurrent redeems of the same ticket: exactly one succeeds.
func TestTicketSingleUseConcurrent(t *testing.T) {
	s := newStore(time.Minute, 10, 10)
	user := uuid.New()
	tk, _, err := s.Issue(ConsoleClaims{UserID: user, SessionHash: HashSession("sess")})
	if err != nil {
		t.Fatal(err)
	}
	chk := RedeemCheck{SessionToken: "sess", UserID: user, Path: ConsolePath}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Redeem(tk, chk); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			} else if !errors.Is(err, ErrTicketInvalid) {
				t.Errorf("redeem: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d successful redeems, want 1", ok)
	}
}
