package provisioningapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioning"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *memAudit) Write(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *memAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return a.Write(ctx, e)
}

func (a *memAudit) last(t *testing.T) audit.Entry {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) == 0 {
		t.Fatal("no audit entry")
	}
	return a.entries[len(a.entries)-1]
}

// fakeBackend records calls and returns canned runs.
type fakeBackend struct {
	mu        sync.Mutex
	runs      map[uuid.UUID]provisioning.Run
	confirmed []uuid.UUID
	planErr   error
	report    clustertypes.PreflightReport
	lastIn    provisioning.CreateInput
}

func (f *fakeBackend) Config() provisioning.Config {
	c := provisioning.DefaultConfig()
	c.MaxNodes = 5
	return c
}

func (f *fakeBackend) Distributions() []provisioning.DistributionInfo {
	return []provisioning.DistributionInfo{{Name: "k3s", Versions: []string{"v1.31.1+k3s1"}, DefaultVersion: "v1.31.1+k3s1", ConfigSchema: []byte(`{}`)}}
}

func (f *fakeBackend) Preflight(context.Context, string, json.RawMessage, []provisioning.MemberInput) (clustertypes.PreflightReport, error) {
	return f.report, f.planErr
}

func (f *fakeBackend) newRun(op kubedist.Operation, destructive bool) provisioning.Run {
	r := provisioning.Run{ID: uuid.New(), ClusterID: uuid.New(), ClusterName: "prod", Distribution: "k3s", Operation: op,
		Status: provisioning.RunPlanned, Destructive: destructive, ExpiresAt: time.Now().Add(time.Hour),
		Plan: kubedist.Plan{Operation: op, Destructive: destructive, Summary: string(op) + " plan",
			Steps: []kubedist.Step{{Name: "s1", Batch: 1, Kind: kubedist.StepFinalize}}}}
	f.mu.Lock()
	f.runs[r.ID] = r
	f.mu.Unlock()
	return r
}

func (f *fakeBackend) PlanCreate(_ context.Context, in provisioning.CreateInput, _ provisioning.Actor) (provisioning.Run, clustertypes.PreflightReport, error) {
	f.mu.Lock()
	f.lastIn = in
	planErr, rep := f.planErr, f.report
	f.mu.Unlock()
	if planErr != nil {
		return provisioning.Run{}, rep, planErr
	}
	return f.newRun(kubedist.OperationCreate, false), rep, nil
}

func (f *fakeBackend) PlanJoin(context.Context, uuid.UUID, []provisioning.MemberInput, provisioning.Actor) (provisioning.Run, clustertypes.PreflightReport, error) {
	f.mu.Lock()
	planErr, rep := f.planErr, f.report
	f.mu.Unlock()
	if planErr != nil {
		return provisioning.Run{}, rep, planErr
	}
	return f.newRun(kubedist.OperationJoin, false), rep, nil
}

func (f *fakeBackend) PlanRemove(context.Context, uuid.UUID, []uuid.UUID, provisioning.Actor) (provisioning.Run, error) {
	return f.newRun(kubedist.OperationRemove, true), f.planErr
}

func (f *fakeBackend) PlanUpgrade(context.Context, uuid.UUID, string, provisioning.StrategyInput, provisioning.Actor) (provisioning.Run, error) {
	return f.newRun(kubedist.OperationUpgrade, false), f.planErr
}

func (f *fakeBackend) PlanBackup(context.Context, uuid.UUID, string, provisioning.Actor) (provisioning.Run, error) {
	return f.newRun(kubedist.OperationBackup, false), f.planErr
}

func (f *fakeBackend) PlanRestore(_ context.Context, cid, _ uuid.UUID, _ provisioning.Actor) (provisioning.Run, provisioning.Snapshot, error) {
	r := f.newRun(kubedist.OperationRestore, true)
	r.ClusterID = cid
	f.mu.Lock()
	f.runs[r.ID] = r
	f.mu.Unlock()
	return r, provisioning.Snapshot{Location: "local://x/y"}, f.planErr
}

func (f *fakeBackend) Confirm(_ context.Context, _ pgx.Tx, id uuid.UUID, op kubedist.Operation, _ provisioning.Actor) (provisioning.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return r, fmt.Errorf("%w: plan", provisioning.ErrNotFound)
	}
	if r.Operation != op {
		return r, provisioning.ErrInvalid
	}
	f.confirmed = append(f.confirmed, id)
	r.Status, r.JobID = provisioning.RunQueued, uuid.NullUUID{UUID: uuid.New(), Valid: true}
	return r, nil
}

