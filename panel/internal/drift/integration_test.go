package drift

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

const timescaleImage = "timescale/timescaledb:2.17.2-pg16"

// testPool starts a database container; it skips when docker or the image
// is unavailable.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, timescaleImage,
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		if ctr != nil {
			_ = ctr.Terminate(ctx)
		}
		t.Skipf("database container not available: %v", err)
	}
	t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })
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
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

// TestIntegrationPeriodicCheck covers the due-cluster query, the dedupe
// against an active check and the periodic job end to end through the job
// engine.
func TestIntegrationPeriodicCheck(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	newCluster := func(name string) uuid.UUID {
		c, err := q.CreateLogicalCluster(ctx, sqlc.CreateLogicalClusterParams{ID: uuid.New(), Name: name, Type: "generic", Config: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	newMember := func(cluster uuid.UUID, name string) uuid.UUID {
		s, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: uuid.New(), Name: name, Inventory: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		if err := q.UpsertClusterMember(ctx, sqlc.UpsertClusterMemberParams{ClusterID: cluster, ServerID: s.ID, Roles: []string{"web"}}); err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	newItem := func(cluster uuid.UUID) uuid.UUID {
		id := uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO cluster_config_items (id, cluster_id, name, kind, spec) VALUES ($1, $2, 'fwd', 'sysctl', $3)`,
			id, cluster, []byte(`{"values":{"net.ipv4.ip_forward":"1"}}`)); err != nil {
			t.Fatal(err)
		}
		return id
	}

	fresh := newCluster("fresh")     // checked recently: not due
	stale := newCluster("stale")     // checked long ago: due
	never := newCluster("never")     // never checked: due
	_ = newCluster("empty")          // no items: never due
	offline := newCluster("offline") // due, but no available member
	freshSrv := newMember(fresh, "f1")
	staleSrv := newMember(stale, "s1")
	neverSrv := newMember(never, "n1")
	_ = newMember(offline, "o1")
	freshItem, staleItem := newItem(fresh), newItem(stale)
	newItem(never)
	newItem(offline)
	now := time.Now().UTC()
	for _, r := range []struct {
		cluster, server, item uuid.UUID
		at                    time.Time
	}{
		{fresh, freshSrv, freshItem, now.Add(-time.Hour)},
		{stale, staleSrv, staleItem, now.Add(-7 * time.Hour)},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO drift_reports (cluster_id, server_id, item_id, item_version, in_sync, checked_at) VALUES ($1, $2, $3, 1, true, $4)`,
			r.cluster, r.server, r.item, r.at); err != nil {
			t.Fatal(err)
		}
	}

	due, err := q.ListClustersDueForDriftCheck(ctx, now.Add(-6*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	wantDue := map[uuid.UUID]bool{stale: true, never: true, offline: true}
	if len(due) != len(wantDue) {
		t.Fatalf("due = %v", due)
	}
	for _, id := range due {
		if !wantDue[id] {
			t.Fatalf("unexpected due cluster %v", id)
		}
	}

	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval.Duration = 100 * time.Millisecond
	jcfg.ShutdownGrace.Duration = 100 * time.Millisecond
	eng, err := jobs.New(pool, jcfg, log)
	if err != nil {
		t.Fatal(err)
	}
	host := &fakeHost{connected: map[uuid.UUID]bool{freshSrv: true, staleSrv: true, neverSrv: true},
		sysctl: map[uuid.UUID]map[string]string{staleSrv: {"net.ipv4.ip_forward": "1"}, neverSrv: {"net.ipv4.ip_forward": "0"}}}
	cfg := DefaultConfig()
	checker, err := NewChecker(q, host, DefaultRegistry(), cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := checker.Register(eng); err != nil {
		t.Fatal(err)
	}
	sched, err := NewScheduler(checker, SchedulerDeps{Store: q, Jobs: eng, DB: pool, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	// A manual full check of "never" is already queued: the scheduler keeps it.
	manual, err := eng.Enqueue(ctx, pool, KindCheck, CheckPayload{ClusterID: never}, jobs.EnqueueOptions{DedupeKey: "drift.check:" + never.String(), CreatedBy: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	n, err := sched.EnqueueDue(ctx)
	if err != nil || n != 1 {
		t.Fatalf("enqueued %d, %v", n, err)
	}
	var queued int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND state = 'queued'`, KindCheck).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 2 {
		t.Fatalf("queued drift checks = %d, want 2 (manual + stale)", queued)
	}

	// Run the engine: both checks finish and refresh the reports, so
	// nothing is due any more except the cluster without available members.
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = eng.Run(runCtx); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var active int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND state IN ('queued', 'running')`, KindCheck).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("drift checks did not finish")
		}
		time.Sleep(100 * time.Millisecond)
	}
	rec, err := eng.Get(ctx, manual.ID)
	if err != nil || rec.State != string(jobs.StateSucceeded) {
		t.Fatalf("manual check = %+v, %v", rec, err)
	}
	var res CheckResult
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT result FROM jobs WHERE kind = $1 AND payload->>'cluster_id' = $2`, KindCheck, stale.String()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Checked != 1 || res.InSync != 1 {
		t.Fatalf("periodic check result = %s (%v)", raw, err)
	}
	due, err = q.ListClustersDueForDriftCheck(ctx, time.Now().Add(-6*time.Hour))
	if err != nil || len(due) != 1 || due[0] != offline {
		t.Fatalf("due after checks = %v, %v", due, err)
	}
	if n, err := sched.EnqueueDue(ctx); err != nil || n != 0 {
		t.Fatalf("second pass enqueued %d, %v", n, err)
	}
}
