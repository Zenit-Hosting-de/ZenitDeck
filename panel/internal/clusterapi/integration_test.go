package clusterapi

import (
	"context"
	"fmt"
	"log/slog"
	"os"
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
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/maintenance"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

var (
	dbOnce    sync.Once
	dbPool    *pgxpool.Pool
	dbErr     error
	dbCleanup func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	if dbCleanup != nil {
		dbCleanup()
	}
	os.Exit(code)
}

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	dbOnce.Do(func() {
		ctx := context.Background()
		ctr, err := postgres.Run(ctx, "timescale/timescaledb:2.17.2-pg16",
			postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
			postgres.BasicWaitStrategies())
		if err != nil {
			dbErr = err
			if ctr != nil {
				_ = ctr.Terminate(ctx)
			}
			return
		}
		dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			dbErr = err
			return
		}
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			dbErr = err
			return
		}
		db := stdlib.OpenDBFromPool(pool)
		p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
		if err == nil {
			_, err = p.Up(ctx)
		}
		_ = db.Close()
		if err != nil {
			dbErr = fmt.Errorf("migrations: %w", err)
			return
		}
		dbPool = pool
		dbCleanup = func() { pool.Close(); _ = ctr.Terminate(context.Background()) }
	})
	if dbErr != nil {
		t.Skipf("database container not available: %v", dbErr)
	}
	return dbPool
}

// offlineAgents: no agent is connected.
type offlineAgents struct{}

func (offlineAgents) IsConnected(uuid.UUID) bool { return false }
func (offlineAgents) Execute(context.Context, gateway.Request) (*agentv1.ActionResult, error) {
	return nil, gateway.ErrNotConnected
}

