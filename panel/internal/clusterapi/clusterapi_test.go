package clusterapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestPolicyCoversAllProcedures(t *testing.T) {
	pol := Policy()
	services := apiv1.File_zenitdeck_api_v1_clusters_proto.Services()
	n := 0
	for i := range services.Len() {
		sd := services.Get(i)
		for j := range sd.Methods().Len() {
			proc := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(j).Name())
			a, ok := pol[proc]
			if !ok {
				t.Errorf("no policy for %s", proc)
				continue
			}
			if a.Public || a.MinRole < auth.RoleReadonly {
				t.Errorf("%s must require at least the readonly role", proc)
			}
			n++
		}
	}
	if len(pol) != n {
		t.Errorf("policy has %d entries, services %d procedures", len(pol), n)
	}
	want := map[string]auth.Role{
		apiv1connect.LogicalClusterServiceDeleteClusterProcedure:  auth.RoleAdmin,
		apiv1connect.LogicalClusterServiceCreateClusterProcedure:  auth.RoleOperator,
		apiv1connect.LogicalClusterServiceReconcileProcedure:      auth.RoleOperator,
		apiv1connect.LogicalClusterServiceGetDriftReportProcedure: auth.RoleReadonly,
		apiv1connect.RolloutServiceWatchRolloutProcedure:          auth.RoleReadonly,
		apiv1connect.RolloutServiceStartRolloutProcedure:          auth.RoleOperator,
		apiv1connect.RolloutServiceAbortRolloutProcedure:          auth.RoleOperator,
		apiv1connect.MaintenanceServiceSetMaintenanceProcedure:    auth.RoleOperator,
		apiv1connect.MaintenanceServiceListMaintenanceProcedure:   auth.RoleReadonly,
	}
	for proc, role := range want {
		if pol[proc].MinRole != role {
			t.Errorf("%s: min role %v, want %v", proc, pol[proc].MinRole, role)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mod  func(*Config)
		ok   bool
	}{
		{"defaults", func(*Config) {}, true},
		{"no clusters", func(c *Config) { c.MaxClusters = 0 }, false},
		{"page sizes", func(c *Config) { c.DefaultPageSize = c.MaxPageSize + 1 }, false},
		{"metrics age", func(c *Config) { c.MetricsMaxAge.Duration = 0 }, false},
		{"stale", func(c *Config) { c.DriftStaleAfter.Duration = time.Second }, false},
		{"mfa window", func(c *Config) { c.FreshMFAWindow = 0 }, false},
		{"config bytes", func(c *Config) { c.MaxConfigBytes = 2 << 20 }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mod(&c)
			if err := c.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func code(err error) connect.Code {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return cerr.Code()
	}
	return 0
}

func TestTargetRoundTrip(t *testing.T) {
	cid, sid := uuid.New(), uuid.New()
	tests := []struct {
		name string
		in   *apiv1.RolloutTarget
		want rollout.Target
		err  bool
	}{
		{"cluster", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{ClusterId: cid.String(), Roles: []string{"web"}}}},
			rollout.Target{ClusterID: &cid, Roles: []string{"web"}}, false},
		{"servers", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Servers{Servers: &apiv1.ServerIdList{ServerIds: []string{sid.String()}}}},
			rollout.Target{ServerIDs: []uuid.UUID{sid}}, false},
		{"labels", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Labels{Labels: &apiv1.LabelSelector{Match: map[string]string{"env": "prod"}}}},
			rollout.Target{Labels: map[string]string{"env": "prod"}}, false},
		{"missing", &apiv1.RolloutTarget{}, rollout.Target{}, true},
		{"nil", nil, rollout.Target{}, true},
		{"bad cluster id", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{ClusterId: "x"}}}, rollout.Target{}, true},
		{"nil uuid", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{ClusterId: uuid.Nil.String()}}}, rollout.Target{}, true},
		{"empty servers", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Servers{Servers: &apiv1.ServerIdList{}}}, rollout.Target{}, true},
		{"duplicate servers", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Servers{Servers: &apiv1.ServerIdList{ServerIds: []string{sid.String(), sid.String()}}}}, rollout.Target{}, true},
		{"too many servers", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Servers{Servers: &apiv1.ServerIdList{ServerIds: []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}}}}, rollout.Target{}, true},
		{"empty labels", &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Labels{Labels: &apiv1.LabelSelector{}}}, rollout.Target{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := targetFromProto(tt.in, 2)
			if tt.err {
				if code(err) != connect.CodeInvalidArgument {
					t.Fatalf("err = %v, want invalid argument", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(targetToProto(got), tt.in) || !proto.Equal(targetToProto(tt.want), tt.in) {
				t.Fatalf("round trip: %v -> %+v -> %v", tt.in, got, targetToProto(got))
			}
		})
	}
}

