package accountsapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// ---------------------------------------------------------------- fakes

type op struct {
	Op   string `json:"op"`
	User string `json:"user,omitempty"`
}

type proto struct{}

func call[T any](o op, v T) accounts.Call[T] {
	b, _ := json.Marshal(o)
	return accounts.Call[T]{
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: string(b)}}
		},
		Decode: func(res *agentv1.ActionResult) (T, error) {
			var zero T
			if res.GetPing() == nil {
				return zero, errors.New("no ping")
			}
			return v, nil
		},
	}
}

var observedKeysForTest accounts.AuthorizedKeys

func (proto) ListUsers(bool) accounts.Call[[]accounts.LocalUser] {
	return call(op{Op: "list_users"}, []accounts.LocalUser{{Name: "zed", UID: 1001}, {Name: "root", System: true}, {Name: "alice", UID: 1000, Sudo: accounts.SudoPassword}})
}
func (proto) ListGroups(bool) accounts.Call[[]accounts.LocalGroup] {
	return call(op{Op: "list_groups"}, []accounts.LocalGroup{{Name: "docker", GID: 998}})
}
func (proto) CreateUser(s accounts.CreateUserSpec) accounts.Call[accounts.LocalUser] {
	return call(op{Op: "create", User: s.Name}, accounts.LocalUser{Name: s.Name})
}
func (proto) ModifyUser(s accounts.ModifyUserSpec) accounts.Call[accounts.LocalUser] {
	return call(op{Op: "modify", User: s.Name}, accounts.LocalUser{Name: s.Name})
}
func (proto) DeleteUser(name string, _ bool) accounts.Call[accounts.Nothing] {
	return call(op{Op: "delete", User: name}, accounts.Nothing{})
}
func (proto) SetSudo(name string, _ accounts.SudoMode) accounts.Call[accounts.Nothing] {
	return call(op{Op: "sudo", User: name}, accounts.Nothing{})
}
func (proto) GetAuthorizedKeys(user string) accounts.Call[accounts.AuthorizedKeys] {
	return call(op{Op: "get_keys", User: user}, observedKeysForTest)
}
func (proto) SetManagedKeys(user string, _ []string) accounts.Call[accounts.Nothing] {
	return call(op{Op: "set_keys", User: user}, accounts.Nothing{})
}

type gw struct {
	mu        sync.Mutex
	connected bool
	fail      string
	ops       []op
}

func (g *gw) IsConnected(uuid.UUID) bool { return g.connected }
func (g *gw) Capabilities(uuid.UUID) (*agentv1.Capabilities, bool) {
	if !g.connected {
		return nil, false
	}
	return &agentv1.Capabilities{Users: true}, true
}
func (g *gw) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{AgentId: r.AgentID.String()}
	r.Set(env)
	var o op
	_ = json.Unmarshal([]byte(env.GetPing().GetPayload()), &o)
	g.mu.Lock()
	g.ops = append(g.ops, o)
	g.mu.Unlock()
	if g.fail != "" {
		return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: g.fail}, nil
	}
	return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK, Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{}}}, nil
}

type auditor struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
}

func (a *auditor) Write(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.entries = append(a.entries, e)
	return nil
}

func (a *auditor) last() audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) == 0 {
		return audit.Entry{}
	}
	return a.entries[len(a.entries)-1]
}

type keyStore struct {
	desired   []accounts.EffectiveKey
	forgotten []string
}

func (k *keyStore) Desired(context.Context, uuid.UUID, string) ([]accounts.EffectiveKey, *sqlc.SshKeySyncState, error) {
	return k.desired, &sqlc.SshKeySyncState{SyncedAt: time.Now()}, nil
}
func (k *keyStore) KeysByFingerprint(context.Context, []string) (map[string]sqlc.SshKey, error) {
	return map[string]sqlc.SshKey{}, nil
}
func (k *keyStore) SetServerKeys(context.Context, accounts.Actor, uuid.UUID, string, []uuid.UUID, []string) (accounts.SetServerKeysResult, error) {
	return accounts.SetServerKeysResult{Applied: true}, nil
}
func (k *keyStore) ForgetServerUser(_ context.Context, _ uuid.UUID, user string) error {
	k.forgotten = append(k.forgotten, user)
	return nil
}