func newTestService(t *testing.T, pool *pgxpool.Pool) *Service {
	t.Helper()
	q := sqlc.New(pool)
	al := audit.New(pool, discard)
	jc := jobs.DefaultConfig()
	jc.InstanceID = "clusterapi-test"
	eng, err := jobs.New(pool, jc, discard)
	if err != nil {
		t.Fatal(err)
	}
	checker, err := drift.NewChecker(q, offlineAgents{}, drift.DefaultRegistry(), drift.DefaultConfig(), discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := checker.Register(eng); err != nil {
		t.Fatal(err)
	}
	mgr, err := rollout.New(rollout.Deps{Pool: pool, Jobs: eng, Executor: &rollout.DefaultExecutor{}, Health: &rollout.GatewayProber{},
		Audit: al, Log: discard}, rollout.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Register(eng); err != nil {
		t.Fatal(err)
	}
	ms, err := maintenance.New(q, al, maintenance.DefaultConfig(), discard)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Deps{Pool: pool, Jobs: eng, Drift: checker, Types: clustertypes.DefaultRegistry(), Rollouts: mgr,
		Maintenance: ms, Agents: offlineAgents{}, Audit: al, Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// asUser returns a context with a principal backed by a real user row
// (jobs.created_by_user_id references users).
func asUser(t *testing.T, pool *pgxpool.Pool, role auth.Role) context.Context {
	t.Helper()
	u, err := sqlc.New(pool).CreateUser(context.Background(), sqlc.CreateUserParams{ID: uuid.New(),
		Username: "alice-" + uuid.NewString()[:8], PasswordHash: "x", Role: role.String()})
	if err != nil {
		t.Fatal(err)
	}
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: u.ID, Username: "alice", Role: role})
}

func auditActions(t *testing.T, pool *pgxpool.Pool, kind, id string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT action || ':' || result FROM audit_log WHERE target_kind = $1 AND target_id = $2 ORDER BY id`, kind, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestIntegrationClusterLifecycle(t *testing.T) {
	pool := testDB(t)
	s := newTestService(t, pool)
	q := sqlc.New(pool)
	ctx := asUser(t, pool, auth.RoleOperator)
	prefix := uuid.NewString()[:6]
	var servers []string
	for i := range 3 {
		srv, err := q.CreateServer(context.Background(), sqlc.CreateServerParams{ID: uuid.New(), Name: fmt.Sprintf("%s-%d", prefix, i), Inventory: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		servers = append(servers, srv.ID.String())
	}

	// Validation.
	for name, req := range map[string]*apiv1.CreateClusterRequest{
		"bad name":     {Name: "-bad"},
		"bad type":     {Name: prefix + "x", Type: "k8s"},
		"bad config":   {Name: prefix + "x", ConfigJson: `[]`},
		"bad config 2": {Name: prefix + "x", ConfigJson: `{"critical_offline_percent": 500}`},
		"bad role":     {Name: prefix + "x", Members: []*apiv1.MemberSpec{{ServerId: servers[0], Roles: []string{"A B"}}}},
	} {
		if _, err := s.CreateCluster(ctx, connect.NewRequest(req)); code(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := s.CreateCluster(ctx, connect.NewRequest(&apiv1.CreateClusterRequest{Name: prefix + "x",
		Members: []*apiv1.MemberSpec{{ServerId: uuid.NewString()}}})); code(err) != connect.CodeNotFound {
		t.Errorf("unknown server: %v", err)
	}

	created, err := s.CreateCluster(ctx, connect.NewRequest(&apiv1.CreateClusterRequest{Name: prefix + "-web", Description: "web tier",
		Members: []*apiv1.MemberSpec{{ServerId: servers[0], Roles: []string{"web"}}, {ServerId: servers[1], Roles: []string{"db"}}}}))
	if err != nil {
		t.Fatal(err)
	}
	c := created.Msg.GetCluster()
	if c.GetMemberCount() != 2 || c.GetType() != clustertypes.TypeGeneric || c.GetCreatedBy() != "alice" {
		t.Fatalf("cluster = %v", c)
	}
	if _, err := s.CreateCluster(ctx, connect.NewRequest(&apiv1.CreateClusterRequest{Name: prefix + "-web"})); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate name: %v", err)
	}

	// List filtered by server membership.
	list, err := s.ListClusters(ctx, connect.NewRequest(&apiv1.ListClustersRequest{ServerId: servers[2]}))
	if err != nil || len(list.Msg.GetClusters()) != 0 || len(list.Msg.GetTypes()) == 0 {
		t.Fatalf("list for non member = %v, %v", list.Msg, err)
	}
	list, _ = s.ListClusters(ctx, connect.NewRequest(&apiv1.ListClustersRequest{ServerId: servers[0]}))
	if len(list.Msg.GetClusters()) != 1 {
		t.Fatalf("list for member = %v", list.Msg)
	}

	// Members.
	add, err := s.AddMembers(ctx, connect.NewRequest(&apiv1.AddMembersRequest{ClusterId: c.GetId(),
		Members: []*apiv1.MemberSpec{{ServerId: servers[2], Roles: []string{"web"}}}}))
	if err != nil || len(add.Msg.GetMembers()) != 3 {
		t.Fatalf("add = %v, %v", add, err)
	}
	upd, err := s.UpdateMemberRoles(ctx, connect.NewRequest(&apiv1.UpdateMemberRolesRequest{ClusterId: c.GetId(), ServerId: servers[2], Roles: []string{"cache", "web"}}))
	if err != nil || len(upd.Msg.GetMember().GetRoles()) != 2 {
		t.Fatalf("roles = %v, %v", upd, err)
	}
	if _, err := s.RemoveMembers(ctx, connect.NewRequest(&apiv1.RemoveMembersRequest{ClusterId: c.GetId(), ServerIds: []string{uuid.NewString()}})); code(err) != connect.CodeNotFound {
		t.Fatalf("remove non member: %v", err)
	}
	rm, err := s.RemoveMembers(ctx, connect.NewRequest(&apiv1.RemoveMembersRequest{ClusterId: c.GetId(), ServerIds: []string{servers[2]}}))
	if err != nil || len(rm.Msg.GetMembers()) != 2 {
		t.Fatalf("remove = %v, %v", rm, err)
	}

	// Config items with optimistic concurrency.
	put, err := s.PutConfigItem(ctx, connect.NewRequest(&apiv1.PutConfigItemRequest{ClusterId: c.GetId(), Name: "ip forward", Kind: "sysctl",
		SpecJson: `{"values":{"net.ipv4.ip_forward":"1"}}`}))
	if err != nil {
		t.Fatal(err)
	}
	item := put.Msg.GetItem()
	if item.GetVersion() != 1 || item.GetUpdatedBy() != "alice" {
		t.Fatalf("item = %v", item)
	}
	for name, req := range map[string]*apiv1.PutConfigItemRequest{
		"unknown kind":   {ClusterId: c.GetId(), Name: "x", Kind: "nope", SpecJson: `{}`},
		"bad spec":       {ClusterId: c.GetId(), Name: "x", Kind: "sysctl", SpecJson: `{"values":{"bad key!":"1"}}`},
		"no version":     {ClusterId: c.GetId(), ItemId: item.GetId(), Name: "ip forward", SpecJson: `{"values":{"net.ipv4.ip_forward":"0"}}`},
		"kind change":    {ClusterId: c.GetId(), ItemId: item.GetId(), Name: "ip forward", Kind: "ntp", SpecJson: `{}`, ExpectedVersion: 1},
		"bad item name":  {ClusterId: c.GetId(), Name: "a/b", Kind: "sysctl", SpecJson: `{"values":{"vm.swappiness":"10"}}`},
		"bad role":       {ClusterId: c.GetId(), Name: "y", Kind: "sysctl", SpecJson: `{"values":{"vm.swappiness":"10"}}`, Roles: []string{"Bad Role"}},
		"bad cluster id": {ClusterId: "nope", Name: "y", Kind: "sysctl", SpecJson: `{}`},
	} {
		if _, err := s.PutConfigItem(ctx, connect.NewRequest(req)); code(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	put, err = s.PutConfigItem(ctx, connect.NewRequest(&apiv1.PutConfigItemRequest{ClusterId: c.GetId(), ItemId: item.GetId(), Name: "ip forward",
		SpecJson: `{"values":{"net.ipv4.ip_forward":"0"}}`, ExpectedVersion: 1}))
	if err != nil || put.Msg.GetItem().GetVersion() != 2 {
		t.Fatalf("update = %v, %v", put, err)
	}
	if _, err := s.PutConfigItem(ctx, connect.NewRequest(&apiv1.PutConfigItemRequest{ClusterId: c.GetId(), ItemId: item.GetId(), Name: "ip forward",
		SpecJson: `{"values":{"net.ipv4.ip_forward":"1"}}`, ExpectedVersion: 1})); code(err) != connect.CodeAborted {
		t.Fatalf("stale version: %v", err)
	}
	items, err := s.ListConfigItems(ctx, connect.NewRequest(&apiv1.ListConfigItemsRequest{ClusterId: c.GetId()}))
	if err != nil || len(items.Msg.GetItems()) != 1 || len(items.Msg.GetKinds()) != 3 {
		t.Fatalf("items = %v, %v", items, err)
	}

	// Drift: check jobs are deduplicated; the report lists unchecked pairs.
	j1, err := s.CheckDrift(ctx, connect.NewRequest(&apiv1.CheckDriftRequest{ClusterId: c.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	j2, err := s.CheckDrift(ctx, connect.NewRequest(&apiv1.CheckDriftRequest{ClusterId: c.GetId()}))
	if err != nil || j2.Msg.GetJobId() != j1.Msg.GetJobId() {
		t.Fatalf("dedupe: %v / %v, %v", j1.Msg, j2.Msg, err)
	}
	if _, err := s.CheckDrift(ctx, connect.NewRequest(&apiv1.CheckDriftRequest{ClusterId: c.GetId(), ServerIds: []string{servers[2]}})); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("non member drift check: %v", err)
	}
	rep, err := s.GetDriftReport(ctx, connect.NewRequest(&apiv1.GetDriftReportRequest{ClusterId: c.GetId()}))
	if err != nil || rep.Msg.GetUnchecked() != 2 || len(rep.Msg.GetEntries()) != 0 {
		t.Fatalf("report = %v, %v", rep, err)
	}

	// Health: nobody is connected.
	h, err := s.GetClusterHealth(ctx, connect.NewRequest(&apiv1.GetClusterHealthRequest{ClusterId: c.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if h.Msg.GetHealth().GetState() != apiv1.ClusterHealthState_CLUSTER_HEALTH_STATE_CRITICAL || h.Msg.GetHealth().GetMembersOffline() != 2 {
		t.Fatalf("health = %v", h.Msg.GetHealth())
	}

	// Maintenance excludes a member from health and from rollouts.
	until := timestamppb.New(time.Now().Add(time.Hour))
	if _, err := s.SetMaintenance(ctx, connect.NewRequest(&apiv1.SetMaintenanceRequest{ServerId: servers[0], Until: until, Reason: "kernel"})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetMaintenance(ctx, connect.NewRequest(&apiv1.SetMaintenanceRequest{ServerId: servers[0]})); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing until: %v", err)
	}
	if _, err := s.SetMaintenance(ctx, connect.NewRequest(&apiv1.SetMaintenanceRequest{ServerId: uuid.NewString(), Until: until, Reason: "x"})); code(err) != connect.CodeNotFound {
		t.Fatalf("unknown server: %v", err)
	}
	h, _ = s.GetClusterHealth(ctx, connect.NewRequest(&apiv1.GetClusterHealthRequest{ClusterId: c.GetId()}))
	if h.Msg.GetHealth().GetMembersInMaintenance() != 1 {
		t.Fatalf("health = %v", h.Msg.GetHealth())
	}
	ml, err := s.ListMaintenance(ctx, connect.NewRequest(&apiv1.ListMaintenanceRequest{}))
	if err != nil || len(ml.Msg.GetWindows()) == 0 {
		t.Fatalf("maintenance list = %v, %v", ml, err)
	}

	// Reconcile (dry run through StartRollout) and a real reconcile rollout.
	dry, err := s.StartRollout(ctx, connect.NewRequest(&apiv1.StartRolloutRequest{DryRun: true,
		Target: &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{ClusterId: c.GetId()}}},
		Action: &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Reconcile{Reconcile: &apiv1.ReconcileAction{ClusterId: c.GetId()}}}}))
	if err != nil || dry.Msg.GetRollout().GetId() != "" || dry.Msg.GetRollout().GetKind() != rollout.KindReconcile {
		t.Fatalf("dry run = %v, %v", dry, err)
	}
	rc, err := s.Reconcile(ctx, connect.NewRequest(&apiv1.ReconcileRequest{ClusterId: c.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	ro := rc.Msg.GetRollout()
	if ro.GetStepsSkipped() != 1 || ro.GetStepsTotal() != 2 || ro.GetStatus() != apiv1.RolloutStatus_ROLLOUT_STATUS_PENDING {
		t.Fatalf("reconcile rollout = %v", ro)
	}

	// Reboot rollouts need admin + fresh MFA.
	if _, err := s.StartRollout(ctx, connect.NewRequest(&apiv1.StartRolloutRequest{
		Target: &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{ClusterId: c.GetId()}}},
		Action: &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Reboot{Reboot: &apiv1.RebootAction{}}}})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("operator reboot: %v", err)
	}

	// Listing and paging.
	lr, err := s.ListRollouts(ctx, connect.NewRequest(&apiv1.ListRolloutsRequest{ClusterId: c.GetId(), PageSize: 1}))
	if err != nil || len(lr.Msg.GetRollouts()) != 1 || lr.Msg.GetNextPageToken() != "" || lr.Msg.GetRollouts()[0].GetStepsTotal() != 2 {
		t.Fatalf("list rollouts = %v, %v", lr, err)
	}

	// Deleting needs confirm_name and no active rollout.
	admin := asUser(t, pool, auth.RoleAdmin)
	if _, err := s.DeleteCluster(admin, connect.NewRequest(&apiv1.DeleteClusterRequest{ClusterId: c.GetId(), ConfirmName: "wrong"})); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("wrong confirm: %v", err)
	}
	if _, err := s.DeleteCluster(admin, connect.NewRequest(&apiv1.DeleteClusterRequest{ClusterId: c.GetId(), ConfirmName: c.GetName()})); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("delete with active rollout: %v", err)
	}
	if _, err := s.AbortRollout(ctx, connect.NewRequest(&apiv1.AbortRolloutRequest{RolloutId: ro.GetId()})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteConfigItem(ctx, connect.NewRequest(&apiv1.DeleteConfigItemRequest{ClusterId: c.GetId(), ItemId: item.GetId()})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteCluster(admin, connect.NewRequest(&apiv1.DeleteClusterRequest{ClusterId: c.GetId(), ConfirmName: c.GetName()})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCluster(ctx, connect.NewRequest(&apiv1.GetClusterRequest{ClusterId: c.GetId()})); code(err) != connect.CodeNotFound {
		t.Fatalf("get deleted: %v", err)
	}
	if _, err := s.ClearMaintenance(ctx, connect.NewRequest(&apiv1.ClearMaintenanceRequest{ServerId: servers[0]})); err != nil {
		t.Fatal(err)
	}

	// Validation failures in map order: compare counts per action and result.
	count := func(list []string) map[string]int {
		m := map[string]int{}
		for _, a := range list {
			m[a]++
		}
		return m
	}
	got := count(auditActions(t, pool, "cluster", c.GetId()))
	want := map[string]int{"cluster.create:ok": 1, "cluster.members.add:ok": 1, "cluster.member.roles:ok": 1,
		"cluster.members.remove:denied": 1, "cluster.members.remove:ok": 1, "cluster.config_item.create:ok": 1,
		"cluster.config_item.create:denied": 4, "cluster.config_item.update:denied": 3, "cluster.config_item.update:ok": 1,
		"cluster.drift.check:ok": 2, "cluster.drift.check:denied": 1, "cluster.delete:denied": 2,
		"cluster.config_item.delete:ok": 1, "cluster.delete:ok": 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("audit =\n%v\nwant\n%v", got, want)
	}
	if m := auditActions(t, pool, "server", servers[0]); fmt.Sprint(m) != "[server.maintenance.set:ok server.maintenance.set:denied server.maintenance.clear:ok]" {
		t.Errorf("maintenance audit = %v", m)
	}
}