func TestActionRoundTrip(t *testing.T) {
	cid, iid := uuid.New(), uuid.New()
	tests := []struct {
		name    string
		in      *apiv1.RolloutAction
		reboots bool
		err     bool
	}{
		{"install no reboot", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_InstallUpdates{InstallUpdates: &apiv1.InstallUpdatesAction{
			Mode: apiv1.InstallMode_INSTALL_MODE_SECURITY, Autoremove: true, RebootPolicy: apiv1.RebootPolicy_REBOOT_POLICY_NEVER}}}, false, false},
		{"install reboot if required", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_InstallUpdates{InstallUpdates: &apiv1.InstallUpdatesAction{
			Mode: apiv1.InstallMode_INSTALL_MODE_NAMES, Names: []string{"curl"}, RebootPolicy: apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED}}}, true, false},
		{"install without mode", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_InstallUpdates{InstallUpdates: &apiv1.InstallUpdatesAction{
			RebootPolicy: apiv1.RebootPolicy_REBOOT_POLICY_NEVER}}}, false, true},
		{"install without reboot policy", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_InstallUpdates{InstallUpdates: &apiv1.InstallUpdatesAction{
			Mode: apiv1.InstallMode_INSTALL_MODE_ALL}}}, false, true},
		{"restart", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_RestartUnit{RestartUnit: &apiv1.RestartUnitAction{Unit: "nginx.service"}}}, false, false},
		{"reconcile", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Reconcile{Reconcile: &apiv1.ReconcileAction{ClusterId: cid.String(), ItemIds: []string{iid.String()}}}}, false, false},
		{"reconcile bad item", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Reconcile{Reconcile: &apiv1.ReconcileAction{ClusterId: cid.String(), ItemIds: []string{"nope"}}}}, false, true},
		{"reboot", &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Reboot{Reboot: &apiv1.RebootAction{DelaySeconds: 30}}}, true, false},
		{"missing", &apiv1.RolloutAction{}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := actionFromProto(tt.in, 10)
			if tt.err {
				if code(err) != connect.CodeInvalidArgument {
					t.Fatalf("err = %v, want invalid argument", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.RebootsServers() != tt.reboots {
				t.Errorf("RebootsServers() = %v", got.RebootsServers())
			}
			if back := actionToProto(got); !proto.Equal(back, tt.in) {
				t.Fatalf("round trip: %v -> %v", tt.in, back)
			}
		})
	}
	if a, _ := actionFromProto(&apiv1.RolloutAction{Action: &apiv1.RolloutAction_InstallUpdates{InstallUpdates: &apiv1.InstallUpdatesAction{
		Mode: apiv1.InstallMode_INSTALL_MODE_ALL, RebootPolicy: apiv1.RebootPolicy_REBOOT_POLICY_ALWAYS}}}, 1); a.InstallUpdates.RebootPolicy != updates.RebootAlways {
		t.Fatalf("reboot policy = %q", a.InstallUpdates.RebootPolicy)
	}
}

