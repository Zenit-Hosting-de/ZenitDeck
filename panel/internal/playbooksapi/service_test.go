package playbooksapi

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/playbooks"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

type fakeBackend struct {
	err     error
	actor   playbooks.Actor
	target  rollout.Target
	runReq  playbooks.RunRequest
	created []byte
}

func (f *fakeBackend) List(context.Context) ([]playbooks.Playbook, error) {
	b, _ := playbooks.Builtins(playbooks.DefaultLimits())
	return b, f.err
}
func (f *fakeBackend) Get(_ context.Context, id uuid.UUID) (playbooks.Playbook, error) {
	b, _ := playbooks.Builtins(playbooks.DefaultLimits())
	return b[0], f.err
}
func (f *fakeBackend) Create(_ context.Context, a playbooks.Actor, raw []byte) (playbooks.Playbook, error) {
	f.actor, f.created = a, raw
	return playbooks.Playbook{ID: uuid.New()}, f.err
}
func (f *fakeBackend) Update(_ context.Context, a playbooks.Actor, _ uuid.UUID, raw []byte) (playbooks.Playbook, error) {
	return playbooks.Playbook{ID: uuid.New()}, f.err
}
func (f *fakeBackend) Delete(context.Context, playbooks.Actor, uuid.UUID) error { return f.err }
func (f *fakeBackend) Plan(_ context.Context, a playbooks.Actor, _ uuid.UUID, _ []byte, t rollout.Target, _ bool) (playbooks.RunView, error) {
	f.target = t
	return runView(), f.err
}
func (f *fakeBackend) Run(_ context.Context, _ playbooks.Actor, r playbooks.RunRequest) (uuid.UUID, error) {
	f.runReq = r
	return uuid.MustParse("00000000-0000-0000-0000-0000000000aa"), f.err
}
func (f *fakeBackend) ListRuns(context.Context, uuid.UUID, int) ([]playbooks.RunView, error) {
	return []playbooks.RunView{runView()}, f.err
}
func (f *fakeBackend) GetRun(context.Context, uuid.UUID) (playbooks.RunView, error) {
	v := runView()
	v.Steps = []sqlc.PlaybookRunStep{{ServerID: uuid.New(), ServerName: "web-1", StepID: "a", Kind: "service", Status: playbooks.StepFailedIgnored}}
	return v, f.err
}
func (f *fakeBackend) Config() playbooks.Config { return playbooks.DefaultConfig() }

func runView() playbooks.RunView {
	return playbooks.RunView{
		Row: sqlc.PlaybookRun{ID: uuid.New(), PlaybookName: "x", Status: playbooks.RunRunning, Params: []byte(`{}`),
			RolloutID: uuid.NullUUID{UUID: uuid.New(), Valid: true}, ExpiresAt: time.Now()},
		Plan: playbooks.Plan{Servers: []playbooks.PlannedServer{{ServerID: uuid.New(), ServerName: "web-1",
			Steps: []playbooks.PlannedStep{{StepID: "a", Kind: playbooks.KindService, Action: []byte(`{}`)}}}}},
	}
}

func ctxUser() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice", Role: auth.RoleAdmin})
}

func TestPolicy(t *testing.T) {
	p := Policy()
	tests := []struct {
		proc string
		role auth.Role
	}{
		{apiv1connect.PlaybookServiceListPlaybooksProcedure, auth.RoleReadonly},
		{apiv1connect.PlaybookServicePlanPlaybookProcedure, auth.RoleOperator},
		{apiv1connect.PlaybookServiceGetRunProcedure, auth.RoleReadonly},
		{apiv1connect.PlaybookServiceRunPlaybookProcedure, auth.RoleOperator},
		{apiv1connect.PlaybookServiceCreatePlaybookProcedure, auth.RoleAdmin},
		{apiv1connect.PlaybookServiceUpdatePlaybookProcedure, auth.RoleAdmin},
		{apiv1connect.PlaybookServiceDeletePlaybookProcedure, auth.RoleAdmin},
	}
	for _, tc := range tests {
		if p[tc.proc].MinRole != tc.role {
			t.Errorf("%s: %v, want %v", tc.proc, p[tc.proc].MinRole, tc.role)
		}
	}
	if len(p) != 9 {
		t.Fatalf("policy has %d entries, want 9", len(p))
	}
}

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		err  error
		code connect.Code
	}{
		{fmt.Errorf("%w: x", playbooks.ErrInvalid), connect.CodeInvalidArgument},
		{fmt.Errorf("%w: x", rollout.ErrInvalid), connect.CodeInvalidArgument},
		{fmt.Errorf("%w: x", playbooks.ErrNotFound), connect.CodeNotFound},
		{fmt.Errorf("%w: x", playbooks.ErrConflict), connect.CodeFailedPrecondition},
		{fmt.Errorf("%w: x", rollout.ErrConflict), connect.CodeFailedPrecondition},
		{errors.New("db down"), connect.CodeInternal},
	}
	for _, tc := range tests {
		s, _ := NewService(&fakeBackend{err: tc.err}, 10*time.Minute, nil)
		_, err := s.CreatePlaybook(ctxUser(), connect.NewRequest(&apiv1.CreatePlaybookRequest{DefinitionJson: "{}"}))
		if connect.CodeOf(err) != tc.code {
			t.Errorf("%v: code %v, want %v", tc.err, connect.CodeOf(err), tc.code)
		}
	}
}

