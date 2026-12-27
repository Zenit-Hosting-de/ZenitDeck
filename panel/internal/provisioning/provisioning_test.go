package provisioning

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/testpg"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mut     func(*Config)
		wantErr string
	}{
		{"defaults", func(*Config) {}, ""},
		{"versions", func(c *Config) {
			c.K3s.Versions = []string{"v1.30.4+k3s1", "v1.31.1+k3s1"}
			c.RKE2.Versions = []string{"v1.31.1+rke2r1"}
		}, ""},
		{"rke2 version in k3s list", func(c *Config) { c.K3s.Versions = []string{"v1.31.1+rke2r1"} }, "k3s"},
		{"garbage version", func(c *Config) { c.RKE2.Versions = []string{"latest"} }, "rke2"},
		{"plan ttl too short", func(c *Config) { c.PlanTTL.Duration = time.Second }, "plan_ttl"},
		{"run timeout too long", func(c *Config) { c.RunTimeout.Duration = 100 * time.Hour }, "run_timeout"},
		{"poll interval zero", func(c *Config) { c.WaitPollInterval.Duration = 0 }, "wait_poll_interval"},
		{"sweep interval zero", func(c *Config) { c.SweepInterval.Duration = 0 }, "sweep_interval"},
		{"max syncs", func(c *Config) { c.MaxSyncsPerSweep = 0 }, "max_syncs_per_sweep"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mut(&c)
			err := c.Validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("error %v, want %q", err, tt.wantErr)
			}
		})
	}
	// Options separates the versions per distribution.
	c := DefaultConfig()
	c.K3s.Versions, c.RKE2.Versions = []string{"v1.31.1+k3s1"}, []string{"v1.31.1+rke2r1"}
	if o := c.Options(kubedist.TypeRKE2); len(o.Versions) != 1 || o.Versions[0] != "v1.31.1+rke2r1" {
		t.Fatalf("rke2 options %v", o.Versions)
	}
}