func TestStrategyRoundTrip(t *testing.T) {
	cpu := 80.0
	in := &apiv1.RolloutStrategy{BatchSize: 3, MaxFailures: 1, PauseBetweenSeconds: 10,
		HealthCheck: &apiv1.HealthCheck{RequireOnline: true, UnitsActive: []string{"nginx.service"}, MaxCpuPercent: &cpu, WaitSeconds: 60}}
	got, err := strategyFromProto(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.BatchSize != 3 || got.HealthCheck.MaxCPUPercent == nil || *got.HealthCheck.MaxCPUPercent != 80 || got.HealthCheck.WaitSeconds != 60 {
		t.Fatalf("got %+v", got)
	}
	if back := strategyToProto(got); !proto.Equal(back, in) {
		t.Fatalf("round trip: %v", back)
	}
	// Without max_cpu_percent the optional field stays unset.
	got, _ = strategyFromProto(&apiv1.RolloutStrategy{HealthCheck: &apiv1.HealthCheck{}})
	if got.HealthCheck.MaxCPUPercent != nil {
		t.Fatal("max cpu set")
	}
	if _, err := strategyFromProto(&apiv1.RolloutStrategy{BatchSize: 1 << 31}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("err = %v", err)
	}
	if s, err := strategyFromProto(nil); err != nil || s.BatchSize != 0 {
		t.Fatalf("nil strategy = %+v, %v", s, err)
	}
}

func TestMembersFromProto(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	tests := []struct {
		name string
		in   []*apiv1.MemberSpec
		want int
		err  bool
	}{
		{"ok", []*apiv1.MemberSpec{{ServerId: a, Roles: []string{"web", "db"}}, {ServerId: b}}, 2, false},
		{"empty", nil, 0, false},
		{"duplicate", []*apiv1.MemberSpec{{ServerId: a}, {ServerId: a}}, 0, true},
		{"bad id", []*apiv1.MemberSpec{{ServerId: "x"}}, 0, true},
		{"bad role", []*apiv1.MemberSpec{{ServerId: a, Roles: []string{"Web Server"}}}, 0, true},
		{"too many", []*apiv1.MemberSpec{{ServerId: a}, {ServerId: b}, {ServerId: uuid.NewString()}}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := membersFromProto(tt.in, 2)
			if (err != nil) != tt.err {
				t.Fatalf("err = %v", err)
			}
			if err != nil && code(err) != connect.CodeInvalidArgument {
				t.Fatalf("code = %v", code(err))
			}
			if len(got) != tt.want {
				t.Fatalf("got %d members", len(got))
			}
			for _, m := range got {
				if m.Roles == nil {
					t.Fatal("roles must not be nil (NOT NULL column)")
				}
			}
		})
	}
}

func TestValidateTextAndNames(t *testing.T) {
	tests := []struct {
		in  string
		max int
		ok  bool
		out string
	}{
		{"  hello  ", 10, true, "hello"},
		{"multi\nline", 10, true, "multi\nline"},
		{"bell\a", 10, false, ""},
		{"\xff", 10, false, ""},
		{"toolong", 3, false, ""},
		{"äöü", 3, true, "äöü"},
	}
	for _, tt := range tests {
		got, err := validateText(tt.in, "description", tt.max)
		if (err == nil) != tt.ok || (tt.ok && got != tt.out) {
			t.Errorf("validateText(%q) = %q, %v", tt.in, got, err)
		}
	}
	for name, ok := range map[string]bool{"web": true, "prod-db.1": true, "-x": false, "a b": false, "": false} {
		if clusterNameRe.MatchString(name) != ok {
			t.Errorf("cluster name %q: want %v", name, ok)
		}
	}
	for name, ok := range map[string]bool{"ip forward": true, " x": false, "a/b": false} {
		if itemNameRe.MatchString(name) != ok {
			t.Errorf("item name %q: want %v", name, ok)
		}
	}
	if _, err := parseID("{"+uuid.NewString()+"}", "id"); err == nil {
		t.Error("non-canonical uuid accepted")
	}
}

func TestRolloutToProto(t *testing.T) {
	cid := uuid.New()
	now := time.Now()
	r := rollout.Rollout{ID: uuid.New(), Kind: rollout.KindRollout, Name: "x", Status: rollout.StatusPausedOnFailure,
		Target: rollout.Target{ClusterID: &cid}, Action: rollout.Action{Type: rollout.ActionRestartUnit, RestartUnit: &rollout.RestartUnit{Unit: "a.service"}},
		Strategy: rollout.Strategy{BatchSize: 2}, ClusterID: uuid.NullUUID{UUID: cid, Valid: true}, CurrentBatch: 1, TotalBatches: 2,
		Failures: 1, Plan: rollout.PlanInfo{Warnings: []string{"w"}}, CreatedAt: now,
		Steps: []rollout.Step{
			{ID: uuid.New(), Index: 0, Batch: 0, ServerName: "m", Status: rollout.StepSkipped},
			{ID: uuid.New(), Index: 1, Batch: 1, ServerName: "a", Status: rollout.StepSucceeded,
				Health: &rollout.HealthResult{Healthy: true, CheckedAt: now}, Result: []byte(`{"ok":true}`)},
			{ID: uuid.New(), Index: 2, Batch: 1, ServerName: "b", Status: rollout.StepFailed, Error: "boom"},
			{ID: uuid.New(), Index: 3, Batch: 2, ServerName: "c", Status: rollout.StepPending},
		}}
	p := rolloutToProto(r, nil)
	if p.GetStatus() != apiv1.RolloutStatus_ROLLOUT_STATUS_PAUSED_ON_FAILURE || p.GetStepsTotal() != 4 || p.GetStepsSucceeded() != 1 ||
		p.GetStepsFailed() != 1 || p.GetStepsSkipped() != 1 || p.GetClusterId() != cid.String() || len(p.GetWarnings()) != 1 {
		t.Fatalf("rollout = %v", p)
	}
	if len(p.GetBatches()) != 3 || len(p.GetBatches()[1].GetSteps()) != 2 || p.GetBatches()[2].GetIndex() != 2 {
		t.Fatalf("batches = %v", p.GetBatches())
	}
	s := p.GetBatches()[1].GetSteps()[0]
	if !s.GetHealth().GetHealthy() || s.GetResultJson() != `{"ok":true}` || s.GetStatus() != apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_SUCCEEDED {
		t.Fatalf("step = %v", s)
	}
	// List view: counts given, no batches.
	r.Steps = nil
	p = rolloutToProto(r, map[rollout.StepStatus]int{rollout.StepPending: 2, rollout.StepSucceeded: 1})
	if p.GetStepsTotal() != 3 || len(p.GetBatches()) != 0 {
		t.Fatalf("list view = %v", p)
	}
	for st := range statusToProto {
		if back, ok := statusFromProto(statusToProto[st]); !ok || back != st {
			t.Errorf("status %s does not round trip", st)
		}
	}
	if _, ok := statusFromProto(apiv1.RolloutStatus_ROLLOUT_STATUS_UNSPECIFIED); ok {
		t.Error("unspecified status accepted")
	}
}

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
	ctxErr  error
	hasDL   bool
	dlLeft  time.Duration
}