func (f *fakeBackend) GetRun(_ context.Context, id uuid.UUID) (provisioning.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return r, fmt.Errorf("%w: run", provisioning.ErrNotFound)
	}
	return r, nil
}

func (f *fakeBackend) ListRuns(context.Context, uuid.NullUUID, int) ([]provisioning.Run, error) {
	return nil, errors.New("db down")
}

func (f *fakeBackend) GetCluster(_ context.Context, id uuid.UUID) (provisioning.Cluster, error) {
	return provisioning.Cluster{ID: id, Name: "prod"}, nil
}

func (f *fakeBackend) ListSnapshots(context.Context, uuid.UUID, int) ([]provisioning.Snapshot, error) {
	return []provisioning.Snapshot{{ID: uuid.New(), Name: "s", Storage: "local"}}, nil
}

func newTestService(t *testing.T) (*Service, *fakeBackend, *memAudit) {
	t.Helper()
	b := &fakeBackend{runs: map[uuid.UUID]provisioning.Run{}}
	al := &memAudit{}
	s, err := newService(b, al, quietLog(), Options{FreshMFAWindow: 5 * time.Minute},
		func(_ context.Context, fn func(pgx.Tx) error) error { return fn(nil) })
	if err != nil {
		t.Fatal(err)
	}
	return s, b, al
}

func userCtx(mfaAge time.Duration, mfa bool) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice", Role: auth.RoleAdmin,
		MFA: mfa, MFAAt: time.Now().Add(-mfaAge)})
}

func TestPolicyCoversService(t *testing.T) {
	p := Policy()
	sd := apiv1.File_zenitdeck_api_v1_provisioning_proto.Services().ByName("ProvisioningService")
	methods := sd.Methods()
	if len(p) != methods.Len() {
		t.Fatalf("policy has %d entries, service %d methods", len(p), methods.Len())
	}
	want := map[protoreflect.Name]auth.Role{
		"GetDistributions": auth.RoleReadonly, "ListSnapshots": auth.RoleReadonly, "GetProvisioningRun": auth.RoleReadonly,
		"ListProvisioningRuns": auth.RoleReadonly, "PreflightCluster": auth.RoleOperator, "PlanUpgrade": auth.RoleOperator,
		"UpgradeCluster": auth.RoleOperator, "CreateSnapshot": auth.RoleOperator, "PlanCreateCluster": auth.RoleAdmin,
		"CreateCluster": auth.RoleAdmin, "PlanJoin": auth.RoleAdmin, "JoinNodes": auth.RoleAdmin, "PlanRemove": auth.RoleAdmin,
		"RemoveNodes": auth.RoleAdmin, "RestoreSnapshot": auth.RoleAdmin,
	}
	for i := 0; i < methods.Len(); i++ {
		m := methods.Get(i)
		proc := "/" + string(sd.FullName()) + "/" + string(m.Name())
		a, ok := p[proc]
		if !ok {
			t.Fatalf("no policy for %s", proc)
		}
		if a.Public || a.AllowPending || a.MinRole != want[m.Name()] {
			t.Errorf("%s: %+v, want %s", proc, a, want[m.Name()])
		}
	}
}

