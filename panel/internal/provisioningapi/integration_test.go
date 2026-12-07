package provisioningapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioning"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "timescale/timescaledb:2.17.2-pg16",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("database container not available: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}
	return pool
}

const simToken = "K10simulated0123456789::server:0123456789abcdef"

// simAgent simulates the node agents of a k3s cluster.
type simAgent struct {
	mu        sync.Mutex
	ops       map[uuid.UUID][]kubedist.NodeOp
	version   map[uuid.UUID]string
	snapshots map[uuid.UUID][]kubedist.SnapshotInfo
}

func (a *simAgent) Connected(uuid.UUID) bool { return true }

func (a *simAgent) Run(_ context.Context, sid uuid.UUID, op kubedist.NodeOp, _ kubedist.RunMeta) (kubedist.OpResult, error) {
	if err := op.Validate(); err != nil {
		return kubedist.OpResult{}, err
	}
	if err := op.ValidateRuntime(); err != nil {
		return kubedist.OpResult{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ops[sid] = append(a.ops[sid], op)
	switch op.Kind {
	case kubedist.OpPreflight:
		return kubedist.OpResult{Preflight: []kubedist.PreflightItem{{Name: "swap", Status: kubedist.CheckStatusOK}}}, nil
	case kubedist.OpInstall, kubedist.OpUpgrade:
		a.version[sid] = op.Version
		return kubedist.OpResult{Version: op.Version}, nil
	case kubedist.OpReadJoinToken:
		return kubedist.OpResult{Token: simToken}, nil
	case kubedist.OpNodeStatus:
		v, ok := a.version[sid]
		return kubedist.OpResult{Status: &kubedist.LocalStatus{Installed: ok, Version: v, UnitState: "active", APIReady: true}}, nil
	case kubedist.OpEtcdSnapshot:
		name := fmt.Sprintf("%s-node-%d", op.Snapshot.Name, len(a.snapshots[sid])+1)
		a.snapshots[sid] = append(a.snapshots[sid], kubedist.SnapshotInfo{Name: name, Size: 1024})
		return kubedist.OpResult{CreatedName: name, Snapshots: a.snapshots[sid]}, nil
	case kubedist.OpEtcdSnapshotList:
		return kubedist.OpResult{Snapshots: append([]kubedist.SnapshotInfo(nil), a.snapshots[sid]...)}, nil
	case kubedist.OpApplyBootstrapManifest:
		return kubedist.OpResult{Message: "4 object(s) applied"}, nil
	case kubedist.OpUninstall:
		delete(a.version, sid)
	}
	return kubedist.OpResult{}, nil
}

func (a *simAgent) kinds(sid uuid.UUID) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, op := range a.ops[sid] {
		if op.Kind != kubedist.OpNodeStatus {
			out = append(out, string(op.Kind))
		}
	}
	return out
}

func (a *simAgent) op(sid uuid.UUID, kind kubedist.OpKind) kubedist.NodeOp {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, op := range a.ops[sid] {
		if op.Kind == kind {
			return op
		}
	}
	return kubedist.NodeOp{}
}

type simRenderer struct{ calls int }

func (r *simRenderer) RenderBootstrapManifest(_ context.Context, req provisioning.BootstrapRequest) ([]byte, error) {
	r.calls++
	return []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: zenitdeck-" + req.AgentMode + "\n"), nil
}

type simDeleter struct {
	mu    sync.Mutex
	nodes []string
}

func (d *simDeleter) DeleteNode(_ context.Context, _ uuid.UUID, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nodes = append(d.nodes, name)
	return nil
}

func inventory(t *testing.T, ip string) []byte {
	t.Helper()
	raw, err := protojson.Marshal(&agentv1.Inventory{OsId: "ubuntu", Arch: "amd64", CpuCount: 4, MemoryTotalBytes: 8 << 30,
		Interfaces: []*agentv1.NetworkInterface{{Name: "eth0", Addresses: []string{ip + "/24"}, Physical: true}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestIntegrationProvisioning drives create, snapshot, upgrade, sweep,
// remove and restore of a k3s cluster through the API handlers, the job
// engine and PostgreSQL with simulated node agents.
func TestIntegrationProvisioning(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	log := quietLog()

	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'root', 'x', 'admin')`, userID); err != nil {
		t.Fatal(err)
	}
	cp1, cp2, w1 := uuid.New(), uuid.New(), uuid.New()
	for i, s := range []struct {
		id   uuid.UUID
		name string
	}{{cp1, "cp-1"}, {cp2, "cp-2"}, {w1, "w-1"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status, inventory) VALUES ($1, $2, 'online', $3)`,
			s.id, s.name, inventory(t, fmt.Sprintf("192.0.2.%d", i+1))); err != nil {
			t.Fatal(err)
		}
	}

	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval.Duration = 100 * time.Millisecond
	jcfg.WatchPollInterval.Duration = 100 * time.Millisecond
	engine, err := jobs.New(pool, jcfg, log)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	kek, err := crypto.NewKEK(key)
	if err != nil {
		t.Fatal(err)
	}
	sealer := crypto.NewSealer(kek)
	ag := &simAgent{ops: map[uuid.UUID][]kubedist.NodeOp{}, version: map[uuid.UUID]string{}, snapshots: map[uuid.UUID][]kubedist.SnapshotInfo{}}
	rend, del := &simRenderer{}, &simDeleter{}
	cfg := provisioning.DefaultConfig()
	cfg.K3s.Versions = []string{"v1.30.5+k3s1", "v1.31.1+k3s1"}
	cfg.WaitPollInterval.Duration = 100 * time.Millisecond
	m, err := provisioning.New(cfg, provisioning.Deps{Pool: pool, Jobs: engine, Agent: ag, Sealer: sealer, Renderer: rend, Nodes: del, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Register(engine); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(pool, m, audit.New(pool, log), log, Options{FreshMFAWindow: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = engine.Run(runCtx); close(done) }()
	t.Cleanup(func() { stop(); <-done })

	uctx := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "root", Role: auth.RoleAdmin, MFA: true, MFAAt: time.Now()})
	wait := func(run *apiv1.ProvRun) *apiv1.ProvRun {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			r, err := svc.GetProvisioningRun(uctx, connect.NewRequest(&apiv1.GetProvisioningRunRequest{RunId: run.GetPlan().GetRunId()}))
			if err != nil {
				t.Fatal(err)
			}
			switch r.Msg.GetRun().GetStatus() {
			case apiv1.ProvRunStatus_PROV_RUN_STATUS_SUCCEEDED:
				return r.Msg.GetRun()
			case apiv1.ProvRunStatus_PROV_RUN_STATUS_FAILED, apiv1.ProvRunStatus_PROV_RUN_STATUS_CANCELED:
				b, _ := protojson.Marshal(r.Msg.GetRun())
				t.Fatalf("run failed: %s", b)
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("run did not finish")
		return nil
	}
	members := []*apiv1.ProvMember{
		{ServerId: cp1.String(), Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_CONTROL_PLANE},
		{ServerId: cp2.String(), Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_CONTROL_PLANE},
		{ServerId: w1.String(), Role: apiv1.ProvNodeRole_PROV_NODE_ROLE_WORKER},
	}
	cfgJSON := `{"version":"v1.30.5+k3s1","etcd_snapshots":{"schedule":"0 */6 * * *","retention":5}}`

	// Preflight and plan.
	pf, err := svc.PreflightCluster(uctx, connect.NewRequest(&apiv1.ProvPreflightClusterRequest{Distribution: "k3s", ConfigJson: cfgJSON, Members: members}))
	if err != nil || !pf.Msg.GetReport().GetOk() {
		t.Fatalf("preflight %v %v", pf, err)
	}
	plan, err := svc.PlanCreateCluster(uctx, connect.NewRequest(&apiv1.ProvPlanCreateClusterRequest{Name: "prod", Distribution: "k3s",
		ConfigJson: cfgJSON, Members: members}))
	if err != nil || plan.Msg.GetPlan() == nil {
		t.Fatalf("plan create %v %v", plan, err)
	}
	clusterID := plan.Msg.GetPlan().GetClusterId()
	// Same name again while the first plan is not confirmed: allowed (both
	// planned), confirming the second fails later.
	created, err := svc.CreateCluster(uctx, connect.NewRequest(&apiv1.ProvCreateClusterRequest{RunId: plan.Msg.GetPlan().GetRunId(), Confirm: true}))
	if err != nil || created.Msg.GetRun().GetJobId() == "" {
		t.Fatalf("create %v %v", created, err)
	}
	// Confirming twice fails.
	if _, err := svc.CreateCluster(uctx, connect.NewRequest(&apiv1.ProvCreateClusterRequest{RunId: plan.Msg.GetPlan().GetRunId(), Confirm: true})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("second confirm: %v", err)
	}
	run := wait(created.Msg.GetRun())
	for _, s := range run.GetPlan().GetSteps() {
		if s.GetStatus() != provisioning.StepSucceeded {
			t.Fatalf("step %s: %s", s.GetName(), s.GetStatus())
		}
	}
	if got := strings.Join(ag.kinds(cp1), ","); got != "preflight,preflight,install,read_join_token,apply_bootstrap_manifest" {
		t.Fatalf("cp-1 ops %s", got)
	}
	join := ag.op(cp2, kubedist.OpInstall)
	if join.Token != simToken || join.ServerURL != "https://192.0.2.1:6443" || join.ClusterInit {
		t.Fatalf("cp-2 join %+v", join)
	}
	if w := ag.op(w1, kubedist.OpInstall); w.Token != simToken || w.Install != nil {
		t.Fatalf("worker join %+v", w)
	}
	if rend.calls != 1 {
		t.Fatalf("renderer calls %d", rend.calls)
	}
	var state string
	var enc []byte
	var nodes int
	if err := pool.QueryRow(ctx, `SELECT p.state, p.secrets_enc, (SELECT count(*) FROM k8s_memberships WHERE k8s_cluster_id = p.cluster_id)
		FROM k8s_provisioning p WHERE p.cluster_id = $1`, clusterID).Scan(&state, &enc, &nodes); err != nil {
		t.Fatal(err)
	}
	if state != provisioning.StateActive || nodes != 3 {
		t.Fatalf("state %s nodes %d", state, nodes)
	}
	plain, err := sealer.Open(enc, []byte("k8s_provisioning:"+clusterID))
	if err != nil || !strings.Contains(string(plain), simToken) {
		t.Fatalf("stored token: %v", err)
	}
	if strings.Contains(string(enc), simToken) {
		t.Fatal("token stored in plain text")
	}
	var planJSON string
	if err := pool.QueryRow(ctx, `SELECT plan::text FROM k8s_provisioning_runs WHERE id = $1`, run.GetPlan().GetRunId()).Scan(&planJSON); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(planJSON, simToken) {
		t.Fatal("token in stored plan")
	}

	// On-demand snapshot.
	snap, err := svc.CreateSnapshot(uctx, connect.NewRequest(&apiv1.ProvCreateSnapshotRequest{ClusterId: clusterID}))
	if err != nil {
		t.Fatal(err)
	}
	wait(snap.Msg.GetRun())
	ls, err := svc.ListSnapshots(uctx, connect.NewRequest(&apiv1.ProvListSnapshotsRequest{ClusterId: clusterID}))
	if err != nil || len(ls.Msg.GetSnapshots()) != 1 || ls.Msg.GetSnapshots()[0].GetKind() != provisioning.SnapshotManual ||
		ls.Msg.GetSnapshots()[0].GetServerId() != cp1.String() {
		t.Fatalf("snapshots %v %v", ls, err)
	}
	manualSnap := ls.Msg.GetSnapshots()[0]

	// Upgrade.
	up, err := svc.PlanUpgrade(uctx, connect.NewRequest(&apiv1.ProvPlanUpgradeRequest{ClusterId: clusterID, TargetVersion: "v1.31.1+k3s1",
		Strategy: &apiv1.ProvRolloutStrategy{BatchSize: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	ur, err := svc.UpgradeCluster(uctx, connect.NewRequest(&apiv1.ProvUpgradeClusterRequest{RunId: up.Msg.GetPlan().GetRunId(), Confirm: true}))
	if err != nil {
		t.Fatal(err)
	}
	wait(ur.Msg.GetRun())
	var version string
	if err := pool.QueryRow(ctx, `SELECT version FROM k8s_clusters WHERE id = $1`, clusterID).Scan(&version); err != nil || version != "v1.31.1+k3s1" {
		t.Fatalf("version %q %v", version, err)
	}
	if _, err := svc.PlanUpgrade(uctx, connect.NewRequest(&apiv1.ProvPlanUpgradeRequest{ClusterId: clusterID, TargetVersion: "v1.30.5+k3s1",
		Strategy: &apiv1.ProvRolloutStrategy{BatchSize: 1}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("downgrade: %v", err)
	}

	// Sweep: the snapshot list of cp-1 now has manual + pre-upgrade; a
	// scheduled one appears, and a pruned one disappears.
	ag.mu.Lock()
	ag.snapshots[cp1] = append(ag.snapshots[cp1][1:], kubedist.SnapshotInfo{Name: "etcd-snapshot-cp-1-1", Size: 2048})
	ag.mu.Unlock()
	if _, err := pool.Exec(ctx, `UPDATE k8s_provisioning SET snapshots_synced_at = NULL`); err != nil {
		t.Fatal(err)
	}
	sw, err := m.Sweep(ctx)
	if err != nil || sw.SyncedClusters != 1 || sw.Pruned != 1 {
		t.Fatalf("sweep %+v %v", sw, err)
	}
	ls, _ = svc.ListSnapshots(uctx, connect.NewRequest(&apiv1.ProvListSnapshotsRequest{ClusterId: clusterID}))
	kinds := map[string]int{}
	for _, s := range ls.Msg.GetSnapshots() {
		kinds[s.GetKind()]++
	}
	if kinds[provisioning.SnapshotScheduled] != 1 || kinds[provisioning.SnapshotPreUpgrade] != 1 || kinds[provisioning.SnapshotManual] != 0 {
		t.Fatalf("synced snapshots %v", kinds)
	}
	if _, err := svc.RestoreSnapshot(uctx, connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: clusterID,
		SnapshotId: manualSnap.GetId(), PlanOnly: true})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("pruned snapshot: %v", err)
	}

	// Remove the worker (destructive: name + fresh MFA).
	rp, err := svc.PlanRemove(uctx, connect.NewRequest(&apiv1.ProvPlanRemoveRequest{ClusterId: clusterID, ServerIds: []string{w1.String()}}))
	if err != nil || !rp.Msg.GetPlan().GetDestructive() {
		t.Fatalf("plan remove %v %v", rp, err)
	}
	if _, err := svc.RemoveNodes(uctx, connect.NewRequest(&apiv1.ProvRemoveNodesRequest{RunId: rp.Msg.GetPlan().GetRunId(), Confirm: true,
		ConfirmName: "wrong"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("wrong name: %v", err)
	}
	rr, err := svc.RemoveNodes(uctx, connect.NewRequest(&apiv1.ProvRemoveNodesRequest{RunId: rp.Msg.GetPlan().GetRunId(), Confirm: true, ConfirmName: "prod"}))
	if err != nil {
		t.Fatal(err)
	}
	wait(rr.Msg.GetRun())
	if len(del.nodes) != 1 || del.nodes[0] != "w-1" {
		t.Fatalf("deleted nodes %v", del.nodes)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM k8s_memberships WHERE k8s_cluster_id = $1`, clusterID).Scan(&nodes); err != nil || nodes != 2 {
		t.Fatalf("memberships %d %v", nodes, err)
	}

	// Restore the scheduled snapshot of cp-1 (the init server).
	var schedID string
	for _, s := range ls.Msg.GetSnapshots() {
		if s.GetKind() == provisioning.SnapshotScheduled {
			schedID = s.GetId()
		}
	}
	rsp, err := svc.RestoreSnapshot(uctx, connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: clusterID, SnapshotId: schedID, PlanOnly: true}))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := svc.RestoreSnapshot(uctx, connect.NewRequest(&apiv1.ProvRestoreSnapshotRequest{ClusterId: clusterID,
		RunId: rsp.Msg.GetPlan().GetRunId(), Confirm: true, ConfirmName: "prod"}))
	if err != nil {
		t.Fatal(err)
	}
	wait(rs.Msg.GetRun())
	if r := ag.op(cp1, kubedist.OpEtcdRestore); r.Restore == nil || r.Restore.Snapshot != "etcd-snapshot-cp-1-1" {
		t.Fatalf("restore op %+v", r)
	}
	if got := strings.Join(ag.kinds(cp2), ","); !strings.HasSuffix(got, "stop,rejoin") {
		t.Fatalf("cp-2 ops %s", got)
	}

	// Audit trail.
	var audited int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action LIKE 'k8s.provision.%'`).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited < 12 {
		t.Fatalf("audit entries %d", audited)
	}
	var denied int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'k8s.provision.remove' AND result = 'denied'`).Scan(&denied); err != nil || denied != 1 {
		t.Fatalf("denied entries %d %v", denied, err)
	}
	var details []byte
	if err := pool.QueryRow(ctx, `SELECT details FROM audit_log WHERE action = 'k8s.provision.create' AND result = 'ok'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(details, &d); err != nil || d["job_id"] == nil {
		t.Fatalf("create audit details %s", details)
	}
}