func (f *fakeAudit) Write(ctx context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	f.ctxErr = ctx.Err()
	if dl, ok := ctx.Deadline(); ok {
		f.hasDL = true
		f.dlLeft = time.Until(dl)
	}
	return f.err
}

func (f *fakeAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return f.Write(ctx, e)
}

func TestCheckRebootAllowed(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	reboot := rollout.Action{Type: rollout.ActionReboot, Reboot: &rollout.Reboot{}}
	restart := rollout.Action{Type: rollout.ActionRestartUnit, RestartUnit: &rollout.RestartUnit{Unit: "a.service"}}
	withTok := func(p auth.Principal, dangerous bool) context.Context {
		return auth.WithAPIToken(auth.WithPrincipal(context.Background(), p), auth.APITokenInfo{ID: uuid.New(), Dangerous: dangerous})
	}
	tests := []struct {
		name      string
		ctx       context.Context
		action    rollout.Action
		dryRun    bool
		requireAd bool
		want      connect.Code
		wantMsg   string
	}{
		{"operator restart", auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleOperator}), restart, false, true, 0, ""},
		{"operator reboot", auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleOperator}), reboot, false, true, connect.CodePermissionDenied, "admin role"},
		{"operator reboot dry run", auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleOperator}), reboot, true, true, 0, ""},
		{"admin without mfa", auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleAdmin}), reboot, false, true, connect.CodePermissionDenied, auth.FreshMFAMessage},
		{"admin stale mfa", auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Hour)}), reboot, false, true, connect.CodePermissionDenied, auth.FreshMFAMessage},
		{"admin fresh mfa", auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Minute)}), reboot, false, true, 0, ""},
		{"non-dangerous admin token with fresh mfa", withTok(auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Minute)}, false), reboot, false, true, connect.CodePermissionDenied, auth.FreshMFAMessage},
		{"dangerous admin token with fresh mfa", withTok(auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Minute)}, true), reboot, false, true, 0, ""},
		{"rule disabled", auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleOperator}), reboot, false, false, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fa := &fakeAudit{}
			rc := rollout.DefaultConfig()
			rc.RebootRequiresAdmin = tt.requireAd
			s := &Service{d: Deps{Audit: fa}, cfg: DefaultConfig(), rbCfg: rc, log: discard, now: func() time.Time { return now }}
			err := s.checkRebootAllowed(tt.ctx, tt.action, tt.dryRun)
			if code(err) != tt.want || (tt.wantMsg != "" && !strings.Contains(err.Error(), tt.wantMsg)) {
				t.Fatalf("err = %v, want code %v containing %q", err, tt.want, tt.wantMsg)
			}
			if tt.want != 0 && (len(fa.entries) != 1 || fa.entries[0].Result != audit.ResultDenied || fa.entries[0].Action != "rollout.start") {
				t.Fatalf("audit = %+v", fa.entries)
			}
			if tt.want == 0 && len(fa.entries) != 0 {
				t.Fatalf("unexpected audit %+v", fa.entries)
			}
		})
	}
	// Resume path audits under rollout.resume and fails closed on audit error.
	fa := &fakeAudit{err: errors.New("audit down")}
	s := &Service{d: Deps{Audit: fa}, cfg: DefaultConfig(), rbCfg: rollout.DefaultConfig(), log: discard, now: func() time.Time { return now }}
	err := s.checkRebootAllowedAction(auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleOperator}), "rollout.resume", reboot, false)
	if code(err) != connect.CodeInternal || len(fa.entries) != 1 || fa.entries[0].Action != "rollout.resume" {
		t.Fatalf("resume audit fail closed: err=%v entries=%+v", err, fa.entries)
	}
}

