package metrics

import (
	"context"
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

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

const (
	timescaleImage = "timescale/timescaledb:2.17.2-pg16"
	postgresImage  = "postgres:16-alpine"
)

// startDB starts a database container, applies all migrations and returns a pool
// together with the goose provider.
func startDB(t *testing.T, image string) (*pgxpool.Pool, *goose.Provider) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, image,
		postgres.WithDatabase("zenitdeck"),
		postgres.WithUsername("zenitdeck"),
		postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start %s: %v", image, err)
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
	return pool, p
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// seed creates a server and ingests one sample every 10 s for the last 30
// minutes (aligned to whole minutes) with cpu = minute index within the half
// hour, two disks and two interfaces.
func seed(t *testing.T, pool *pgxpool.Pool, hub *Hub) (uuid.UUID, time.Time, time.Time) {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name) VALUES ($1, $2)`, id, "srv-"+id.String()[:8]); err != nil {
		t.Fatal(err)
	}
	end := time.Now().UTC().Truncate(time.Minute)
	start := end.Add(-30 * time.Minute)
	var batch agentv1.MetricsBatch
	for ts := start; ts.Before(end); ts = ts.Add(10 * time.Second) {
		s := goodSample(ts)
		s.CpuPercent = float64(int(ts.Sub(start) / time.Minute))
		batch.Samples = append(batch.Samples, s)
	}
	in := NewIngester(pool, hub, DefaultConfig(), quietLogger())
	res, err := in.Ingest(ctx, id, &batch)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if res.Accepted != 180 || res.Rejected != 0 || res.Inserted != 180 {
		t.Fatalf("ingest result %+v", res)
	}
	// Re-sending the same batch (agent reconnect) is harmless.
	res, err = in.Ingest(ctx, id, &batch)
	if err != nil || res.Inserted != 0 || res.Accepted != 180 {
		t.Fatalf("re-ingest: %+v, %v", res, err)
	}
	return id, start, end
}

func TestIntegrationTimescale(t *testing.T) {
	pool, prov := startDB(t, timescaleImage)
	ctx := context.Background()

	mode, err := DetectMode(ctx, pool)
	if err != nil || mode != ModeTimescale {
		t.Fatalf("mode = %v, %v; want timescaledb", mode, err)
	}

	hub := NewHub(8)
	id, start, end := seed(t, pool, hub)
	last := end.Add(-10 * time.Second)
	if l, ok := hub.Latest(id); !ok || !l.GetTime().AsTime().Equal(last) {
		t.Fatalf("hub latest = %v", l)
	}

	store := NewStore(pool, DefaultConfig())
	checkLatest(t, store, id, last)
	checkRawRange(t, store, id, start, end)

	// Materialize the 1 minute aggregate and verify the materialized data.
	if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate('server_metrics_1m', NULL, NULL)`); err != nil {
		t.Fatalf("refresh 1m: %v", err)
	}
	if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate('server_metrics_1h', NULL, NULL)`); err != nil {
		t.Fatalf("refresh 1h: %v", err)
	}
	if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate('server_disk_metrics_1h', NULL, NULL)`); err != nil {
		t.Fatalf("refresh disk 1h: %v", err)
	}
	var matTable string
	if err := pool.QueryRow(ctx, `SELECT format('%I.%I', materialization_hypertable_schema, materialization_hypertable_name)
		FROM timescaledb_information.continuous_aggregates WHERE view_name = 'server_metrics_1m'`).Scan(&matTable); err != nil {
		t.Fatal(err)
	}
	var materialized int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+matTable).Scan(&materialized); err != nil {
		t.Fatal(err)
	}
	if materialized != 30 {
		t.Fatalf("materialized 1m buckets = %d, want 30", materialized)
	}
	check1mRange(t, store, id, start, end)
	check1hRange(t, store, id, start, end)

	// Policies.
	cfg := DefaultConfig()
	if m, err := ApplyRetention(ctx, pool, cfg, quietLogger()); err != nil || m != ModeTimescale {
		t.Fatalf("ApplyRetention: %v, %v", m, err)
	}
	jobs := policyJobs(t, pool)
	want := map[string]string{
		"server_metrics/policy_retention":         "7 days",
		"server_disk_metrics/policy_retention":    "7 days",
		"server_net_metrics/policy_retention":     "7 days",
		"server_metrics_1m/policy_retention":      "30 days",
		"server_metrics_1h/policy_retention":      "400 days",
		"server_disk_metrics_1h/policy_retention": "400 days",
		"server_metrics/policy_compression":       "7 days",
		"server_disk_metrics/policy_compression":  "7 days",
		"server_net_metrics/policy_compression":   "7 days",
		"server_metrics_1m/policy_refresh":        "",
		"server_metrics_1h/policy_refresh":        "",
		"server_disk_metrics_1h/policy_refresh":   "",
	}
	assertJobs(t, jobs, want)

	// Idempotent: a second run keeps the jobs.
	if _, err := ApplyRetention(ctx, pool, cfg, quietLogger()); err != nil {
		t.Fatal(err)
	}
	again := policyJobs(t, pool)
	for k, j := range jobs {
		if again[k].id != j.id {
			t.Errorf("%s: job replaced although unchanged (%d -> %d)", k, j.id, again[k].id)
		}
	}

	// Changed configuration replaces the affected jobs; compression can be disabled.
	cfg.RetentionRaw = Duration{14 * day}
	cfg.CompressAfter = Duration{}
	if _, err := ApplyRetention(ctx, pool, cfg, quietLogger()); err != nil {
		t.Fatal(err)
	}
	want["server_metrics/policy_retention"] = "14 days"
	want["server_disk_metrics/policy_retention"] = "14 days"
	want["server_net_metrics/policy_retention"] = "14 days"
	delete(want, "server_metrics/policy_compression")
	delete(want, "server_disk_metrics/policy_compression")
	delete(want, "server_net_metrics/policy_compression")
	changed := policyJobs(t, pool)
	assertJobs(t, changed, want)
	if changed["server_metrics_1m/policy_retention"].id != jobs["server_metrics_1m/policy_retention"].id {
		t.Error("unchanged 1m retention job was replaced")
	}

	// Compression works with the schema (segment by server_id etc.).
	if _, err := pool.Exec(ctx, `SELECT compress_chunk(c, if_not_compressed => true) FROM show_chunks('server_metrics') c`); err != nil {
		t.Fatalf("compress chunks: %v", err)
	}
	checkLatest(t, store, id, last)

	checkDownUp(t, prov)
}