type fixture struct {
	h     *AccountHandler
	gw    *gw
	audit *auditor
	keys  *keyStore
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	g := &gw{connected: true}
	agent, err := accounts.NewAgent(g, proto{})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{gw: g, audit: &auditor{}, keys: &keyStore{}}
	f.h, err = NewAccountHandler(agent, f.keys, f.audit, accounts.DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func adminCtx(fresh bool) context.Context {
	p := auth.Principal{UserID: uuid.New(), Username: "admin", Role: auth.RoleAdmin, MFA: true, MFAAt: time.Now()}
	if !fresh {
		p.MFAAt = time.Now().Add(-time.Hour)
	}
	return auth.WithPrincipal(context.Background(), p)
}

func codeOf(err error) connect.Code {
	if err == nil {
		return 0
	}
	return connect.CodeOf(err)
}

// ---------------------------------------------------------------- tests

func TestPolicyCoversAllProcedures(t *testing.T) {
	pol := Policy()
	n := 0
	services := apiv1.File_zenitdeck_api_v1_accounts_proto.Services()
	for i := 0; i < services.Len(); i++ {
		s := services.Get(i)
		for j := 0; j < s.Methods().Len(); j++ {
			proc := "/" + string(s.FullName()) + "/" + string(s.Methods().Get(j).Name())
			a, ok := pol[proc]
			if !ok {
				t.Errorf("no policy for %s", proc)
				continue
			}
			if a.Public || a.AllowPending {
				t.Errorf("%s must require a full session", proc)
			}
			n++
		}
	}
	if n != len(pol) {
		t.Errorf("policy has %d entries, services %d procedures", len(pol), n)
	}
	want := map[string]auth.Role{
		"/zenitdeck.api.v1.AccountService/ListServerUsers":       auth.RoleReadonly,
		"/zenitdeck.api.v1.AccountService/ListAuthorizedKeys":    auth.RoleReadonly,
		"/zenitdeck.api.v1.AccountService/SetAuthorizedKeys":     auth.RoleAdmin,
		"/zenitdeck.api.v1.AccountService/CreateServerUser":      auth.RoleAdmin,
		"/zenitdeck.api.v1.AccountService/DeleteServerUser":      auth.RoleAdmin,
		"/zenitdeck.api.v1.AccountService/SetServerSudo":         auth.RoleAdmin,
		"/zenitdeck.api.v1.SSHKeyLibraryService/ListKeys":        auth.RoleReadonly,
		"/zenitdeck.api.v1.SSHKeyLibraryService/CreateKey":       auth.RoleAdmin,
		"/zenitdeck.api.v1.SSHKeyLibraryService/UpdateKey":       auth.RoleAdmin,
		"/zenitdeck.api.v1.SSHKeyLibraryService/DeleteKey":       auth.RoleAdmin,
		"/zenitdeck.api.v1.SSHKeyLibraryService/Sync":            auth.RoleAdmin,
		"/zenitdeck.api.v1.SSHKeyLibraryService/AssignKey":       auth.RoleAdmin,
		"/zenitdeck.api.v1.SSHKeyLibraryService/UnassignKey":     auth.RoleAdmin,
		"/zenitdeck.api.v1.SSHKeyLibraryService/ListAssignments": auth.RoleReadonly,
	}
	for proc, role := range want {
		if pol[proc].MinRole != role {
			t.Errorf("%s: role %v, want %v", proc, pol[proc].MinRole, role)
		}
	}
}

type fakeLibrary struct {
	mu      sync.Mutex
	calls   []string
	entries []audit.Entry
	auditEr error
	cfg     accounts.Config
}

func (l *fakeLibrary) Config() accounts.Config { return l.cfg }
func (l *fakeLibrary) WriteAudit(_ context.Context, e audit.Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.auditEr != nil {
		return l.auditEr
	}
	l.entries = append(l.entries, e)
	return nil
}
func (l *fakeLibrary) ListKeys(context.Context, uuid.NullUUID, bool) ([]accounts.KeyView, error) {
	return nil, nil
}
func (l *fakeLibrary) GetKey(context.Context, uuid.UUID) (sqlc.SshKey, error) {
	return sqlc.SshKey{}, nil
}
func (l *fakeLibrary) CreateKey(context.Context, accounts.Actor, accounts.CreateKeyInput) (sqlc.SshKey, error) {
	l.calls = append(l.calls, "create")
	return sqlc.SshKey{ID: uuid.New(), CreatedAt: time.Now(), UpdatedAt: time.Now()}, nil
}
func (l *fakeLibrary) UpdateKey(context.Context, accounts.Actor, accounts.UpdateKeyInput) (sqlc.SshKey, []uuid.UUID, error) {
	l.calls = append(l.calls, "update")
	return sqlc.SshKey{ID: uuid.New(), CreatedAt: time.Now(), UpdatedAt: time.Now()}, nil, nil
}
func (l *fakeLibrary) DeleteKey(context.Context, accounts.Actor, uuid.UUID, bool) ([]uuid.UUID, error) {
	l.calls = append(l.calls, "delete")
	return nil, nil
}
func (l *fakeLibrary) ListAssignments(context.Context, accounts.AssignmentFilter) ([]sqlc.ListSSHKeyAssignmentsFilteredRow, error) {
	return nil, nil
}
func (l *fakeLibrary) Assign(context.Context, accounts.Actor, uuid.UUID, accounts.Target, string, bool) (sqlc.CreateSSHKeyAssignmentRow, uuid.UUID, error) {
	l.calls = append(l.calls, "assign")
	return sqlc.CreateSSHKeyAssignmentRow{KeyID: uuid.New(), TargetKind: accounts.TargetServer, TargetID: uuid.New(), UnixUser: "deploy"}, uuid.Nil, nil
}
func (l *fakeLibrary) Unassign(context.Context, accounts.Actor, uuid.UUID, accounts.Target, string, bool) (uuid.UUID, error) {
	l.calls = append(l.calls, "unassign")
	return uuid.Nil, nil
}
func (l *fakeLibrary) Sync(context.Context, accounts.Actor, accounts.Target, []string) (uuid.UUID, error) {
	l.calls = append(l.calls, "sync")
	return uuid.New(), nil
}

func TestSSHKeyMutationsStepUp(t *testing.T) {
	sid := uuid.NewString()
	kid := uuid.NewString()
	srvTarget := &apiv1.SSHKeyTarget{Target: &apiv1.SSHKeyTarget_ServerId{ServerId: sid}}
	opCtx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "op", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})
	nonDangerousTokenCtx := auth.WithAPIToken(adminCtx(true), auth.APITokenInfo{ID: uuid.New(), Dangerous: false})
	dangerousTokenCtx := auth.WithAPIToken(adminCtx(true), auth.APITokenInfo{ID: uuid.New(), Dangerous: true})

	authCases := []struct {
		name     string
		ctx      context.Context
		auditErr error
		wantCode connect.Code
		wantCall bool
	}{
		{"operator denied", opCtx, nil, connect.CodePermissionDenied, false},
		{"admin stale mfa denied", adminCtx(false), nil, connect.CodePermissionDenied, false},
		{"non-dangerous api token denied", nonDangerousTokenCtx, nil, connect.CodePermissionDenied, false},
		{"audit write failure fails closed", adminCtx(false), errors.New("audit down"), connect.CodeInternal, false},
		{"dangerous api token allowed", dangerousTokenCtx, nil, 0, true},
		{"admin fresh mfa allowed", adminCtx(true), nil, 0, true},
	}

	t.Run("SetAuthorizedKeys", func(t *testing.T) {
		for _, tc := range authCases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.audit.err = tc.auditErr
				_, err := f.h.SetAuthorizedKeys(tc.ctx, connect.NewRequest(&apiv1.SetAuthorizedKeysRequest{ServerId: sid, User: "deploy"}))
				if codeOf(err) != tc.wantCode {
					t.Fatalf("code = %v (%v), want %v", codeOf(err), err, tc.wantCode)
				}
				if tc.wantCode == connect.CodePermissionDenied {
					if e := f.audit.last(); e.Action != accounts.AuditAuthorizedSet || e.Result != audit.ResultDenied || e.TargetID != sid {
						t.Fatalf("audit = %+v", e)
					}
				}
			})
		}
	})

	mutations := []struct {
		name   string
		action string
		call   func(h *LibraryHandler, ctx context.Context) error
	}{
		{"CreateKey", accounts.AuditKeyCreate, func(h *LibraryHandler, ctx context.Context) error {
			_, err := h.CreateKey(ctx, connect.NewRequest(&apiv1.CreateSSHKeyRequest{Name: "k"}))
			return err
		}},
		{"UpdateKey", accounts.AuditKeyUpdate, func(h *LibraryHandler, ctx context.Context) error {
			_, err := h.UpdateKey(ctx, connect.NewRequest(&apiv1.UpdateSSHKeyRequest{Id: kid}))
			return err
		}},
		{"DeleteKey", accounts.AuditKeyDelete, func(h *LibraryHandler, ctx context.Context) error {
			_, err := h.DeleteKey(ctx, connect.NewRequest(&apiv1.DeleteSSHKeyRequest{Id: kid}))
			return err
		}},
		{"AssignKey", accounts.AuditKeyAssign, func(h *LibraryHandler, ctx context.Context) error {
			_, err := h.AssignKey(ctx, connect.NewRequest(&apiv1.AssignSSHKeyRequest{KeyId: kid, Target: srvTarget, UnixUser: "deploy"}))
			return err
		}},
		{"UnassignKey", accounts.AuditKeyUnassign, func(h *LibraryHandler, ctx context.Context) error {
			_, err := h.UnassignKey(ctx, connect.NewRequest(&apiv1.UnassignSSHKeyRequest{KeyId: kid, Target: srvTarget, UnixUser: "deploy"}))
			return err
		}},
		{"Sync", accounts.AuditKeySync, func(h *LibraryHandler, ctx context.Context) error {
			_, err := h.Sync(ctx, connect.NewRequest(&apiv1.SyncSSHKeysRequest{Target: srvTarget}))
			return err
		}},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			for _, tc := range authCases {
				t.Run(tc.name, func(t *testing.T) {
					lib := &fakeLibrary{cfg: accounts.DefaultConfig(), auditEr: tc.auditErr}
					h, err := NewLibraryHandler(lib, nil)
					if err != nil {
						t.Fatal(err)
					}
					err = m.call(h, tc.ctx)
					if codeOf(err) != tc.wantCode {
						t.Fatalf("code = %v (%v), want %v", codeOf(err), err, tc.wantCode)
					}
					if called := len(lib.calls) > 0; called != tc.wantCall {
						t.Fatalf("library called = %v, want %v (%v)", called, tc.wantCall, lib.calls)
					}
					if tc.wantCode == connect.CodePermissionDenied {
						if len(lib.entries) != 1 || lib.entries[0].Action != m.action || lib.entries[0].Result != audit.ResultDenied {
							t.Fatalf("audit = %+v", lib.entries)
						}
					}
				})
			}
		})
	}
}