func TestHandlers(t *testing.T) {
	ctx := ctxUser()
	fb := &fakeBackend{}
	s, _ := NewService(fb, 10*time.Minute, nil)
	lr, err := s.ListPlaybooks(ctx, connect.NewRequest(&apiv1.ListPlaybooksRequest{}))
	if err != nil || len(lr.Msg.Playbooks) == 0 || lr.Msg.SchemaJson == "" || !lr.Msg.Playbooks[0].Builtin {
		t.Fatalf("list: %v", err)
	}
	if _, err := s.CreatePlaybook(ctx, connect.NewRequest(&apiv1.CreatePlaybookRequest{DefinitionJson: `{"a":1}`})); err != nil {
		t.Fatal(err)
	}
	if fb.actor.Name != "alice" || string(fb.created) != `{"a":1}` {
		t.Fatalf("actor/definition not passed: %+v", fb.actor)
	}
	tests := []struct {
		name string
		call func() error
		code connect.Code
	}{
		{"get bad id", func() error {
			_, err := s.GetPlaybook(ctx, connect.NewRequest(&apiv1.GetPlaybookRequest{Id: "x"}))
			return err
		}, connect.CodeInvalidArgument},
		{"plan without target", func() error {
			_, err := s.PlanPlaybook(ctx, connect.NewRequest(&apiv1.PlanPlaybookRequest{PlaybookId: uuid.NewString()}))
			return err
		}, connect.CodeInvalidArgument},
		{"plan empty servers", func() error {
			_, err := s.PlanPlaybook(ctx, connect.NewRequest(&apiv1.PlanPlaybookRequest{PlaybookId: uuid.NewString(),
				Target: &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Servers{Servers: &apiv1.ServerIdList{}}}}))
			return err
		}, connect.CodeInvalidArgument},
		{"plan cluster", func() error {
			_, err := s.PlanPlaybook(ctx, connect.NewRequest(&apiv1.PlanPlaybookRequest{PlaybookId: uuid.NewString(),
				Target: &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{ClusterId: uuid.NewString(), Roles: []string{"web"}}}}}))
			return err
		}, codeOK},
		{"run", func() error {
			cpu := 80.0
			r, err := s.RunPlaybook(ctx, connect.NewRequest(&apiv1.RunPlaybookRequest{PlanId: uuid.NewString(), ConfirmName: "x",
				Strategy: &apiv1.RolloutStrategy{BatchSize: 2, HealthCheck: &apiv1.HealthCheck{RequireOnline: true, MaxCpuPercent: &cpu}}}))
			if err == nil && (r.Msg.RolloutId != "00000000-0000-0000-0000-0000000000aa" || fb.runReq.Strategy.BatchSize != 2 ||
				*fb.runReq.Strategy.HealthCheck.MaxCPUPercent != 80 || fb.runReq.ConfirmName != "x") {
				return errors.New("run request not converted")
			}
			return err
		}, codeOK},
		{"list runs limit", func() error {
			_, err := s.ListRuns(ctx, connect.NewRequest(&apiv1.ListPlaybookRunsRequest{Limit: 500}))
			return err
		}, connect.CodeInvalidArgument},
		{"get run", func() error {
			r, err := s.GetRun(ctx, connect.NewRequest(&apiv1.GetPlaybookRunRequest{Id: uuid.NewString()}))
			if err == nil && (len(r.Msg.Run.Steps) != 1 || r.Msg.Run.Plan == nil ||
				r.Msg.Run.Steps[0].Status != apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED_IGNORED ||
				r.Msg.Run.Status != apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_RUNNING) {
				return errors.New("run not converted")
			}
			return err
		}, codeOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if tc.code == codeOK {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if connect.CodeOf(err) != tc.code {
				t.Fatalf("code %v (%v), want %v", connect.CodeOf(err), err, tc.code)
			}
		})
	}
	if fb.target.ClusterID == nil || fb.target.Roles[0] != "web" {
		t.Fatalf("cluster target not converted: %+v", fb.target)
	}
}

const codeOK connect.Code = 0