func TestIntegrationPlainPostgres(t *testing.T) {
	pool, prov := startDB(t, postgresImage)
	ctx := context.Background()

	mode, err := DetectMode(ctx, pool)
	if err != nil || mode != ModePlain {
		t.Fatalf("mode = %v, %v; want plain", mode, err)
	}
	if m, err := ApplyRetention(ctx, pool, DefaultConfig(), quietLogger()); err != nil || m != ModePlain {
		t.Fatalf("ApplyRetention: %v, %v", m, err)
	}

	id, start, end := seed(t, pool, NewHub(1))
	store := NewStore(pool, DefaultConfig())
	checkLatest(t, store, id, end.Add(-10*time.Second))
	checkRawRange(t, store, id, start, end)
	check1mRange(t, store, id, start, end)
	check1hRange(t, store, id, start, end)

	// Fallback retention: nothing is expired now, everything 8 days later.
	n, err := Cleanup(ctx, pool, DefaultConfig(), time.Now())
	if err != nil || n != 0 {
		t.Fatalf("cleanup now: %d, %v", n, err)
	}
	n, err = Cleanup(ctx, pool, DefaultConfig(), time.Now().Add(8*day))
	if err != nil || n != 180*5 {
		t.Fatalf("cleanup later: deleted %d, %v; want %d", n, err, 180*5)
	}
	latest, err := store.Latest(ctx, nil)
	if err != nil || len(latest) != 0 {
		t.Fatalf("latest after cleanup: %v, %v", latest, err)
	}

	checkDownUp(t, prov)
}