func TestDeleteClusterRBACAndFreshMFA(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	mk := func(p auth.Principal, tok *auth.APITokenInfo) context.Context {
		ctx := auth.WithPrincipal(context.Background(), p)
		if tok != nil {
			ctx = auth.WithAPIToken(ctx, *tok)
		}
		return ctx
	}
	tests := []struct {
		name     string
		ctx      context.Context
		wantCode connect.Code
		wantMsg  string
	}{
		{"readonly denied", mk(auth.Principal{Role: auth.RoleReadonly}, nil), connect.CodePermissionDenied, "admin role"},
		{"operator denied", mk(auth.Principal{Role: auth.RoleOperator, MFA: true, MFAAt: now}, nil), connect.CodePermissionDenied, "admin role"},
		{"admin without mfa denied", mk(auth.Principal{Role: auth.RoleAdmin}, nil), connect.CodePermissionDenied, auth.FreshMFAMessage},
		{"admin stale mfa denied", mk(auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Hour)}, nil), connect.CodePermissionDenied, auth.FreshMFAMessage},
		{"non-dangerous admin token denied", mk(auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now}, &auth.APITokenInfo{ID: uuid.New(), Dangerous: false}), connect.CodePermissionDenied, auth.FreshMFAMessage},
		{"dangerous admin token passes guard", mk(auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now}, &auth.APITokenInfo{ID: uuid.New(), Dangerous: true}), connect.CodeInvalidArgument, "invalid cluster id"},
		{"admin fresh mfa passes guard", mk(auth.Principal{Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Minute)}, nil), connect.CodeInvalidArgument, "invalid cluster id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fa := &fakeAudit{}
			s := &Service{d: Deps{Audit: fa}, cfg: DefaultConfig(), log: discard, now: func() time.Time { return now }}
			_, err := s.DeleteCluster(tt.ctx, connect.NewRequest(&apiv1.DeleteClusterRequest{ClusterId: "bad", ConfirmName: "c"}))
			if code(err) != tt.wantCode || !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("got %v, want %v containing %q", err, tt.wantCode, tt.wantMsg)
			}
			if len(fa.entries) != 1 || fa.entries[0].Action != "cluster.delete" || fa.entries[0].Result != audit.ResultDenied {
				t.Fatalf("audit = %+v", fa.entries)
			}
		})
	}
	// Audit failure must return CodeInternal (fail closed).
	fa := &fakeAudit{err: errors.New("audit down")}
	s := &Service{d: Deps{Audit: fa}, cfg: DefaultConfig(), log: discard, now: func() time.Time { return now }}
	if _, err := s.DeleteCluster(mk(auth.Principal{Role: auth.RoleOperator}, nil), connect.NewRequest(&apiv1.DeleteClusterRequest{ClusterId: "bad"})); code(err) != connect.CodeInternal {
		t.Fatalf("audit failure: got %v, want Internal", err)
	}
}