func TestDeleteServerUser(t *testing.T) {
	sid := uuid.NewString()
	tests := []struct {
		name       string
		ctx        context.Context
		req        *apiv1.DeleteServerUserRequest
		offline    bool
		agentFail  string
		wantCode   connect.Code
		wantResult string
		wantAgent  bool
	}{
		{name: "ok", ctx: adminCtx(true), req: &apiv1.DeleteServerUserRequest{ServerId: sid, Name: "deploy", ConfirmName: "deploy", RemoveHome: true}, wantResult: audit.ResultOK, wantAgent: true},
		{name: "stale second factor", ctx: adminCtx(false), req: &apiv1.DeleteServerUserRequest{ServerId: sid, Name: "deploy", ConfirmName: "deploy"}, wantCode: connect.CodePermissionDenied, wantResult: audit.ResultDenied},
		{name: "confirm mismatch", ctx: adminCtx(true), req: &apiv1.DeleteServerUserRequest{ServerId: sid, Name: "deploy", ConfirmName: "deplo"}, wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultError},
		{name: "protected", ctx: adminCtx(true), req: &apiv1.DeleteServerUserRequest{ServerId: sid, Name: "root", ConfirmName: "root"}, wantCode: connect.CodeFailedPrecondition, wantResult: audit.ResultError},
		{name: "bad name", ctx: adminCtx(true), req: &apiv1.DeleteServerUserRequest{ServerId: sid, Name: "a b", ConfirmName: "a b"}, wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultError},
		{name: "offline", ctx: adminCtx(true), offline: true, req: &apiv1.DeleteServerUserRequest{ServerId: sid, Name: "deploy", ConfirmName: "deploy"}, wantCode: connect.CodeUnavailable, wantResult: audit.ResultError},
		{name: "agent error", ctx: adminCtx(true), agentFail: "user deploy does not exist", req: &apiv1.DeleteServerUserRequest{ServerId: sid, Name: "deploy", ConfirmName: "deploy"}, wantCode: connect.CodeNotFound, wantResult: audit.ResultError, wantAgent: true},
		{name: "bad server id", ctx: adminCtx(true), req: &apiv1.DeleteServerUserRequest{ServerId: "x", Name: "deploy", ConfirmName: "deploy"}, wantCode: connect.CodeInvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.gw.connected, f.gw.fail = !tc.offline, tc.agentFail
			_, err := f.h.DeleteServerUser(tc.ctx, connect.NewRequest(tc.req))
			if codeOf(err) != tc.wantCode {
				t.Fatalf("code %v (%v), want %v", codeOf(err), err, tc.wantCode)
			}
			if got := len(f.gw.ops) > 0; got != tc.wantAgent {
				t.Fatalf("agent called = %v", got)
			}
			e := f.audit.last()
			if e.Result != tc.wantResult {
				t.Fatalf("audit result %q, want %q (%+v)", e.Result, tc.wantResult, e)
			}
			if tc.wantResult != "" && (e.Action != AuditUserDelete || e.TargetID != sid || e.Actor != "admin") {
				t.Fatalf("audit entry %+v", e)
			}
			if tc.wantCode == 0 && (len(f.keys.forgotten) != 1 || f.keys.forgotten[0] != "deploy") {
				t.Fatalf("key state not forgotten: %v", f.keys.forgotten)
			}
		})
	}
}