func TestInventoryAddress(t *testing.T) {
	itf := func(physical bool, addrs ...string) *agentv1.NetworkInterface {
		return &agentv1.NetworkInterface{Name: "x", Addresses: addrs, Physical: physical}
	}
	tests := []struct {
		name string
		inv  *agentv1.Inventory
		want string
	}{
		{"physical ipv4 wins", &agentv1.Inventory{Hostname: "h", Interfaces: []*agentv1.NetworkInterface{
			itf(false, "10.42.0.1/24"), itf(true, "2a01:4f8::1/64", "192.0.2.10/24")}}, "192.0.2.10"},
		{"ipv6 when only ipv6", &agentv1.Inventory{Interfaces: []*agentv1.NetworkInterface{itf(true, "2a01:4f8::1/64", "fe80::1/64")}}, "2a01:4f8::1"},
		{"skip loopback and link local", &agentv1.Inventory{Hostname: "node-1", Interfaces: []*agentv1.NetworkInterface{
			itf(true, "127.0.0.1/8", "169.254.1.1/16", "fe80::1/64", "garbage")}}, "node-1"},
		{"virtual when nothing else", &agentv1.Inventory{Interfaces: []*agentv1.NetworkInterface{itf(false, "10.0.0.5")}}, "10.0.0.5"},
		{"empty", &agentv1.Inventory{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := InventoryAddress(tt.inv); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSnapshotKindAndStates(t *testing.T) {
	for name, want := range map[string]string{
		"manual-node-1-1700000000":       SnapshotManual,
		"pre-upgrade-node-1-1700000000":  SnapshotPreUpgrade,
		"etcd-snapshot-node-1-170000000": SnapshotScheduled,
	} {
		if got := snapshotKind(name); got != want {
			t.Errorf("snapshotKind(%q) = %q, want %q", name, got, want)
		}
	}
	tests := []struct {
		op             kubedist.Operation
		during, failed string
	}{
		{kubedist.OperationCreate, StateProvisioning, StateFailed},
		{kubedist.OperationJoin, StateChanging, StateActive},
		{kubedist.OperationRemove, StateChanging, StateActive},
		{kubedist.OperationUpgrade, StateUpgrading, StateActive},
		{kubedist.OperationRestore, StateRestoring, StateFailed},
		{kubedist.OperationBackup, "", StateActive},
	}
	for _, tt := range tests {
		if d, f := stateDuring(tt.op), stateAfterFailure(tt.op); d != tt.during || f != tt.failed {
			t.Errorf("%s: during %q after failure %q", tt.op, d, f)
		}
	}
}

func TestCheckCreds(t *testing.T) {
	tests := []struct {
		name   string
		hasS3  bool
		ak, sk string
		ok     bool
	}{
		{"no s3", false, "", "", true},
		{"s3 with creds", true, "AK", "SK", true},
		{"s3 without secret", true, "AK", "", false},
		{"creds without s3", false, "AK", "SK", false},
		{"newline", true, "AK\n", "SK", false},
		{"too long", true, strings.Repeat("a", 257), "SK", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkCreds(tt.hasS3, tt.ak, tt.sk)
			if (err == nil) != tt.ok {
				t.Fatalf("err %v", err)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("not ErrInvalid: %v", err)
			}
		})
	}
}

func TestClip(t *testing.T) {
	if got := clip("a\x00b\nc", 10); got != "abc" {
		t.Fatalf("control characters: %q", got)
	}
	if got := clip("äöüß", 2); got != "äö…" {
		t.Fatalf("runes: %q", got)
	}
}

const token = "K10abcdef0123456789::server:abcdef0123456789"

func TestToAction(t *testing.T) {
	s3 := &kubedist.S3Target{Endpoint: "s3.example.com", Bucket: "snaps", AccessKey: "AK", SecretKey: "SK"}
	tests := []struct {
		name  string
		op    kubedist.NodeOp
		check func(t *testing.T, a *agentv1.KubernetesAction)
	}{
		{"install server init", kubedist.NodeOp{Kind: kubedist.OpInstall, Distribution: "k3s", Version: "v1.31.1+k3s1",
			Role: kubedist.RoleControlPlane, NodeName: "cp-1", ClusterInit: true,
			Install: &kubedist.InstallConfig{CNI: "flannel", Ingress: "none", StorageClass: "none"}},
			func(t *testing.T, a *agentv1.KubernetesAction) {
				is := a.GetInstallServer()
				if is == nil || !is.GetClusterInit() || is.GetToken() != "" || is.GetVersion() != "v1.31.1+k3s1" {
					t.Fatalf("install server %v", is)
				}
				if dc := is.GetConfig().GetDisable(); !contains(dc, "traefik") || !contains(dc, "local-storage") {
					t.Fatalf("disabled components %v", dc)
				}
			}},
		{"install agent join", kubedist.NodeOp{Kind: kubedist.OpInstall, Distribution: "rke2", Version: "v1.31.1+rke2r1",
			Role: kubedist.RoleWorker, NodeName: "w-1", ServerURL: "https://192.0.2.1:9345", Token: token},
			func(t *testing.T, a *agentv1.KubernetesAction) {
				ia := a.GetInstallAgent()
				if ia == nil || ia.GetToken() != token || ia.GetServerUrl() != "https://192.0.2.1:9345" ||
					ia.GetDistribution() != agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_RKE2 {
					t.Fatalf("install agent %v", ia)
				}
			}},
		{"snapshot s3", kubedist.NodeOp{Kind: kubedist.OpEtcdSnapshot, Distribution: "k3s",
			Snapshot: &kubedist.SnapshotParams{Name: "manual", Storage: kubedist.StorageS3, S3: s3}},
			func(t *testing.T, a *agentv1.KubernetesAction) {
				es := a.GetEtcdSnapshot()
				if es == nil || es.GetName() != "manual" || es.GetS3().GetBucket() != "snaps" || es.GetS3().GetSecretKey() != "SK" {
					t.Fatalf("snapshot %v", es)
				}
			}},
		{"restore", kubedist.NodeOp{Kind: kubedist.OpEtcdRestore, Distribution: "k3s",
			Restore: &kubedist.RestoreParams{Storage: kubedist.StorageLocal, Snapshot: "manual-cp-1-1700000000"}},
			func(t *testing.T, a *agentv1.KubernetesAction) {
				r := a.GetEtcdRestore()
				if r == nil || r.GetMode() != agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_RESTORE || r.GetSnapshot() != "manual-cp-1-1700000000" {
					t.Fatalf("restore %v", r)
				}
			}},
		{"rejoin", kubedist.NodeOp{Kind: kubedist.OpRejoin, Distribution: "k3s"},
			func(t *testing.T, a *agentv1.KubernetesAction) {
				if a.GetEtcdRestore().GetMode() != agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_REJOIN {
					t.Fatalf("rejoin %v", a)
				}
			}},
		{"stop", kubedist.NodeOp{Kind: kubedist.OpStop, Distribution: "k3s"},
			func(t *testing.T, a *agentv1.KubernetesAction) {
				if a.GetServiceControl().GetOperation() != agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_STOP {
					t.Fatalf("stop %v", a)
				}
			}},
		{"bootstrap", kubedist.NodeOp{Kind: kubedist.OpApplyBootstrapManifest, Distribution: "k3s", Manifest: []byte("kind: Namespace")},
			func(t *testing.T, a *agentv1.KubernetesAction) {
				if string(a.GetApplyBootstrapManifest().GetYaml()) != "kind: Namespace" {
					t.Fatalf("bootstrap %v", a)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := ToAction(tt.op)
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, a)
		})
	}
	if _, err := ToAction(kubedist.NodeOp{Kind: "bogus"}); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

type fakeExecutor struct {
	connected bool
	req       *gateway.Request
	res       *agentv1.ActionResult
	err       error
}

func (f *fakeExecutor) IsConnected(uuid.UUID) bool { return f.connected }

func (f *fakeExecutor) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	f.req = &r
	return f.res, f.err
}

func TestGatewayAgent(t *testing.T) {
	sid := uuid.New()
	ok := agentv1.ResultStatus_RESULT_STATUS_OK
	tests := []struct {
		name     string
		op       kubedist.NodeOp
		res      *agentv1.ActionResult
		executed bool
		wantErr  string
		check    func(t *testing.T, r kubedist.OpResult)
	}{
		{"join token", kubedist.NodeOp{Kind: kubedist.OpReadJoinToken, Distribution: "k3s"},
			&agentv1.ActionResult{Status: ok, Result: &agentv1.ActionResult_KubernetesJoinToken{KubernetesJoinToken: &agentv1.KubernetesJoinToken{Token: token}}},
			true, "", func(t *testing.T, r kubedist.OpResult) {
				if r.Token != token {
					t.Fatalf("token %q", r.Token)
				}
			}},
		{"node status", kubedist.NodeOp{Kind: kubedist.OpNodeStatus, Distribution: "k3s"},
			&agentv1.ActionResult{Status: ok, Result: &agentv1.ActionResult_KubernetesNodeStatus{KubernetesNodeStatus: &agentv1.KubernetesNodeStatus{
				Installed: true, Role: agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER, UnitState: "active", ApiReady: true}}},
			true, "", func(t *testing.T, r kubedist.OpResult) {
				if r.Status == nil || !r.Status.Ready(kubedist.RoleControlPlane) {
					t.Fatalf("status %+v", r.Status)
				}
			}},
		{"snapshot without created name", kubedist.NodeOp{Kind: kubedist.OpEtcdSnapshot, Distribution: "k3s",
			Snapshot: &kubedist.SnapshotParams{Name: "manual", Storage: kubedist.StorageLocal}},
			&agentv1.ActionResult{Status: ok, Result: &agentv1.ActionResult_KubernetesEtcdSnapshots{KubernetesEtcdSnapshots: &agentv1.KubernetesEtcdSnapshots{}}},
			true, "no created snapshot", nil},
		{"wrong result type", kubedist.NodeOp{Kind: kubedist.OpReadJoinToken, Distribution: "k3s"},
			&agentv1.ActionResult{Status: ok}, true, "no result", nil},
		{"agent error", kubedist.NodeOp{Kind: kubedist.OpUninstall, Distribution: "k3s"},
			&agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "boom"}, true, "agent: boom", nil},
		{"join without token is not sent", kubedist.NodeOp{Kind: kubedist.OpInstall, Distribution: "k3s", Version: "v1.31.1+k3s1",
			Role: kubedist.RoleWorker, NodeName: "w-1", ServerURL: "https://192.0.2.1:6443"}, nil, false, "token", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ex := &fakeExecutor{connected: true, res: tt.res}
			a := NewGatewayAgent(ex)
			r, err := a.Run(context.Background(), sid, tt.op, kubedist.RunMeta{RequestedBy: "alice", AuditID: "run-1"})
			if (ex.req != nil) != tt.executed {
				t.Fatalf("executed = %t", ex.req != nil)
			}
			if ex.req != nil {
				env := &agentv1.ActionEnvelope{}
				ex.req.Set(env)
				if env.GetKubernetes() == nil || ex.req.AgentID != sid || ex.req.AuditID != "run-1" {
					t.Fatalf("envelope %v", env)
				}
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, r)
		})
	}
	if !NewGatewayAgent(&fakeExecutor{connected: true}).Connected(sid) {
		t.Fatal("connected")
	}
}

func TestIntegrationRecoverOrphaned(t *testing.T) {
	pool := testpg.Pool(t, testpg.AllowOutOfOrder())
	ctx := context.Background()
	m := &Manager{
		cfg: DefaultConfig(),
		d:   Deps{Pool: pool, Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		q:   sqlc.New(pool),
		now: time.Now,
	}

	mkCluster := func(name, state, errMsg string) uuid.UUID {
		t.Helper()
		id, _ := uuid.NewV7()
		if _, err := pool.Exec(ctx, `INSERT INTO k8s_clusters (id, name, origin, distribution, version, agent_mode, status) VALUES ($1, $2, 'provisioned', 'k3s', 'v1.31.1+k3s1', 'full', 'pending')`, id, name); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO k8s_provisioning (cluster_id, distribution, spec, state, error) VALUES ($1, 'k3s', '{}', $2, $3)`, id, state, errMsg); err != nil {
			t.Fatal(err)
		}
		return id
	}
	mkJob := func(state, errMsg string) uuid.UUID {
		t.Helper()
		id, _ := uuid.NewV7()
		if _, err := pool.Exec(ctx, `INSERT INTO jobs (id, kind, state, error) VALUES ($1, 'k8s.provision', $2, $3)`, id, state, errMsg); err != nil {
			t.Fatal(err)
		}
		return id
	}
	mkRun := func(cid uuid.UUID, name, op, status string, jobID uuid.NullUUID, secrets []byte) uuid.UUID {
		t.Helper()
		id, _ := uuid.NewV7()
		if _, err := pool.Exec(ctx, `INSERT INTO k8s_provisioning_runs (id, cluster_id, cluster_name, distribution, operation, status, plan, secrets_enc, job_id, expires_at)
			VALUES ($1, $2, $3, 'k3s', $4, $5, '{}', $6, $7, now() + interval '1 hour')`, id, cid, name, op, status, secrets, jobID); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// 1. upgrading + running run whose job failed (+ open step + secrets_enc).
	c1 := mkCluster("c1", StateUpgrading, "")
	j1 := mkJob("failed", "lease expired")
	r1 := mkRun(c1, "c1", "upgrade", RunRunning, uuid.NullUUID{UUID: j1, Valid: true}, []byte("secret"))
	if _, err := pool.Exec(ctx, `INSERT INTO k8s_provisioning_steps (run_id, idx, batch, kind, name, status) VALUES ($1, 0, 0, 'agent', 's0', 'running')`, r1); err != nil {
		t.Fatal(err)
	}

	// 2. provisioning + queued run whose job was canceled.
	c2 := mkCluster("c2", StateProvisioning, "")
	j2 := mkJob("canceled", "")
	r2 := mkRun(c2, "c2", "create", RunQueued, uuid.NullUUID{UUID: j2, Valid: true}, []byte("secret"))

	// 3. restoring + running run whose job row was removed.
	c3 := mkCluster("c3", StateRestoring, "")
	r3 := mkRun(c3, "c3", "restore", RunRunning, uuid.NullUUID{UUID: uuid.New(), Valid: true}, nil)

	// 4. changing + running run with NULL job_id.
	c4 := mkCluster("c4", StateChanging, "")
	r4 := mkRun(c4, "c4", "join", RunRunning, uuid.NullUUID{}, nil)

	// 5. upgrading + no active run + latest run succeeded -> active, empty error.
	c5 := mkCluster("c5", StateUpgrading, "stale error")
	mkRun(c5, "c5", "upgrade", RunSucceeded, uuid.NullUUID{}, nil)

	// 6. changing + no active run + already failed run (legacy orphan) -> active.
	c6 := mkCluster("c6", StateChanging, "")
	mkRun(c6, "c6", "remove", RunFailed, uuid.NullUUID{}, nil)

	// 7. provisioning + running run whose job is still running -> untouched.
	c7 := mkCluster("c7", StateProvisioning, "")
	j7 := mkJob("running", "")
	r7 := mkRun(c7, "c7", "create", RunRunning, uuid.NullUUID{UUID: j7, Valid: true}, []byte("keep"))

	runs, clusters, err := m.recoverOrphaned(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if runs != 4 || clusters != 6 {
		t.Fatalf("recovered runs=%d clusters=%d, want 4, 6", runs, clusters)
	}

	checkRun := func(id uuid.UUID, wantStatus, wantErrSub string, wantNilSecrets bool) {
		t.Helper()
		var st, em string
		var sec []byte
		if err := pool.QueryRow(ctx, `SELECT status, error, secrets_enc FROM k8s_provisioning_runs WHERE id = $1`, id).Scan(&st, &em, &sec); err != nil {
			t.Fatal(err)
		}
		if st != wantStatus || (wantErrSub != "" && !strings.Contains(em, wantErrSub)) || (wantNilSecrets && sec != nil) || (!wantNilSecrets && sec == nil) {
			t.Fatalf("run %s: status=%s err=%q sec=%v", id, st, em, sec)
		}
	}
	checkRun(r1, RunFailed, "lease expired", true)
	checkRun(r2, RunCanceled, "job canceled", true)
	checkRun(r3, RunFailed, "missing or removed", true)
	checkRun(r4, RunFailed, "missing or removed", true)
	checkRun(r7, RunRunning, "", false)

	var stepStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM k8s_provisioning_steps WHERE run_id = $1 AND idx = 0`, r1).Scan(&stepStatus); err != nil {
		t.Fatal(err)
	}
	if stepStatus != StepSkipped {
		t.Fatalf("step status = %s, want skipped", stepStatus)
	}

	checkCluster := func(id uuid.UUID, wantState string, wantEmptyErr bool) {
		t.Helper()
		var st, em string
		if err := pool.QueryRow(ctx, `SELECT state, error FROM k8s_provisioning WHERE cluster_id = $1`, id).Scan(&st, &em); err != nil {
			t.Fatal(err)
		}
		if st != wantState || (wantEmptyErr && em != "") || (!wantEmptyErr && em == "") {
			t.Fatalf("cluster %s: state=%s err=%q", id, st, em)
		}
	}
	checkCluster(c1, StateActive, false)
	checkCluster(c2, StateFailed, false)
	checkCluster(c3, StateFailed, false)
	checkCluster(c4, StateActive, false)
	checkCluster(c5, StateActive, true)
	checkCluster(c6, StateActive, false)
	checkCluster(c7, StateProvisioning, true)
}