func TestRunAuthorization(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	window := 10 * time.Minute
	admin := playbooks.RequirementFor([]playbooks.ActionKind{playbooks.KindService, playbooks.KindUser, playbooks.KindSudo})
	op := playbooks.RequirementFor([]playbooks.ActionKind{playbooks.KindService, playbooks.KindSSHKeys, playbooks.KindFirewall})
	if admin.MinRole != auth.RoleAdmin || !admin.FreshMFA || len(admin.Kinds) != 2 {
		t.Fatalf("user/sudo requirement: %+v", admin)
	}
	if op.MinRole != auth.RoleOperator || op.FreshMFA {
		t.Fatalf("operator requirement: %+v", op)
	}
	destructive := playbooks.Requirement{MinRole: auth.RoleOperator, FreshMFA: true}
	tests := []struct {
		name    string
		p       *auth.Principal
		req     playbooks.Requirement
		allowed bool
	}{
		{"no principal", nil, op, false},
		{"operator, operator steps", &auth.Principal{Role: auth.RoleOperator}, op, true},
		{"readonly, operator steps", &auth.Principal{Role: auth.RoleReadonly}, op, false},
		{"operator, destructive without MFA", &auth.Principal{Role: auth.RoleOperator}, destructive, false},
		{"operator, destructive with stale MFA", &auth.Principal{Role: auth.RoleOperator, MFA: true, MFAAt: now.Add(-time.Hour)}, destructive, false},
		{"operator, destructive with fresh MFA", &auth.Principal{Role: auth.RoleOperator, MFA: true, MFAAt: now.Add(-time.Minute)}, destructive, true},
		{"operator, user steps", &auth.Principal{Role: auth.RoleOperator, MFA: true, MFAAt: now}, admin, false},
		{"admin without fresh MFA", &auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Hour)}, admin, false},
		{"admin API token (no MFA)", &auth.Principal{Role: auth.RoleAdmin}, admin, false},
		{"admin with fresh MFA", &auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Minute)}, admin, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBackend{}
			s, err := NewService(fb, window, nil)
			if err != nil {
				t.Fatal(err)
			}
			s.now = func() time.Time { return now }
			ctx := context.Background()
			if tc.p != nil {
				ctx = auth.WithPrincipal(ctx, *tc.p)
			}
			if _, err := s.RunPlaybook(ctx, connect.NewRequest(&apiv1.RunPlaybookRequest{PlanId: uuid.NewString()})); err != nil {
				t.Fatal(err)
			}
			if fb.runReq.Authorize == nil {
				t.Fatal("no authorization check passed to the backend")
			}
			err = fb.runReq.Authorize(tc.req)
			if tc.allowed != (err == nil) {
				t.Fatalf("allowed=%v, err=%v", tc.allowed, err)
			}
			if err != nil {
				if !errors.Is(err, playbooks.ErrForbidden) {
					t.Fatalf("err %v does not wrap ErrForbidden", err)
				}
				if c := connect.CodeOf(s.mapErr("run", err)); c != connect.CodePermissionDenied {
					t.Fatalf("code %v", c)
				}
			}
		})
	}
	if _, err := NewService(&fakeBackend{}, 0, nil); err == nil {
		t.Fatal("zero fresh MFA window accepted")
	}
}

func TestPlanPlaybookAccessAndSanitization(t *testing.T) {
	fb := &fakeBackend{}
	s, err := NewService(fb, 10*time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := connect.NewRequest(&apiv1.PlanPlaybookRequest{
		PlaybookId: uuid.NewString(),
		Target:     &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Labels{Labels: &apiv1.LabelSelector{Match: map[string]string{"env": "prod"}}}},
	})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		code connect.Code
	}{
		{"no principal", context.Background(), connect.CodePermissionDenied},
		{"readonly", auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "viewer", Role: auth.RoleReadonly}), connect.CodePermissionDenied},
		{"operator", auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "op", Role: auth.RoleOperator}), codeOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.PlanPlaybook(tc.ctx, req)
			if tc.code == codeOK {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if connect.CodeOf(err) != tc.code {
				t.Fatalf("code = %v (%v), want %v", connect.CodeOf(err), err, tc.code)
			}
		})
	}
	// Label with NUL byte rejected.
	nulReq := connect.NewRequest(&apiv1.PlanPlaybookRequest{
		PlaybookId: uuid.NewString(),
		Target:     &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Labels{Labels: &apiv1.LabelSelector{Match: map[string]string{"env": "prod\x00"}}}},
	})
	opCtx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "op\x00name", Role: auth.RoleOperator})
	if _, err := s.PlanPlaybook(opCtx, nulReq); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("NUL label: code %v (%v), want InvalidArgument", connect.CodeOf(err), err)
	}
	if got := actor(opCtx).Name; got != "opname" {
		t.Fatalf("actor name = %q, want %q", got, "opname")
	}
}