func TestUserChanges(t *testing.T) {
	sid := uuid.NewString()
	str := func(s string) *string { return &s }
	yes := true
	tests := []struct {
		name     string
		fresh    bool
		noMFACfg bool
		run      func(h *AccountHandler, ctx context.Context) error
		wantCode connect.Code
		action   string
	}{
		{name: "create ok", fresh: true, action: AuditUserCreate, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.CreateServerUser(ctx, connect.NewRequest(&apiv1.CreateServerUserRequest{ServerId: sid, Name: "deploy", Shell: "/bin/bash", Groups: []string{"docker"}, Sudo: apiv1.SudoMode_SUDO_MODE_PASSWORD}))
			return err
		}},
		{name: "create needs fresh mfa", action: AuditUserCreate, wantCode: connect.CodePermissionDenied, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.CreateServerUser(ctx, connect.NewRequest(&apiv1.CreateServerUserRequest{ServerId: sid, Name: "deploy"}))
			return err
		}},
		{name: "create without mfa when configured", noMFACfg: true, action: AuditUserCreate, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.CreateServerUser(ctx, connect.NewRequest(&apiv1.CreateServerUserRequest{ServerId: sid, Name: "deploy"}))
			return err
		}},
		{name: "create bad shell", fresh: true, action: AuditUserCreate, wantCode: connect.CodeInvalidArgument, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.CreateServerUser(ctx, connect.NewRequest(&apiv1.CreateServerUserRequest{ServerId: sid, Name: "deploy", Shell: "/tmp/x"}))
			return err
		}},
		{name: "create invalid sudo enum", fresh: true, action: AuditUserCreate, wantCode: connect.CodeInvalidArgument, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.CreateServerUser(ctx, connect.NewRequest(&apiv1.CreateServerUserRequest{ServerId: sid, Name: "deploy", Sudo: apiv1.SudoMode(42)}))
			return err
		}},
		{name: "modify lock", fresh: true, action: AuditUserModify, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.ModifyServerUser(ctx, connect.NewRequest(&apiv1.ModifyServerUserRequest{ServerId: sid, Name: "deploy", Locked: &yes, Comment: str("Deploy")}))
			return err
		}},
		{name: "modify protected", fresh: true, action: AuditUserModify, wantCode: connect.CodeFailedPrecondition, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.ModifyServerUser(ctx, connect.NewRequest(&apiv1.ModifyServerUserRequest{ServerId: sid, Name: "root", Locked: &yes}))
			return err
		}},
		{name: "sudo ok", fresh: true, action: AuditUserSudo, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.SetServerSudo(ctx, connect.NewRequest(&apiv1.SetServerSudoRequest{ServerId: sid, Name: "deploy", Mode: apiv1.SudoMode_SUDO_MODE_NOPASSWD}))
			return err
		}},
		{name: "sudo unspecified", fresh: true, action: AuditUserSudo, wantCode: connect.CodeInvalidArgument, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.SetServerSudo(ctx, connect.NewRequest(&apiv1.SetServerSudoRequest{ServerId: sid, Name: "deploy"}))
			return err
		}},
		{name: "sudo protected", fresh: true, action: AuditUserSudo, wantCode: connect.CodeFailedPrecondition, run: func(h *AccountHandler, ctx context.Context) error {
			_, err := h.SetServerSudo(ctx, connect.NewRequest(&apiv1.SetServerSudoRequest{ServerId: sid, Name: "root", Mode: apiv1.SudoMode_SUDO_MODE_NONE}))
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.noMFACfg {
				f.h.cfg.FreshMFAForUserChanges = false
			}
			err := tc.run(f.h, adminCtx(tc.fresh))
			if codeOf(err) != tc.wantCode {
				t.Fatalf("code %v (%v), want %v", codeOf(err), err, tc.wantCode)
			}
			e := f.audit.last()
			if e.Action != tc.action {
				t.Fatalf("audit action %q", e.Action)
			}
			wantRes := audit.ResultOK
			switch tc.wantCode {
			case 0:
			case connect.CodePermissionDenied:
				wantRes = audit.ResultDenied
			default:
				wantRes = audit.ResultError
			}
			if e.Result != wantRes {
				t.Fatalf("audit result %q, want %q", e.Result, wantRes)
			}
			if (tc.wantCode == 0) != (len(f.gw.ops) >= 1) {
				t.Fatalf("agent ops %v", f.gw.ops)
			}
			if tc.name == "create ok" && (len(f.gw.ops) != 2 || f.gw.ops[1].Op != "sudo") {
				t.Fatalf("sudo not set after create: %v", f.gw.ops)
			}
		})
	}
}