func TestDestructiveConfirm(t *testing.T) {
	tests := []struct {
		name    string
		confirm bool
		cname   string
		mfa     bool
		mfaAge  time.Duration
		code    connect.Code
		result  string
	}{
		{"ok", true, "prod", true, time.Minute, 0, audit.ResultOK},
		{"confirm false", false, "prod", true, time.Minute, connect.CodeInvalidArgument, audit.ResultError},
		{"wrong name", true, "Prod", true, time.Minute, connect.CodeFailedPrecondition, audit.ResultDenied},
		{"no mfa", true, "prod", false, time.Minute, connect.CodePermissionDenied, audit.ResultDenied},
		{"stale mfa", true, "prod", true, time.Hour, connect.CodePermissionDenied, audit.ResultDenied},
	}
	for _, tt := range tests {
		for _, op := range []kubedist.Operation{kubedist.OperationRemove, kubedist.OperationRestore} {
			t.Run(tt.name+"/"+string(op), func(t *testing.T) {
				s, b, al := newTestService(t)
				run := b.newRun(op, true)
				ctx := userCtx(tt.mfaAge, tt.mfa)
				var err error
				if op == kubedist.OperationRemove {
					_, err = s.RemoveNodes(ctx, connect.NewRequest(&apiv1.ProvRemoveNodesRequest{RunId: run.ID.String(),
						Confirm: tt.confirm, ConfirmName: tt.cname}))
				} else {
					_, err = s.RestoreSnapshot(ctx, connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: run.ClusterID.String(),
						RunId: run.ID.String(), Confirm: tt.confirm, ConfirmName: tt.cname}))
				}
				if tt.code == 0 && err != nil || tt.code != 0 && connect.CodeOf(err) != tt.code {
					t.Fatalf("err %v, want %v", err, tt.code)
				}
				if got := len(b.confirmed) == 1; got != (tt.code == 0) {
					t.Fatalf("confirmed %v", b.confirmed)
				}
				e := al.last(t)
				if e.Result != tt.result || e.Actor != "alice" {
					t.Fatalf("audit %+v", e)
				}
				if tt.code == 0 && (e.Details["job_id"] == nil || e.TargetID != run.ClusterID.String()) {
					t.Fatalf("audit details %+v", e)
				}
			})
		}
	}
}

func TestConfirmGuards(t *testing.T) {
	s, b, _ := newTestService(t)
	ctx := userCtx(time.Minute, false)
	up := b.newRun(kubedist.OperationUpgrade, false)
	// Non-destructive confirm needs no MFA.
	if _, err := s.UpgradeCluster(ctx, connect.NewRequest(&apiv1.ProvUpgradeClusterRequest{RunId: up.ID.String(), Confirm: true})); err != nil {
		t.Fatal(err)
	}
	// A plan of another operation.
	if _, err := s.CreateCluster(ctx, connect.NewRequest(&apiv1.ProvCreateClusterRequest{RunId: up.ID.String(), Confirm: true})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("operation mismatch: %v", err)
	}
	// A destructive flag on the stored run is enforced even if the RPC has none.
	j := b.newRun(kubedist.OperationJoin, true)
	if _, err := s.JoinNodes(ctx, connect.NewRequest(&apiv1.ProvJoinNodesRequest{RunId: j.ID.String(), Confirm: true})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("destructive join: %v", err)
	}
	// Restore plan of another cluster.
	r := b.newRun(kubedist.OperationRestore, true)
	if _, err := s.RestoreSnapshot(userCtx(time.Minute, true), connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: uuid.NewString(),
		RunId: r.ID.String(), Confirm: true, ConfirmName: "prod"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("foreign restore plan: %v", err)
	}
	// Unknown run.
	if _, err := s.UpgradeCluster(ctx, connect.NewRequest(&apiv1.ProvUpgradeClusterRequest{RunId: uuid.NewString(), Confirm: true})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown run: %v", err)
	}
}

