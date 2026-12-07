package k8smonitor

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
)

// startDB starts a database container and applies all migrations (skips
// without Docker or with -short).
func startDB(t *testing.T, image string) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, image, postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"),
		postgres.WithPassword("zenitdeck"), postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("start %s (image unavailable?): %v", image, err)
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
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}
	// Down and up again: 00015 must be reversible.
	if _, err := p.Down(ctx); err != nil {
		t.Fatalf("migration down: %v", err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up again: %v", err)
	}
	return pool
}

func TestIntegrationTimescale(t *testing.T) {
	runIntegration(t, "timescale/timescaledb:2.17.2-pg16", true)
}

func TestIntegrationPlainPostgres(t *testing.T) {
	runIntegration(t, "postgres:16-alpine", false)
}

func runIntegration(t *testing.T, image string, wantHyper bool) {
	pool := startDB(t, image)
	ctx := context.Background()
	q := sqlc.New(pool)

	hyper, err := IsHypertable(ctx, pool)
	if err != nil || hyper != wantHyper {
		t.Fatalf("hypertable = %v (%v), want %v", hyper, err, wantHyper)
	}

	clusterID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO k8s_clusters (id, name, origin, distribution, agent_mode, status)
		VALUES ($1, 'prod', 'imported', 'k3s', 'full', 'online')`, clusterID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO k8s_clusters (id, name, origin, agent_mode) VALUES ($1, 'pending', 'imported', 'full')`, uuid.New()); err != nil {
		t.Fatal(err)
	}
	cl, err := q.ListK8sClustersForMonitoring(ctx)
	if err != nil || len(cl) != 1 || cl[0].ID != clusterID || cl[0].Distribution != "k3s" {
		t.Fatalf("clusters = %+v %v", cl, err)
	}

	// Monitor round trip with a fake collector: health and metrics rows.
	end := time.Now().UTC().Truncate(10 * time.Minute)
	start := end.Add(-30 * time.Minute)
	snap := base()
	snap.MetricsChecked = true
	snap.NodeUsage = map[string]k8smetrics.Usage{"n1": {CPUCores: 1, MemoryBytes: 1 << 30}, "n2": {CPUCores: 0.5, MemoryBytes: 1 << 29}}
	snap.PodUsage = map[k8smetrics.PodKey]k8smetrics.Usage{{Namespace: "app", Name: "web"}: {CPUCores: 0.25, MemoryBytes: 1 << 20}}
	clk := start
	m, err := New(Defaults(), Deps{Store: q, Collector: fakeCollector{clusterID: snap}, Log: quietLog(),
		Connected: func(uuid.UUID) bool { return true }, Now: func() time.Time { return clk }})
	if err != nil {
		t.Fatal(err)
	}
	for ; clk.Before(end); clk = clk.Add(time.Minute) {
		if err := m.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// A repeated collection of the same time is ignored.
	clk = start
	if err := m.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM k8s_metrics WHERE k8s_cluster_id = $1`, clusterID).Scan(&n); err != nil || n != 30*4 {
		t.Fatalf("rows = %d (%v), want %d", n, err, 30*4)
	}
	hs, err := q.GetK8sClusterHealth(ctx, clusterID)
	if err != nil || hs.State != StateHealthy {
		t.Fatalf("stored health = %+v %v", hs, err)
	}
	var doc Health
	if err := json.Unmarshal(hs.Health, &doc); err != nil || doc.NodesReady != 2 || !doc.MetricsAvailable {
		t.Fatalf("health doc = %+v %v", doc, err)
	}

	// Range queries.
	res, err := m.QueryMetrics(ctx, MetricsQuery{ClusterID: clusterID, From: start, To: end, Step: 5 * time.Minute, Scope: ScopeNode,
		Fields: []string{FieldCPUCores, FieldCPUPercent}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Series) != 4 || res.Series[0].Object != "n1" || len(res.Series[0].Points) != 6 || res.Series[0].Points[0].Value != 1 {
		t.Fatalf("node series = %+v", res.Series)
	}
	if res.Series[1].Field != FieldCPUPercent || res.Series[1].Points[0].Value != 50 {
		t.Fatalf("cpu percent = %+v", res.Series[1])
	}
	res, err = m.QueryMetrics(ctx, MetricsQuery{ClusterID: clusterID, From: start, To: end, Scope: ScopePod, Objects: []string{"app/web"}})
	if err != nil || len(res.Series) != 2 || len(res.Series[0].Points) != 30 || res.Series[0].Object != "app/web" {
		t.Fatalf("pod series = %+v %v", res.Series, err)
	}
	res, err = m.QueryMetrics(ctx, MetricsQuery{ClusterID: clusterID, From: start, To: end, Step: 10 * time.Minute, Scope: ScopeCluster,
		Fields: []string{FieldNodesReady, FieldCPUCores}})
	if err != nil || len(res.Series) != 2 || res.Series[0].Points[0].Value != 2 || res.Series[1].Points[0].Value != 1.5 {
		t.Fatalf("cluster series = %+v %v", res.Series, err)
	}

	// Retention policies (TimescaleDB) or cleanup (plain).
	cfg := Defaults()
	got, err := ApplyRetention(ctx, pool, cfg, quietLog())
	if err != nil || got != wantHyper {
		t.Fatalf("apply retention = %v %v", got, err)
	}
	if wantHyper {
		var jobs int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM timescaledb_information.jobs WHERE hypertable_name = 'k8s_metrics'
			AND proc_name IN ('policy_retention', 'policy_compression')`).Scan(&jobs); err != nil || jobs != 2 {
			t.Fatalf("policies = %d %v", jobs, err)
		}
		// Idempotent; a changed retention replaces the policy.
		if _, err := ApplyRetention(ctx, pool, cfg, nil); err != nil {
			t.Fatal(err)
		}
		cfg.Retention.Duration = 30 * 24 * time.Hour
		cfg.CompressAfter.Duration = 0
		if _, err := ApplyRetention(ctx, pool, cfg, nil); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM timescaledb_information.jobs WHERE hypertable_name = 'k8s_metrics'
			AND proc_name IN ('policy_retention', 'policy_compression')`).Scan(&jobs); err != nil || jobs != 1 {
			t.Fatalf("policies after change = %d %v", jobs, err)
		}
		// Compression works with the configured segment/order settings.
		if _, err := pool.Exec(ctx, `SELECT compress_chunk(c, if_not_compressed => true) FROM show_chunks('k8s_metrics') c`); err != nil {
			t.Fatalf("compress: %v", err)
		}
		if res, err := m.QueryMetrics(ctx, MetricsQuery{ClusterID: clusterID, From: start, To: end, Scope: ScopeNode, Objects: []string{"n2"}}); err != nil ||
			len(res.Series) == 0 || len(res.Series[0].Points) != 30 {
			t.Fatalf("query after compression = %+v %v", res, err)
		}
	} else {
		deleted, err := Cleanup(ctx, pool, cfg, end.Add(cfg.Retention.Duration-14*time.Minute))
		if err != nil || deleted != 16*4 {
			t.Fatalf("cleanup deleted %d (%v), want %d", deleted, err, 16*4)
		}
	}

	// Kubernetes alerts lifecycle on k8s_alerts with the real store.
	src := &staticSource{states: []alerts.K8sClusterState{{ClusterID: clusterID, ClusterName: "prod", Known: true,
		Findings: []alerts.K8sFinding{{Kind: alerts.FindingNodeNotReady, Name: "n2"}}}}}
	acfg := alerts.K8sRulesConfig{}
	acfg.Defaults()
	now := end
	ev, err := alerts.NewK8sEvaluator(acfg, alerts.K8sEvaluatorDeps{Store: q, Source: src, Log: quietLog(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	for _, adv := range []time.Duration{0, 6 * time.Minute} {
		now = now.Add(adv)
		if err := ev.Evaluate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	open, err := q.ListOpenK8sAlerts(ctx)
	if err != nil || len(open) != 1 || open[0].State != alerts.StateFiring || open[0].Object != "n2" {
		t.Fatalf("open alerts = %+v %v", open, err)
	}
	// A second open alert with the same fingerprint is rejected.
	if err := q.InsertK8sAlert(ctx, sqlc.InsertK8sAlertParams{ID: uuid.New(), Rule: open[0].Rule, Kind: open[0].Kind, K8sClusterID: clusterID,
		Object: "n2", Fingerprint: open[0].Fingerprint, State: alerts.StatePending, Severity: "critical", StartedAt: now, LastSeenAt: now,
		Details: []byte("{}")}); err == nil {
		t.Fatal("duplicate open alert accepted")
	}
	src.states[0].Findings = nil
	now = now.Add(time.Minute)
	if err := ev.Evaluate(ctx); err != nil {
		t.Fatal(err)
	}
	list, err := q.ListK8sAlertsForCluster(ctx, sqlc.ListK8sAlertsForClusterParams{K8sClusterID: clusterID, ResolvedAfter: now.Add(-time.Hour), MaxRows: 10})
	if err != nil || len(list) != 1 || list[0].State != alerts.StateResolved || list[0].ResolvedAt == nil {
		t.Fatalf("alerts = %+v %v", list, err)
	}
	// Deleting the cluster removes its health and alerts.
	if _, err := pool.Exec(ctx, `DELETE FROM k8s_clusters WHERE id = $1`, clusterID); err != nil {
		t.Fatal(err)
	}
	if rows, _ := q.ListK8sClusterHealth(ctx); len(rows) != 0 {
		t.Fatalf("health rows = %d", len(rows))
	}
}

type staticSource struct{ states []alerts.K8sClusterState }

func (s *staticSource) K8sClusterStates(context.Context) ([]alerts.K8sClusterState, error) {
	return s.states, nil
}