func TestListServerUsers(t *testing.T) {
	f := newFixture(t)
	ctx := adminCtx(true)
	res, err := f.h.ListServerUsers(ctx, connect.NewRequest(&apiv1.ListServerUsersRequest{ServerId: uuid.NewString()}))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(res.Msg.GetUsers()); n != 2 || res.Msg.GetUsers()[0].GetName() != "alice" || res.Msg.GetUsers()[0].GetSudo() != apiv1.SudoMode_SUDO_MODE_PASSWORD {
		t.Fatalf("users %v", res.Msg.GetUsers())
	}
	res, err = f.h.ListServerUsers(ctx, connect.NewRequest(&apiv1.ListServerUsersRequest{ServerId: uuid.NewString(), IncludeSystem: true}))
	if err != nil {
		t.Fatal(err)
	}
	var root *apiv1.ServerUser
	for _, u := range res.Msg.GetUsers() {
		if u.GetName() == "root" {
			root = u
		}
	}
	if root == nil || !root.GetProtected() {
		t.Fatalf("root not listed as protected: %v", res.Msg.GetUsers())
	}
	f.gw.connected = false
	if _, err := f.h.ListServerUsers(ctx, connect.NewRequest(&apiv1.ListServerUsersRequest{ServerId: uuid.NewString()})); codeOf(err) != connect.CodeUnavailable {
		t.Fatalf("offline: %v", err)
	}
}