func checkLatest(t *testing.T, store *Store, id uuid.UUID, want time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, ids := range [][]uuid.UUID{{id}, nil, {id, uuid.New()}} {
		latest, err := store.Latest(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		s, ok := latest[id]
		if !ok || len(latest) != 1 {
			t.Fatalf("latest(%v) = %v", ids, latest)
		}
		if !s.GetTime().AsTime().Equal(want) || s.GetCpuPercent() != 29 || s.GetMemTotalBytes() != 8<<30 || s.GetProcessCount() != 123 {
			t.Fatalf("latest sample = %v", s)
		}
		if len(s.GetDisks()) != 2 || s.GetDisks()[0].GetMountpoint() != "/" || s.GetDisks()[1].GetUsedBytes() != 150<<30 {
			t.Fatalf("latest disks = %v", s.GetDisks())
		}
		if len(s.GetNet()) != 2 || s.GetNet()[0].GetInterface() != "eth0" || s.GetNet()[1].GetRxErrors() != 1 {
			t.Fatalf("latest net = %v", s.GetNet())
		}
	}
}

func seriesByName(t *testing.T, series []*apiv1.Series) map[string]*apiv1.Series {
	t.Helper()
	m := map[string]*apiv1.Series{}
	for _, s := range series {
		m[s.GetName()] = s
	}
	return m
}

func checkRawRange(t *testing.T, store *Store, id uuid.UUID, start, end time.Time) {
	t.Helper()
	series, plan, err := store.Range(context.Background(), RangeQuery{
		ServerID: id, From: start, To: end, Step: 10 * time.Second,
		Fields:       []apiv1.MetricField{apiv1.MetricField_METRIC_FIELD_CPU, apiv1.MetricField_METRIC_FIELD_NET_RX},
		IncludeDisks: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Source != SourceRaw || plan.DiskSource != SourceRaw {
		t.Fatalf("plan = %+v", plan)
	}
	m := seriesByName(t, series)
	if len(series) != 4 {
		t.Fatalf("got %d series", len(series))
	}
	cpu := m["cpu"]
	if cpu.GetUnit() != UnitPercent || len(cpu.GetPoints()) != 180 {
		t.Fatalf("cpu series: unit %q, %d points", cpu.GetUnit(), len(cpu.GetPoints()))
	}
	if p := cpu.GetPoints()[179]; !p.GetTime().AsTime().Equal(end.Add(-10*time.Second)) || p.GetValue() != 29 {
		t.Fatalf("last cpu point = %v", p)
	}
	if v := m["net_rx"].GetPoints()[0].GetValue(); v != 110 {
		t.Fatalf("net_rx = %v, want 110", v)
	}
	disk := m[DiskSeriesName("/var")]
	if disk == nil || len(disk.GetPoints()) != 180 || disk.GetPoints()[0].GetValue() != 75 {
		t.Fatalf("disk series /var = %v", disk)
	}
}

func check1mRange(t *testing.T, store *Store, id uuid.UUID, start, end time.Time) {
	t.Helper()
	series, plan, err := store.Range(context.Background(), RangeQuery{
		ServerID: id, From: start, To: end, Step: time.Minute,
		Fields: []apiv1.MetricField{apiv1.MetricField_METRIC_FIELD_CPU, apiv1.MetricField_METRIC_FIELD_MEM_TOTAL},
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Source != Source1m {
		t.Fatalf("plan = %+v", plan)
	}
	m := seriesByName(t, series)
	cpu := m["cpu"]
	if len(cpu.GetPoints()) != 30 {
		t.Fatalf("1m cpu: %d points, want 30", len(cpu.GetPoints()))
	}
	for i, p := range cpu.GetPoints() {
		if p.GetValue() != float64(i) || !p.GetTime().AsTime().Equal(start.Add(time.Duration(i)*time.Minute)) {
			t.Fatalf("1m point %d = %v", i, p)
		}
	}
	if v := m["mem_total"].GetPoints()[0].GetValue(); v != 8<<30 {
		t.Fatalf("mem_total = %v", v)
	}

	// 5 minute buckets over the 1 minute aggregate average the minute values.
	series, _, err = store.Range(context.Background(), RangeQuery{ServerID: id, From: start, To: end, Step: 5 * time.Minute, Fields: []apiv1.MetricField{apiv1.MetricField_METRIC_FIELD_CPU}})
	if err != nil {
		t.Fatal(err)
	}
	pts := series[0].GetPoints()
	if len(pts) != 6 && len(pts) != 7 { // start may not be 5 minute aligned
		t.Fatalf("5m buckets: %d", len(pts))
	}
}

func check1hRange(t *testing.T, store *Store, id uuid.UUID, start, end time.Time) {
	t.Helper()
	series, plan, err := store.Range(context.Background(), RangeQuery{
		ServerID: id, From: start, To: end, Step: time.Hour,
		Fields: []apiv1.MetricField{apiv1.MetricField_METRIC_FIELD_CPU}, IncludeDisks: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Source != Source1h || plan.DiskSource != Source1h {
		t.Fatalf("plan = %+v", plan)
	}
	m := seriesByName(t, series)
	var n int
	var sum float64
	for _, p := range m["cpu"].GetPoints() {
		n++
		sum += p.GetValue()
	}
	if n < 1 || n > 2 {
		t.Fatalf("1h cpu: %d points", n)
	}
	disk := m[DiskSeriesName("/")]
	if disk == nil || len(disk.GetPoints()) != n || disk.GetPoints()[0].GetValue() != 25 {
		t.Fatalf("1h disk series = %v", disk)
	}
}

type job struct {
	id    int
	value string
}

// policyJobs returns metric policy jobs keyed by "relation/proc".
func policyJobs(t *testing.T, pool *pgxpool.Pool) map[string]job {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT coalesce(ca.view_name, j.hypertable_name),
		       CASE WHEN j.proc_name LIKE 'policy_refresh%' THEN 'policy_refresh' ELSE j.proc_name END,
		       j.job_id,
		       coalesce((coalesce(j.config->>'drop_after', j.config->>'compress_after'))::interval::text, '')
		FROM timescaledb_information.jobs j
		LEFT JOIN timescaledb_information.continuous_aggregates ca
		  ON ca.materialization_hypertable_schema = j.hypertable_schema
		 AND ca.materialization_hypertable_name = j.hypertable_name
		WHERE j.hypertable_name IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]job{}
	for rows.Next() {
		var rel, proc string
		var j job
		if err := rows.Scan(&rel, &proc, &j.id, &j.value); err != nil {
			t.Fatal(err)
		}
		key := rel + "/" + proc
		if _, dup := out[key]; dup {
			t.Fatalf("duplicate job %s", key)
		}
		out[key] = j
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertJobs(t *testing.T, got map[string]job, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("got %d jobs, want %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		j, ok := got[k]
		if !ok {
			t.Errorf("job %s missing", k)
			continue
		}
		if v != "" && j.value != v {
			t.Errorf("job %s = %q, want %q", k, j.value, v)
		}
	}
}

// checkDownUp verifies that the metrics migration can be rolled back and re-applied.
func checkDownUp(t *testing.T, p *goose.Provider) {
	t.Helper()
	ctx := context.Background()
	if _, err := p.DownTo(ctx, 1); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
}