func TestInputValidation(t *testing.T) {
	cp := &apiv1.ProvMember{ServerId: uuid.NewString(), Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_CONTROL_PLANE}
	many := make([]*apiv1.ProvMember, 6)
	for i := range many {
		many[i] = &apiv1.ProvMember{ServerId: uuid.NewString(), Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_WORKER}
	}
	cfg := `{"version":"v1.31.1+k3s1"}`
	tests := []struct {
		name string
		req  *apiv1.ProvPlanCreateClusterRequest
	}{
		{"distribution", &apiv1.ProvPlanCreateClusterRequest{Name: "a", Distribution: "kubeadm", ConfigJson: cfg, Members: []*apiv1.ProvMember{cp}}},
		{"config not json", &apiv1.ProvPlanCreateClusterRequest{Name: "a", Distribution: "k3s", ConfigJson: "{", Members: []*apiv1.ProvMember{cp}}},
		{"config too large", &apiv1.ProvPlanCreateClusterRequest{Name: "a", Distribution: "k3s",
			ConfigJson: `{"x":"` + strings.Repeat("a", maxConfigJSON) + `"}`, Members: []*apiv1.ProvMember{cp}}},
		{"no members", &apiv1.ProvPlanCreateClusterRequest{Name: "a", Distribution: "k3s", ConfigJson: cfg}},
		{"too many members", &apiv1.ProvPlanCreateClusterRequest{Name: "a", Distribution: "k3s", ConfigJson: cfg, Members: many}},
		{"bad role", &apiv1.ProvPlanCreateClusterRequest{Name: "a", Distribution: "k3s", ConfigJson: cfg,
			Members: []*apiv1.ProvMember{{ServerId: uuid.NewString()}}}},
		{"bad server id", &apiv1.ProvPlanCreateClusterRequest{Name: "a", Distribution: "k3s", ConfigJson: cfg,
			Members: []*apiv1.ProvMember{{ServerId: "x", Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_WORKER}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, al := newTestService(t)
			if _, err := s.PlanCreateCluster(userCtx(0, true), connect.NewRequest(tt.req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("err %v", err)
			}
			if e := al.last(t); e.Result != audit.ResultError || e.Action != "k8s.provision.plan_create" {
				t.Fatalf("audit %+v", e)
			}
		})
	}
	s, _, _ := newTestService(t)
	ctx := userCtx(0, true)
	if _, err := s.CreateSnapshot(ctx, connect.NewRequest(&apiv1.ProvCreateSnapshotRequest{ClusterId: uuid.NewString(), Storage: "ftp"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("storage: %v", err)
	}
	if _, err := s.ListSnapshots(ctx, connect.NewRequest(&apiv1.ProvListSnapshotsRequest{ClusterId: uuid.NewString(), Limit: 501})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("limit: %v", err)
	}
	if _, err := s.PlanUpgrade(ctx, connect.NewRequest(&apiv1.ProvPlanUpgradeRequest{ClusterId: uuid.NewString()})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("target version: %v", err)
	}
	if _, err := s.PlanRemove(ctx, connect.NewRequest(&apiv1.ProvPlanRemoveRequest{ClusterId: uuid.NewString()})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("no servers: %v", err)
	}
	if _, err := s.GetProvisioningRun(ctx, connect.NewRequest(&apiv1.GetProvisioningRunRequest{RunId: "{" + uuid.NewString() + "}"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("braced id: %v", err)
	}
}

func TestPlanCreate(t *testing.T) {
	s, b, al := newTestService(t)
	ctx := userCtx(0, true)
	req := &apiv1.ProvPlanCreateClusterRequest{Name: "prod", Distribution: "k3s", ConfigJson: `{"version":"v1.31.1+k3s1"}`,
		Members:       []*apiv1.ProvMember{{ServerId: uuid.NewString(), Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_CONTROL_PLANE}},
		S3Credentials: &apiv1.ProvS3Credentials{AccessKey: "AKIDSECRET", SecretKey: "SUPERSECRET"}}
	res, err := s.PlanCreateCluster(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.GetPlan().GetOperation() != "create" || len(res.Msg.GetPlan().GetSteps()) != 1 || b.lastIn.S3SecretKey != "SUPERSECRET" {
		t.Fatalf("plan %v", res.Msg)
	}
	e := al.last(t)
	raw, _ := json.Marshal(e.Details)
	if e.Result != audit.ResultOK || strings.Contains(string(raw), "SUPERSECRET") || strings.Contains(string(raw), "AKIDSECRET") {
		t.Fatalf("audit leaks credentials or failed: %s", raw)
	}

	// Blocking preflight: response with the report, no plan, audited as error.
	b.report = clustertypes.PreflightReport{Checks: []clustertypes.PreflightCheck{{Name: "agent_online", OK: false, Blocking: true, Message: "offline"}}}
	b.planErr = &provisioning.PreflightError{Report: b.report}
	res, err = s.PlanCreateCluster(ctx, connect.NewRequest(req))
	if err != nil || res.Msg.GetPlan() != nil || res.Msg.GetReport().GetOk() || len(res.Msg.GetReport().GetChecks()) != 1 {
		t.Fatalf("preflight failure: %v %v", res, err)
	}
	if e := al.last(t); e.Result != audit.ResultError || e.Details["failed_checks"] == nil {
		t.Fatalf("audit %+v", e)
	}
}

func TestErrorMapping(t *testing.T) {
	s, _, _ := newTestService(t)
	tests := []struct {
		err  error
		code connect.Code
	}{
		{fmt.Errorf("%w: x", provisioning.ErrNotFound), connect.CodeNotFound},
		{fmt.Errorf("%w: x", provisioning.ErrInvalid), connect.CodeInvalidArgument},
		{fmt.Errorf("%w: x", provisioning.ErrPrecondition), connect.CodeFailedPrecondition},
		{&provisioning.PreflightError{}, connect.CodeFailedPrecondition},
		{fmt.Errorf("%w: x", provisioning.ErrConflict), connect.CodeAlreadyExists},
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{errors.New("pq: secret internals"), connect.CodeInternal},
	}
	for _, tt := range tests {
		err := s.mapErr("x", tt.err)
		if connect.CodeOf(err) != tt.code {
			t.Errorf("%v -> %v, want %v", tt.err, connect.CodeOf(err), tt.code)
		}
		if tt.code == connect.CodeInternal && strings.Contains(err.Error(), "secret") {
			t.Errorf("internal error leaked: %v", err)
		}
	}
	if _, err := s.ListProvisioningRuns(userCtx(0, true), connect.NewRequest(&apiv1.ListProvisioningRunsRequest{})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("list runs: %v", err)
	}
}

func TestCreateSnapshotAndReads(t *testing.T) {
	s, b, al := newTestService(t)
	ctx := userCtx(0, false)
	res, err := s.CreateSnapshot(ctx, connect.NewRequest(&apiv1.ProvCreateSnapshotRequest{ClusterId: uuid.NewString()}))
	if err != nil || res.Msg.GetRun().GetStatus() != apiv1.ProvRunStatus_PROV_RUN_STATUS_QUEUED || len(b.confirmed) != 1 {
		t.Fatalf("snapshot %v %v", res, err)
	}
	if e := al.last(t); e.Action != "k8s.provision.snapshot" || e.Details["storage"] != "local" || e.Result != audit.ResultOK {
		t.Fatalf("audit %+v", e)
	}
	d, err := s.GetDistributions(ctx, connect.NewRequest(&apiv1.ProvGetDistributionsRequest{}))
	if err != nil || len(d.Msg.GetDistributions()) != 1 || d.Msg.GetDistributions()[0].GetConfigSchemaJson() != "{}" {
		t.Fatalf("distributions %v %v", d, err)
	}
	ls, err := s.ListSnapshots(ctx, connect.NewRequest(&apiv1.ProvListSnapshotsRequest{ClusterId: uuid.NewString()}))
	if err != nil || len(ls.Msg.GetSnapshots()) != 1 {
		t.Fatalf("list %v %v", ls, err)
	}
	pr, err := s.RestoreSnapshot(userCtx(0, false), connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: uuid.NewString(),
		SnapshotId: uuid.NewString(), PlanOnly: true}))
	if err != nil || !pr.Msg.GetPlan().GetDestructive() || pr.Msg.GetRun() != nil {
		t.Fatalf("restore plan %v %v", pr, err)
	}
}

func TestHardeningAndConcurrency(t *testing.T) {
	// newService rejects nil inTx.
	if _, err := newService(&fakeBackend{}, &memAudit{}, quietLog(), Options{FreshMFAWindow: time.Minute}, nil); err == nil {
		t.Fatal("nil inTx must error")
	}

	s, b, al := newTestService(t)
	roCtx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "ro", Role: auth.RoleReadonly})
	opCtx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "op", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})
	cp := &apiv1.ProvMember{ServerId: uuid.NewString(), Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_CONTROL_PLANE}

	// RBAC defense-in-depth: readonly denied on operator/admin RPCs; operator denied on admin RPCs.
	if _, err := s.PreflightCluster(roCtx, connect.NewRequest(&apiv1.ProvPreflightClusterRequest{Distribution: "k3s", ConfigJson: `{}`, Members: []*apiv1.ProvMember{cp}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly preflight: %v", err)
	}
	if _, err := s.CreateSnapshot(roCtx, connect.NewRequest(&apiv1.ProvCreateSnapshotRequest{ClusterId: uuid.NewString()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly snapshot: %v", err)
	}
	if _, err := s.PlanUpgrade(roCtx, connect.NewRequest(&apiv1.ProvPlanUpgradeRequest{ClusterId: uuid.NewString(), TargetVersion: "v1"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly upgrade plan: %v", err)
	}
	if _, err := s.UpgradeCluster(roCtx, connect.NewRequest(&apiv1.ProvUpgradeClusterRequest{RunId: uuid.NewString(), Confirm: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly upgrade: %v", err)
	}
	if _, err := s.PlanCreateCluster(opCtx, connect.NewRequest(&apiv1.ProvPlanCreateClusterRequest{Name: "p", Distribution: "k3s", ConfigJson: `{}`, Members: []*apiv1.ProvMember{cp}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator plan create: %v", err)
	}
	if _, err := s.CreateCluster(opCtx, connect.NewRequest(&apiv1.ProvCreateClusterRequest{RunId: uuid.NewString(), Confirm: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator create: %v", err)
	}
	if _, err := s.PlanJoin(opCtx, connect.NewRequest(&apiv1.ProvPlanJoinRequest{ClusterId: uuid.NewString(), Members: []*apiv1.ProvMember{cp}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator plan join: %v", err)
	}
	if _, err := s.JoinNodes(opCtx, connect.NewRequest(&apiv1.ProvJoinNodesRequest{RunId: uuid.NewString(), Confirm: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator join: %v", err)
	}
	if _, err := s.PlanRemove(opCtx, connect.NewRequest(&apiv1.ProvPlanRemoveRequest{ClusterId: uuid.NewString(), ServerIds: []string{uuid.NewString()}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator plan remove: %v", err)
	}
	if _, err := s.RemoveNodes(opCtx, connect.NewRequest(&apiv1.ProvRemoveNodesRequest{RunId: uuid.NewString(), Confirm: true, ConfirmName: "prod"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator remove: %v", err)
	}
	if _, err := s.RestoreSnapshot(opCtx, connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: uuid.NewString(), SnapshotId: uuid.NewString(), PlanOnly: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator plan restore: %v", err)
	}
	if _, err := s.RestoreSnapshot(opCtx, connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: uuid.NewString(), RunId: uuid.NewString(), Confirm: true, ConfirmName: "prod"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator restore: %v", err)
	}

	// Non-dangerous API token refused on destructive confirm even with fresh MFAAt.
	run := b.newRun(kubedist.OperationRemove, true)
	run.Plan.Destructive = false // also verifies run.Destructive alone sets audit flag
	b.mu.Lock()
	b.runs[run.ID] = run
	b.mu.Unlock()
	tokCtx := auth.WithAPIToken(userCtx(0, true), auth.APITokenInfo{Dangerous: false})
	if _, err := s.RemoveNodes(tokCtx, connect.NewRequest(&apiv1.ProvRemoveNodesRequest{RunId: run.ID.String(), Confirm: true, ConfirmName: "prod"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("non-dangerous token allowed: %v", err)
	}
	if e := al.last(t); e.Result != audit.ResultDenied || e.Details["destructive"] != true {
		t.Fatalf("unexpected audit entry: %+v", e)
	}

	// Empty cluster name on stored destructive run fails closed.
	emptyRun := b.newRun(kubedist.OperationRemove, true)
	emptyRun.ClusterName = ""
	b.mu.Lock()
	b.runs[emptyRun.ID] = emptyRun
	b.mu.Unlock()
	if _, err := s.RemoveNodes(userCtx(0, true), connect.NewRequest(&apiv1.ProvRemoveNodesRequest{RunId: emptyRun.ID.String(), Confirm: true, ConfirmName: ""})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("empty cluster name must fail closed: %v", err)
	}

	// specInput rejects JSON non-objects and NUL bytes.
	for _, badCfg := range []string{"[]", "null", `"str"`, "123", "{\"a\":\"\x00\"}"} {
		if _, _, _, err := s.specInput("k3s", badCfg, []*apiv1.ProvMember{cp}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("specInput(%q) accepted: %v", badCfg, err)
		}
	}

	// clipMsg preserves valid UTF-8 and strips NUL when truncating multibyte input.
	clipped := clipMsg("a\x00\xff" + strings.Repeat("ä", 600))
	if !utf8.ValidString(clipped) || strings.ContainsRune(clipped, 0) || !strings.HasSuffix(clipped, "…") {
		t.Fatalf("clipMsg returned invalid output: valid=%v len=%d", utf8.ValidString(clipped), len(clipped))
	}

	// Concurrent requests under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := userCtx(0, true)
			for j := 0; j < 20; j++ {
				if _, err := s.PlanCreateCluster(ctx, connect.NewRequest(&apiv1.ProvPlanCreateClusterRequest{
					Name: "prod", Distribution: "k3s", ConfigJson: `{}`, Members: []*apiv1.ProvMember{cp},
				})); err != nil {
					t.Errorf("PlanCreateCluster: %v", err)
				}
				if _, err := s.ListSnapshots(ctx, connect.NewRequest(&apiv1.ProvListSnapshotsRequest{ClusterId: uuid.NewString()})); err != nil {
					t.Errorf("ListSnapshots: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