func testLine(t *testing.T, comment string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := ssh.NewPublicKey(pub)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk))) + " " + comment
}

func TestListAuthorizedKeys(t *testing.T) {
	f := newFixture(t)
	pol := accounts.DefaultConfig().KeyPolicy()
	l1, l2 := testLine(t, "one"), testLine(t, "two")
	p1, _ := accounts.ParsePublicKey(l1, pol)
	p2, _ := accounts.ParsePublicKey(l2, pol)
	lib := uuid.New()
	f.keys.desired = []accounts.EffectiveKey{{Key: accounts.Key{ID: lib, Name: "lib one", Type: p1.Type, PublicKey: p1.Key(), Fingerprint: p1.Fingerprint, Comment: "one"}, Sources: []accounts.Source{accounts.SourceCluster}}}

	tests := []struct {
		name    string
		managed []string
		in      bool
	}{
		{"in sync", []string{l1}, true},
		{"extra key", []string{l1, l2}, false},
		{"missing key", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			observedKeysForTest = accounts.AuthorizedKeys{Foreign: []accounts.ObservedKey{{Type: "ssh-rsa", Fingerprint: "SHA256:x", Comment: "legacy", Line: ""}}}
			for _, l := range tc.managed {
				observedKeysForTest.Managed = append(observedKeysForTest.Managed, accounts.ObservedKey{Line: l})
			}
			res, err := f.h.ListAuthorizedKeys(adminCtx(true), connect.NewRequest(&apiv1.ListAuthorizedKeysRequest{ServerId: uuid.NewString(), User: "deploy"}))
			if err != nil {
				t.Fatal(err)
			}
			m := res.Msg
			if m.GetInSync() != tc.in {
				t.Fatalf("in_sync %v", m.GetInSync())
			}
			if len(m.GetForeign()) != 1 || m.GetForeign()[0].GetPublicKey() != "" {
				t.Fatalf("foreign %v", m.GetForeign())
			}
			for _, k := range m.GetManaged() {
				if k.GetFingerprint() == p1.Fingerprint && (k.GetKeyId() != lib.String() || k.GetKeyName() != "lib one" || k.GetPublicKey() == "") {
					t.Fatalf("library key not linked: %v", k)
				}
				if k.GetFingerprint() == p2.Fingerprint && k.GetKeyId() != "" {
					t.Fatalf("unknown key linked: %v", k)
				}
			}
			if len(m.GetDesired()) != 1 || m.GetDesired()[0].GetSources()[0] != apiv1.KeySource_KEY_SOURCE_CLUSTER || m.GetLastSyncedAt() == nil {
				t.Fatalf("desired %v", m.GetDesired())
			}
		})
	}
	if _, err := f.h.ListAuthorizedKeys(adminCtx(true), connect.NewRequest(&apiv1.ListAuthorizedKeysRequest{ServerId: uuid.NewString(), User: "../root"})); codeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad user: %v", err)
	}
}