func TestRoleDefenseInDepthAndSanitization(t *testing.T) {
	ro := auth.WithPrincipal(context.Background(), auth.Principal{Role: auth.RoleReadonly, Username: "viewer"})
	fa := &fakeAudit{}
	s := &Service{d: Deps{Audit: fa}, cfg: DefaultConfig(), rbCfg: rollout.DefaultConfig(), log: discard, now: time.Now}
	calls := []struct {
		name string
		fn   func() error
	}{
		{"CreateCluster", func() error {
			_, err := s.CreateCluster(ro, connect.NewRequest(&apiv1.CreateClusterRequest{Name: "web\x00bad"}))
			return err
		}},
		{"UpdateCluster", func() error {
			_, err := s.UpdateCluster(ro, connect.NewRequest(&apiv1.UpdateClusterRequest{ClusterId: "x\x00"}))
			return err
		}},
		{"AddMembers", func() error {
			_, err := s.AddMembers(ro, connect.NewRequest(&apiv1.AddMembersRequest{}))
			return err
		}},
		{"RemoveMembers", func() error {
			_, err := s.RemoveMembers(ro, connect.NewRequest(&apiv1.RemoveMembersRequest{}))
			return err
		}},
		{"UpdateMemberRoles", func() error {
			_, err := s.UpdateMemberRoles(ro, connect.NewRequest(&apiv1.UpdateMemberRolesRequest{}))
			return err
		}},
		{"PutConfigItem", func() error {
			_, err := s.PutConfigItem(ro, connect.NewRequest(&apiv1.PutConfigItemRequest{}))
			return err
		}},
		{"DeleteConfigItem", func() error {
			_, err := s.DeleteConfigItem(ro, connect.NewRequest(&apiv1.DeleteConfigItemRequest{}))
			return err
		}},
		{"CheckDrift", func() error {
			_, err := s.CheckDrift(ro, connect.NewRequest(&apiv1.CheckDriftRequest{}))
			return err
		}},
		{"Reconcile", func() error {
			_, err := s.Reconcile(ro, connect.NewRequest(&apiv1.ReconcileRequest{}))
			return err
		}},
		{"StartRollout", func() error {
			_, err := s.StartRollout(ro, connect.NewRequest(&apiv1.StartRolloutRequest{}))
			return err
		}},
		{"PauseRollout", func() error {
			_, err := s.PauseRollout(ro, connect.NewRequest(&apiv1.PauseRolloutRequest{}))
			return err
		}},
		{"ResumeRollout", func() error {
			_, err := s.ResumeRollout(ro, connect.NewRequest(&apiv1.ResumeRolloutRequest{}))
			return err
		}},
		{"AbortRollout", func() error {
			_, err := s.AbortRollout(ro, connect.NewRequest(&apiv1.AbortRolloutRequest{}))
			return err
		}},
		{"SetMaintenance", func() error {
			_, err := s.SetMaintenance(ro, connect.NewRequest(&apiv1.SetMaintenanceRequest{}))
			return err
		}},
		{"ClearMaintenance", func() error {
			_, err := s.ClearMaintenance(ro, connect.NewRequest(&apiv1.ClearMaintenanceRequest{}))
			return err
		}},
	}
	for _, tc := range calls {
		if err := tc.fn(); code(err) != connect.CodePermissionDenied {
			t.Errorf("%s: got %v, want PermissionDenied", tc.name, err)
		}
	}
	if len(fa.entries) != len(calls) {
		t.Fatalf("audits = %d, want %d", len(fa.entries), len(calls))
	}
	if name, _ := fa.entries[0].Details["name"].(string); strings.ContainsRune(name, 0) {
		t.Errorf("NUL byte leaked into CreateCluster audit name: %q", name)
	}
	if strings.ContainsRune(fa.entries[1].TargetID, 0) {
		t.Errorf("NUL byte leaked into UpdateCluster audit TargetID: %q", fa.entries[1].TargetID)
	}
}

func TestFailAuditResult(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{invalidf("bad"), audit.ResultDenied},
		{notFound("cluster"), audit.ResultDenied},
		{connect.NewError(connect.CodeInternal, errors.New("internal error")), audit.ResultError},
		{errors.New("plain"), audit.ResultError},
	}
	for _, tt := range tests {
		fa := &fakeAudit{}
		s := &Service{d: Deps{Audit: fa}, log: discard}
		_ = s.fail(context.Background(), audit.Entry{Action: "x"}, tt.err)
		if len(fa.entries) != 1 || fa.entries[0].Result != tt.want {
			t.Errorf("fail(%v): %+v", tt.err, fa.entries)
		}
	}
	// Fail-closed: audit write error returns CodeInternal and uses WithoutCancel + 5s timeout.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	fa := &fakeAudit{err: errors.New("db down")}
	s := &Service{d: Deps{Audit: fa}, log: discard}
	if err := s.fail(cctx, audit.Entry{Action: "x"}, invalidf("bad")); code(err) != connect.CodeInternal {
		t.Fatalf("audit failure: got %v, want Internal", err)
	}
	if fa.ctxErr != nil || !fa.hasDL || fa.dlLeft <= 0 || fa.dlLeft > 6*time.Second {
		t.Fatalf("audit ctx: err=%v hasDL=%v left=%v", fa.ctxErr, fa.hasDL, fa.dlLeft)
	}
}