func TestMapError(t *testing.T) {
	tests := []struct {
		err  error
		want connect.Code
	}{
		{&accounts.InvalidError{Err: errors.New("x")}, connect.CodeInvalidArgument},
		{errors.Join(errors.New("key"), accounts.ErrNotFound), connect.CodeNotFound},
		{accounts.ErrAlreadyExists, connect.CodeAlreadyExists},
		{accounts.ErrPrecondition, connect.CodeFailedPrecondition},
		{accounts.ErrNotConnected, connect.CodeUnavailable},
		{accounts.ErrUsersDisabled, connect.CodeFailedPrecondition},
		{&accounts.RejectedError{Reason: "denied by local policy: users"}, connect.CodeFailedPrecondition},
		{&accounts.RejectedError{Reason: "invalid parameters: name"}, connect.CodeInvalidArgument},
		{&accounts.RejectedError{Reason: "unsupported action"}, connect.CodeUnimplemented},
		{&accounts.ActionError{Msg: "user x already exists"}, connect.CodeAlreadyExists},
		{&accounts.ActionError{Msg: "user is protected by the local agent configuration"}, connect.CodeFailedPrecondition},
		{&accounts.ActionError{Canceled: true}, connect.CodeCanceled},
		{&accounts.ActionError{Msg: "boom"}, connect.CodeUnknown},
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{errors.New("db down"), connect.CodeInternal},
	}
	for _, tc := range tests {
		if got := connect.CodeOf(mapError(nil, tc.err)); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
}
