package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
)

const timescaleImage = "timescale/timescaledb:2.17.2-pg16"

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
		ctr, err := postgres.Run(ctx, timescaleImage,
			postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
			postgres.BasicWaitStrategies(),
		)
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

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeExec records executions and fails / blocks per server name.
type fakeExec struct {
	mu      sync.Mutex
	fail    map[string]bool
	block   map[string]chan struct{}
	started map[string]chan struct{}
	runs    map[string]int
}

func newFakeExec() *fakeExec {
	return &fakeExec{fail: map[string]bool{}, block: map[string]chan struct{}{}, started: map[string]chan struct{}{}, runs: map[string]int{}}
}

func (f *fakeExec) Execute(ctx context.Context, r StepRun) (json.RawMessage, error) {
	f.mu.Lock()
	f.runs[r.ServerName]++
	fail, block, started := f.fail[r.ServerName], f.block[r.ServerName], f.started[r.ServerName]
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fail {
		return nil, errors.New("simulated failure on " + r.ServerName)
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func (f *fakeExec) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs[name]
}

func (f *fakeExec) set(fn func(f *fakeExec)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// fakeProber reports servers unhealthy by id.
type fakeProber struct {
	mu        sync.Mutex
	unhealthy map[uuid.UUID]bool
}

func (p *fakeProber) Observe(_ context.Context, id uuid.UUID, _ HealthCheck) HealthObservation {
	p.mu.Lock()
	defer p.mu.Unlock()
	return HealthObservation{Online: !p.unhealthy[id]}
}

type env struct {
	pool    *pgxpool.Pool
	q       *sqlc.Queries
	cluster uuid.UUID
	servers map[string]uuid.UUID
	names   []string
}

// setupCluster creates n servers (unique names per test) in a new cluster.
func setupCluster(t *testing.T, pool *pgxpool.Pool, n int) *env {
	t.Helper()
	ctx := context.Background()
	q := sqlc.New(pool)
	e := &env{pool: pool, q: q, servers: map[string]uuid.UUID{}}
	prefix := uuid.NewString()[:6]
	c, err := q.CreateLogicalCluster(ctx, sqlc.CreateLogicalClusterParams{ID: uuid.New(), Name: "c-" + prefix, Type: "generic", Config: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	e.cluster = c.ID
	for i := range n {
		name := fmt.Sprintf("%s-s%d", prefix, i+1)
		s, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: uuid.New(), Name: name, Inventory: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		if err := q.UpsertClusterMember(ctx, sqlc.UpsertClusterMemberParams{ClusterID: c.ID, ServerID: s.ID, Roles: []string{"web"}}); err != nil {
			t.Fatal(err)
		}
		e.servers[name] = s.ID
		e.names = append(e.names, name)
	}
	return e
}

func testRolloutConfig() Config {
	c := DefaultConfig()
	c.HealthPollInterval.Duration = 100 * time.Millisecond
	c.ChildPollInterval.Duration = 100 * time.Millisecond
	c.WatchPollInterval.Duration = 100 * time.Millisecond
	c.RecoveryInterval.Duration = 200 * time.Millisecond
	return c
}

func testJobsConfig(instance string) jobs.Config {
	c := jobs.DefaultConfig()
	c.Concurrency = 2
	c.PollInterval.Duration = 100 * time.Millisecond
	c.LeaseDuration.Duration = 3 * time.Second
	c.RecoveryInterval.Duration = 200 * time.Millisecond
	c.WatchPollInterval.Duration = 100 * time.Millisecond
	c.ShutdownGrace.Duration = 100 * time.Millisecond
	c.InstanceID = instance
	return c
}

type instance struct {
	eng  *jobs.Engine
	mgr  *Manager
	stop func()
}

// startInstance simulates one panel instance (job engine + rollout manager).
func startInstance(t *testing.T, pool *pgxpool.Pool, name string, x Executor, p HealthProber) *instance {
	t.Helper()
	eng, err := jobs.New(pool, testJobsConfig(name), discard)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(Deps{Pool: pool, Jobs: eng, Executor: x, Health: p, Audit: audit.New(pool, discard), Log: discard}, testRolloutConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Register(eng); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = eng.Run(ctx) })
	inst := &instance{eng: eng, mgr: mgr}
	var once sync.Once
	inst.stop = func() { once.Do(func() { cancel(); wg.Wait() }) }
	t.Cleanup(inst.stop)
	return inst
}

func waitStatus(t *testing.T, m *Manager, id uuid.UUID, want Status, timeout time.Duration) Rollout {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ro, err := m.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if ro.Status == want {
			return ro
		}
		if time.Now().After(deadline) {
			t.Fatalf("status = %s (%s), want %s; steps: %s", ro.Status, ro.Error, want, describeSteps(ro))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func describeSteps(ro Rollout) string {
	s := ""
	for _, st := range ro.Steps {
		s += fmt.Sprintf("[%d %s %s %s] ", st.Batch, st.ServerName, st.Status, st.Error)
	}
	return s
}

func stepStatus(ro Rollout) map[string]StepStatus {
	out := map[string]StepStatus{}
	for _, s := range ro.Steps {
		out[s.ServerName] = s.Status
	}
	return out
}

func clusterTarget(id uuid.UUID) Target { return Target{ClusterID: &id} }

var restart = Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "app.service"}}

func abortOnCleanup(t *testing.T, m *Manager, id uuid.UUID) {
	t.Cleanup(func() {
		_, _ = m.Abort(context.Background(), Actor{Name: "cleanup"}, id)
	})
}

func TestIntegrationRolloutFailurePauseResume(t *testing.T) {
	pool := testDB(t)
	e := setupCluster(t, pool, 5)
	x := newFakeExec()
	x.fail[e.names[2]] = true // s3, batch 1
	inst := startInstance(t, pool, "a", x, &fakeProber{})
	ctx := context.Background()
	alice := Actor{Name: "alice", IP: "192.0.2.1"}

	ro, err := inst.mgr.Start(ctx, alice, StartRequest{Target: clusterTarget(e.cluster), Action: restart,
		Strategy: Strategy{BatchSize: 2, MaxFailures: 0, HealthCheck: HealthCheck{RequireOnline: true}}})
	if err != nil {
		t.Fatal(err)
	}
	abortOnCleanup(t, inst.mgr, ro.ID)
	if ro.TotalBatches != 3 || len(ro.Steps) != 5 || ro.Name != "Restart app.service" {
		t.Fatalf("plan = %+v", ro)
	}

	// Watch until the rollout pauses.
	var seen []Status
	wctx, wcancel := context.WithTimeout(ctx, 20*time.Second)
	defer wcancel()
	go func() {
		_ = inst.mgr.Watch(wctx, ro.ID, func(r Rollout) error {
			seen = append(seen, r.Status)
			if r.Status == StatusPausedOnFailure {
				wcancel()
			}
			return nil
		})
	}()
	ro = waitStatus(t, inst.mgr, ro.ID, StatusPausedOnFailure, 20*time.Second)
	<-wctx.Done()
	st := stepStatus(ro)
	want := map[string]StepStatus{e.names[0]: StepSucceeded, e.names[1]: StepSucceeded, e.names[2]: StepFailed,
		e.names[3]: StepSucceeded, e.names[4]: StepPending}
	for n, w := range want {
		if st[n] != w {
			t.Fatalf("%s = %s, want %s (%s)", n, st[n], w, describeSteps(ro))
		}
	}
	if ro.Failures != 1 || ro.CurrentBatch != 1 {
		t.Fatalf("failures = %d, current batch = %d", ro.Failures, ro.CurrentBatch)
	}
	for _, s := range ro.Steps {
		if s.Status == StepSucceeded && (s.Health == nil || !s.Health.Healthy) {
			t.Fatalf("missing health result: %+v", s)
		}
	}
	if len(seen) < 2 {
		t.Fatalf("watch saw %v", seen)
	}

	// Resume without retry: s3 stays failed, s5 runs, workflow ends failed.
	// Resume with retry instead: fix s3 first.
	x.set(func(f *fakeExec) { f.fail[e.names[2]] = false })
	if _, err := inst.mgr.Resume(ctx, alice, ro.ID, true); err != nil {
		t.Fatal(err)
	}
	ro = waitStatus(t, inst.mgr, ro.ID, StatusSucceeded, 20*time.Second)
	for _, n := range e.names {
		wantRuns := 1
		if n == e.names[2] {
			wantRuns = 2
		}
		if got := x.count(n); got != wantRuns {
			t.Errorf("%s executed %d times, want %d", n, got, wantRuns)
		}
	}
	if ro.FinishedAt == nil || ro.Failures != 0 {
		t.Fatalf("final = %+v", ro)
	}

	// Audit trail: start, resume (user) and pause/finish (system). The finish
	// entry is written right after the final status, so poll briefly.
	wantAudit := []string{"rollout.start:ok", "rollout.paused_on_failure:error", "rollout.resume:ok", "rollout.finish:ok"}
	var actions []string
	for deadline := time.Now().Add(5 * time.Second); ; {
		actions = nil
		rows, err := pool.Query(ctx, `SELECT action || ':' || result FROM audit_log WHERE target_kind = 'workflow' AND target_id = $1 ORDER BY id`, ro.ID.String())
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			actions = append(actions, s)
		}
		rows.Close()
		if len(actions) >= len(wantAudit) || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if fmt.Sprint(actions) != fmt.Sprint(wantAudit) {
		t.Fatalf("audit = %v, want %v", actions, wantAudit)
	}
}

func TestIntegrationRolloutHealthFailureAndTolerance(t *testing.T) {
	pool := testDB(t)
	e := setupCluster(t, pool, 4)
	x := newFakeExec()
	p := &fakeProber{unhealthy: map[uuid.UUID]bool{e.servers[e.names[0]]: true}}
	inst := startInstance(t, pool, "b", x, p)
	ctx := context.Background()

	// One failure tolerated: the rollout completes, but as failed.
	ro, err := inst.mgr.Start(ctx, Actor{Name: "alice"}, StartRequest{Target: clusterTarget(e.cluster), Action: restart,
		Strategy: Strategy{BatchSize: 2, MaxFailures: 1, HealthCheck: HealthCheck{RequireOnline: true, WaitSeconds: 0}}})
	if err != nil {
		t.Fatal(err)
	}
	abortOnCleanup(t, inst.mgr, ro.ID)
	ro = waitStatus(t, inst.mgr, ro.ID, StatusFailed, 20*time.Second)
	s := ro.Steps[0]
	if s.Status != StepFailed || s.Health == nil || s.Health.Healthy || s.Error != "health check failed: agent offline" {
		t.Fatalf("step = %+v", s)
	}
	if c := ro.Counts(); c[StepSucceeded] != 3 || c[StepFailed] != 1 || ro.Error != "1 of 4 steps failed" {
		t.Fatalf("counts = %v, error %q", c, ro.Error)
	}
}

func TestIntegrationRolloutRestartRecovery(t *testing.T) {
	pool := testDB(t)
	e := setupCluster(t, pool, 3)
	x1 := newFakeExec()
	x1.block[e.names[1]] = make(chan struct{}) // never released: instance 1 "dies" while s2 runs
	x1.started[e.names[1]] = make(chan struct{}, 1)
	inst1 := startInstance(t, pool, "r1", x1, &fakeProber{})
	ctx := context.Background()

	ro, err := inst1.mgr.Start(ctx, Actor{Name: "alice"}, StartRequest{Target: clusterTarget(e.cluster), Action: restart,
		Strategy: Strategy{BatchSize: 1, HealthCheck: HealthCheck{RequireOnline: true}}})
	if err != nil {
		t.Fatal(err)
	}
	abortOnCleanup(t, inst1.mgr, ro.ID)
	select {
	case <-x1.started[e.names[1]]:
	case <-time.After(20 * time.Second):
		t.Fatal("s2 never started")
	}
	inst1.stop() // panel shutdown while batch 2 runs

	mid, err := inst1.mgr.Get(ctx, ro.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st := stepStatus(mid); st[e.names[0]] != StepSucceeded || st[e.names[1]] != StepRunning || st[e.names[2]] != StepPending {
		t.Fatalf("after shutdown: %s", describeSteps(mid))
	}

	// A new panel instance continues the rollout from the database.
	x2 := newFakeExec()
	inst2 := startInstance(t, pool, "r2", x2, &fakeProber{})
	ro = waitStatus(t, inst2.mgr, ro.ID, StatusSucceeded, 20*time.Second)
	if x1.count(e.names[0]) != 1 || x2.count(e.names[0]) != 0 {
		t.Fatal("a finished step was executed again")
	}
	if x2.count(e.names[1]) != 1 || x2.count(e.names[2]) != 1 {
		t.Fatalf("resumed runs: s2=%d s3=%d", x2.count(e.names[1]), x2.count(e.names[2]))
	}
	if !ro.JobID.Valid {
		t.Fatal("no runner job recorded")
	}
}

func TestIntegrationRecoverOrphans(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	tests := []struct {
		name string
		// lose manipulates the runner job of the new workflow.
		lose        func(t *testing.T, eng *jobs.Engine, jobID uuid.UUID)
		wantStatus  Status
		wantRunners int // runner jobs of the workflow after recovery
		wantAudit   string
		wantErr     string
		wantMetric  string // status counted in zenitdeck_rollouts_finished_total
	}{
		{name: "job row missing: re-enqueued", wantStatus: StatusPending, wantRunners: 1,
			lose: func(t *testing.T, _ *jobs.Engine, id uuid.UUID) {
				if _, err := pool.Exec(ctx, `DELETE FROM jobs WHERE id = $1`, id); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "runner succeeded while active: re-enqueued", wantStatus: StatusPending, wantRunners: 2,
			lose: func(t *testing.T, _ *jobs.Engine, id uuid.UUID) {
				if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'succeeded', finished_at = now() WHERE id = $1`, id); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "runner failed: workflow failed, not retried", wantStatus: StatusFailed, wantRunners: 1, wantAudit: "rollout.fail",
			wantErr: "rollout runner failed: attempts exhausted", wantMetric: telemetry.RolloutFailed,
			lose: func(t *testing.T, _ *jobs.Engine, id uuid.UUID) {
				if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'failed', finished_at = now(), error = 'attempts exhausted' WHERE id = $1`, id); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "runner canceled: workflow aborted, never runs again", wantStatus: StatusAborted, wantRunners: 1, wantAudit: "rollout.abort",
			wantMetric: telemetry.RolloutAborted,
			lose: func(t *testing.T, eng *jobs.Engine, id uuid.UUID) {
				if _, err := eng.Cancel(ctx, id, "mallory"); err != nil {
					t.Fatal(err)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setupCluster(t, pool, 1)
			// No engine running: the runner job stays queued until lose() changes it.
			eng, err := jobs.New(pool, testJobsConfig("o"), discard)
			if err != nil {
				t.Fatal(err)
			}
			met := telemetry.New()
			mgr, err := New(Deps{Pool: pool, Jobs: eng, Executor: newFakeExec(), Health: &fakeProber{}, Audit: audit.New(pool, discard),
				Log: discard, Metrics: met}, testRolloutConfig())
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.Register(eng); err != nil {
				t.Fatal(err)
			}
			ro, err := mgr.Start(ctx, Actor{Name: "alice"}, StartRequest{Target: clusterTarget(e.cluster), Action: restart})
			if err != nil {
				t.Fatal(err)
			}
			abortOnCleanup(t, mgr, ro.ID)
			if counts, err := mgr.ActiveCounts(ctx); err != nil || counts[telemetry.RolloutPending] < 1 {
				t.Fatalf("active counts = %v, %v", counts, err)
			}
			tt.lose(t, eng, ro.JobID.UUID)
			// Two passes: the second must not change anything.
			for range 2 {
				if _, err := mgr.RecoverOrphans(ctx); err != nil {
					t.Fatal(err)
				}
			}
			after, err := mgr.Get(ctx, ro.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != tt.wantStatus {
				t.Fatalf("status = %s (%s), want %s", after.Status, after.Error, tt.wantStatus)
			}
			if tt.wantErr != "" && after.Error != tt.wantErr {
				t.Fatalf("error = %q, want %q", after.Error, tt.wantErr)
			}
			var runners, queued int
			if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE state = 'queued') FROM jobs
				WHERE kind = $1 AND target_id = $2`, KindRun, ro.ID.String()).Scan(&runners, &queued); err != nil {
				t.Fatal(err)
			}
			if runners != tt.wantRunners {
				t.Fatalf("runner jobs = %d, want %d", runners, tt.wantRunners)
			}
			if tt.wantStatus.Final() {
				if queued != 0 {
					t.Fatal("a runner was enqueued for a stopped rollout")
				}
				for _, st := range after.Steps {
					if st.Status.Open() {
						t.Fatalf("open step after stop: %s", describeSteps(after))
					}
				}
			} else if queued != 1 || !after.JobID.Valid || after.JobID.UUID == ro.JobID.UUID {
				t.Fatalf("no new queued runner (queued %d, job %v)", queued, after.JobID)
			}
			for _, st := range telemetry.RolloutFinalStatuses {
				want := 0.0
				if st == tt.wantMetric {
					want = 1
				}
				if got := testutil.ToFloat64(met.RolloutsFinished.WithLabelValues(st)); got != want {
					t.Fatalf("rollouts_finished_total{status=%q} = %v, want %v", st, got, want)
				}
			}
			if tt.wantAudit != "" {
				var actor, result string
				if err := pool.QueryRow(ctx, `SELECT actor, result FROM audit_log WHERE action = $1 AND target_id = $2 ORDER BY id DESC LIMIT 1`,
					tt.wantAudit, ro.ID.String()).Scan(&actor, &result); err != nil {
					t.Fatalf("audit %s: %v", tt.wantAudit, err)
				}
				if actor != "system" {
					t.Fatalf("audit actor = %s", actor)
				}
			}
		})
	}
}

// A runner canceled while it runs (bypassing AbortRollout) must not be
// restarted by the recovery loop of Manager.Run.
func TestIntegrationCanceledRunnerNotRestarted(t *testing.T) {
	pool := testDB(t)
	e := setupCluster(t, pool, 2)
	x := newFakeExec()
	x.block[e.names[0]] = make(chan struct{})
	x.started[e.names[0]] = make(chan struct{}, 1)
	inst := startInstance(t, pool, "cancel", x, &fakeProber{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go inst.mgr.Run(ctx)
	ro, err := inst.mgr.Start(ctx, Actor{Name: "alice"}, StartRequest{Target: clusterTarget(e.cluster), Action: restart,
		Strategy: Strategy{BatchSize: 1}})
	if err != nil {
		t.Fatal(err)
	}
	abortOnCleanup(t, inst.mgr, ro.ID)
	select {
	case <-x.started[e.names[0]]:
	case <-time.After(20 * time.Second):
		t.Fatal("step never started")
	}
	if _, err := inst.eng.Cancel(ctx, ro.JobID.UUID, "bob"); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, inst.mgr, ro.ID, StatusAborted, 20*time.Second)
	// Several recovery intervals later: still aborted, no further runner, no
	// further executions.
	time.Sleep(5 * testRolloutConfig().RecoveryInterval.Duration)
	after, err := inst.mgr.Get(ctx, ro.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != StatusAborted || x.count(e.names[1]) != 0 {
		t.Fatalf("status %s, s2 runs %d", after.Status, x.count(e.names[1]))
	}
	var runners int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND target_id = $2`, KindRun, ro.ID.String()).Scan(&runners); err != nil {
		t.Fatal(err)
	}
	if runners != 1 {
		t.Fatalf("runner jobs = %d, want 1", runners)
	}
}

// A workflow whose stored definition does not decode is failed by the
// runner without executing any step.
func TestIntegrationInvalidDefinitionNotExecuted(t *testing.T) {
	pool := testDB(t)
	tests := []struct {
		name   string
		update string
	}{
		{name: "strategy", update: `UPDATE workflows SET strategy = '{"batch_size":"two"}' WHERE id = $1`},
		{name: "action", update: `UPDATE workflows SET action = '{"type":"restart_unit","bogus":1}' WHERE id = $1`},
		{name: "step action", update: `UPDATE workflow_steps SET action = '[]' WHERE workflow_id = $1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setupCluster(t, pool, 1)
			ctx := context.Background()
			eng := mustEngine(t, pool)
			x := newFakeExec()
			mgr, err := New(Deps{Pool: pool, Jobs: eng, Executor: x, Health: &fakeProber{}, Audit: audit.New(pool, discard), Log: discard}, testRolloutConfig())
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.Register(eng); err != nil {
				t.Fatal(err)
			}
			ro, err := mgr.Start(ctx, Actor{Name: "alice"}, StartRequest{Target: clusterTarget(e.cluster), Action: restart})
			if err != nil {
				t.Fatal(err)
			}
			abortOnCleanup(t, mgr, ro.ID)
			if _, err := pool.Exec(ctx, tt.update, ro.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.Get(ctx, ro.ID); !errors.Is(err, ErrInvalidDefinition) {
				t.Fatalf("Get err = %v", err)
			}
			list, err := mgr.List(ctx, ListFilter{ClusterID: e.cluster, Limit: 10})
			if err != nil || len(list) != 1 {
				t.Fatalf("List = %v, %v", list, err)
			}
			rctx, cancel := context.WithCancel(ctx)
			go func() { _ = eng.Run(rctx) }()
			defer cancel()
			deadline := time.Now().Add(20 * time.Second)
			for {
				cur, _ := tolerateInvalid(mgr.Get(ctx, ro.ID))
				if cur.Status == StatusFailed {
					if cur.Error != ErrInvalidDefinition.Error() {
						t.Fatalf("error = %q", cur.Error)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("status = %s", cur.Status)
				}
				time.Sleep(50 * time.Millisecond)
			}
			if x.count(e.names[0]) != 0 {
				t.Fatal("a step of an invalid rollout was executed")
			}
		})
	}
}

func TestIntegrationPauseAbortMaintenanceConflict(t *testing.T) {
	pool := testDB(t)
	e := setupCluster(t, pool, 3)
	ctx := context.Background()
	q := sqlc.New(pool)
	until := time.Now().Add(time.Hour)
	if _, err := q.SetServerMaintenance(ctx, sqlc.SetServerMaintenanceParams{ID: e.servers[e.names[2]], MaintenanceUntil: &until, MaintenanceReason: "test"}); err != nil {
		t.Fatal(err)
	}
	x := newFakeExec()
	release := make(chan struct{})
	x.block[e.names[0]] = release
	x.started[e.names[0]] = make(chan struct{}, 1)
	inst := startInstance(t, pool, "p", x, &fakeProber{})
	alice := Actor{Name: "alice"}

	// Dry run: nothing stored.
	dry, err := inst.mgr.Start(ctx, alice, StartRequest{Target: clusterTarget(e.cluster), Action: restart, DryRun: true})
	if err != nil || dry.ID != uuid.Nil || len(dry.Steps) != 3 || dry.Steps[2].Status != StepSkipped {
		t.Fatalf("dry run = %+v, %v", dry, err)
	}

	ro, err := inst.mgr.Start(ctx, alice, StartRequest{Target: clusterTarget(e.cluster), Action: restart, Strategy: Strategy{BatchSize: 1}})
	if err != nil {
		t.Fatal(err)
	}
	abortOnCleanup(t, inst.mgr, ro.ID)
	if st := stepStatus(ro); st[e.names[2]] != StepSkipped {
		t.Fatalf("maintenance server not skipped: %s", describeSteps(ro))
	}

	// Conflict: another rollout on the same servers.
	if _, err := inst.mgr.Start(ctx, alice, StartRequest{Target: Target{ServerIDs: []uuid.UUID{e.servers[e.names[1]]}}, Action: restart}); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want conflict", err)
	}
	// Invalid requests are rejected.
	if _, err := inst.mgr.Start(ctx, alice, StartRequest{Target: Target{ServerIDs: []uuid.UUID{uuid.New()}}, Action: restart}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}

	<-x.started[e.names[0]]
	if _, err := inst.mgr.Pause(ctx, alice, ro.ID); err != nil {
		t.Fatal(err)
	}
	close(release) // batch 1 finishes; no further batch may start
	time.Sleep(500 * time.Millisecond)
	ro, err = inst.mgr.Get(ctx, ro.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st := stepStatus(ro); ro.Status != StatusPaused || st[e.names[0]] != StepSucceeded || st[e.names[1]] != StepPending {
		t.Fatalf("after pause: %s %s", ro.Status, describeSteps(ro))
	}
	if _, err := inst.mgr.Pause(ctx, alice, ro.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("second pause: %v", err)
	}

	ro, err = inst.mgr.Abort(ctx, alice, ro.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st := stepStatus(ro); ro.Status != StatusAborted || st[e.names[1]] != StepAborted || ro.FinishedAt == nil {
		t.Fatalf("after abort: %s %s", ro.Status, describeSteps(ro))
	}
	if _, err := inst.mgr.Resume(ctx, alice, ro.ID, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("resume after abort: %v", err)
	}
	if x.count(e.names[1]) != 0 || x.count(e.names[2]) != 0 {
		t.Fatal("paused/aborted steps executed")
	}

	// Include maintenance explicitly.
	ro2, err := inst.mgr.Start(ctx, alice, StartRequest{Target: Target{ServerIDs: []uuid.UUID{e.servers[e.names[2]]}}, Action: restart, IncludeMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	abortOnCleanup(t, inst.mgr, ro2.ID)
	waitStatus(t, inst.mgr, ro2.ID, StatusSucceeded, 20*time.Second)
	if x.count(e.names[2]) != 1 {
		t.Fatal("included maintenance server not executed")
	}

	// List with filters.
	list, err := inst.mgr.List(ctx, ListFilter{ClusterID: e.cluster, Limit: 10})
	if err != nil || len(list) != 1 || list[0].ID != ro.ID {
		t.Fatalf("list = %v, %v", list, err)
	}
	list, err = inst.mgr.List(ctx, ListFilter{Statuses: []Status{StatusAborted}, Limit: 1000})
	if err != nil || len(list) == 0 {
		t.Fatalf("list aborted = %v, %v", list, err)
	}
}

func TestIntegrationReconcilePlan(t *testing.T) {
	pool := testDB(t)
	e := setupCluster(t, pool, 3)
	ctx := context.Background()
	q := sqlc.New(pool)
	// s3 gets role "db"; the item is restricted to "db".
	if _, err := q.SetClusterMemberRoles(ctx, sqlc.SetClusterMemberRolesParams{ClusterID: e.cluster, ServerID: e.servers[e.names[2]], Roles: []string{"db"}}); err != nil {
		t.Fatal(err)
	}
	all, err := q.CreateConfigItem(ctx, sqlc.CreateConfigItemParams{ID: uuid.New(), ClusterID: e.cluster, Name: "fwd", Kind: "sysctl",
		Spec: []byte(`{"values":{"net.ipv4.ip_forward":"1"}}`), Roles: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	dbItem, err := q.CreateConfigItem(ctx, sqlc.CreateConfigItemParams{ID: uuid.New(), ClusterID: e.cluster, Name: "pg", Kind: "packages",
		Spec: []byte(`{"installed":["pgcli"]}`), Roles: []string{"db"}})
	if err != nil {
		t.Fatal(err)
	}
	// s1 is in sync for "fwd", the others were never checked.
	if err := q.UpsertDriftReport(ctx, sqlc.UpsertDriftReportParams{ClusterID: e.cluster, ServerID: e.servers[e.names[0]], ItemID: all.ID,
		ItemVersion: 1, InSync: true, Observed: []byte(`{}`), Diff: []byte(`[]`)}); err != nil {
		t.Fatal(err)
	}
	mgr, err := New(Deps{Pool: pool, Jobs: mustEngine(t, pool), Executor: newFakeExec(), Health: &fakeProber{}, Audit: audit.New(pool, discard), Log: discard}, testRolloutConfig())
	if err != nil {
		t.Fatal(err)
	}
	rc := Action{Type: ActionReconcile, Reconcile: &Reconcile{ClusterID: e.cluster}}
	tests := []struct {
		name    string
		req     StartRequest
		want    map[string][]string // server -> item names
		wantErr error
	}{
		{"all members, items by role", StartRequest{Kind: KindReconcile, Target: clusterTarget(e.cluster), Action: rc, DryRun: true},
			map[string][]string{e.names[0]: {"fwd"}, e.names[1]: {"fwd"}, e.names[2]: {"fwd", "pg"}}, nil},
		{"only drifted", StartRequest{Kind: KindReconcile, Target: clusterTarget(e.cluster), Action: rc, OnlyDrifted: true, DryRun: true},
			map[string][]string{e.names[1]: {"fwd"}, e.names[2]: {"fwd", "pg"}}, nil},
		{"one item", StartRequest{Kind: KindReconcile, Target: clusterTarget(e.cluster), DryRun: true,
			Action: Action{Type: ActionReconcile, Reconcile: &Reconcile{ClusterID: e.cluster, ItemIDs: []uuid.UUID{dbItem.ID}}}},
			map[string][]string{e.names[2]: {"pg"}}, nil},
		{"unknown item", StartRequest{Kind: KindReconcile, Target: clusterTarget(e.cluster), DryRun: true,
			Action: Action{Type: ActionReconcile, Reconcile: &Reconcile{ClusterID: e.cluster, ItemIDs: []uuid.UUID{uuid.New()}}}}, nil, ErrNotFound},
		{"non member server", StartRequest{Kind: KindReconcile, Target: Target{ServerIDs: []uuid.UUID{mustServer(t, q)}}, Action: rc, DryRun: true}, nil, ErrInvalid},
		{"unknown cluster", StartRequest{Kind: KindReconcile, Target: clusterTarget(uuid.New()), Action: rc, DryRun: true}, nil, ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ro, err := mgr.Start(ctx, Actor{Name: "alice"}, tt.req)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := map[string][]string{}
			for _, s := range ro.Steps {
				for _, it := range s.Action.Reconcile.Items {
					got[s.ServerName] = append(got[s.ServerName], it.Name)
				}
				slices.Sort(got[s.ServerName])
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Fatalf("plan = %v, want %v", got, tt.want)
			}
		})
	}
}

func mustEngine(t *testing.T, pool *pgxpool.Pool) *jobs.Engine {
	t.Helper()
	eng, err := jobs.New(pool, testJobsConfig("x"), discard)
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

func mustServer(t *testing.T, q *sqlc.Queries) uuid.UUID {
	t.Helper()
	s, err := q.CreateServer(context.Background(), sqlc.CreateServerParams{ID: uuid.New(), Name: "lonely-" + uuid.NewString()[:6], Inventory: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	return s.ID
}

func TestIntegrationCleanupFinished(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	eng, err := jobs.New(pool, testJobsConfig("cleanup"), discard)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testRolloutConfig()
	cfg.Retention.Duration = 180 * 24 * time.Hour
	cfg.CleanupBatchSize = 2 // three expired workflows need two batches
	mgr, err := New(Deps{Pool: pool, Jobs: eng, Executor: newFakeExec(), Health: &fakeProber{}, Audit: audit.New(pool, discard), Log: discard}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mgr.now = func() time.Time { return now }

	day := 24 * time.Hour
	seeds := []struct {
		name     string
		status   string
		finished time.Duration // age; 0 = not finished
		gone     bool
	}{
		{name: "old succeeded", status: "succeeded", finished: 400 * day, gone: true},
		{name: "old failed", status: "failed", finished: 300 * day, gone: true},
		{name: "old aborted", status: "aborted", finished: 200 * day, gone: true},
		{name: "recent succeeded", status: "succeeded", finished: 10 * day},
		{name: "old paused stays", status: "paused", finished: 0},
		{name: "old running stays", status: "running", finished: 0},
	}
	ids := make([]uuid.UUID, len(seeds))
	for i, s := range seeds {
		ids[i] = uuid.New()
		var finished *time.Time
		if s.finished > 0 {
			f := now.Add(-s.finished)
			finished = &f
		}
		created := now.Add(-500 * day)
		if _, err := pool.Exec(ctx, `INSERT INTO workflows (id, kind, name, status, created_at, finished_at) VALUES ($1, 'rollout', $2, $3, $4, $5)`,
			ids[i], s.name, s.status, created, finished); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO workflow_steps (id, workflow_id, idx, batch, server_name) VALUES ($1, $2, 0, 0, 'x')`, uuid.New(), ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = pool.Exec(context.Background(), `DELETE FROM workflows WHERE id = $1`, id)
		}
	})

	n, err := mgr.CleanupFinished(ctx)
	if err != nil || n != 3 {
		t.Fatalf("cleanup = %d %v", n, err)
	}
	for i, s := range seeds {
		var workflows, steps int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM workflows WHERE id = $1), (SELECT count(*) FROM workflow_steps WHERE workflow_id = $1)`, ids[i]).Scan(&workflows, &steps); err != nil {
			t.Fatal(err)
		}
		if gone := workflows == 0 && steps == 0; gone != s.gone || (!s.gone && (workflows != 1 || steps != 1)) {
			t.Fatalf("%s: workflows %d steps %d, want gone=%v", s.name, workflows, steps, s.gone)
		}
	}
	var audits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'rollout.cleanup' AND (details->>'deleted')::int = 3`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("audit entries = %d", audits)
	}
	// Nothing left to delete: no further audit entry.
	if n, err := mgr.CleanupFinished(ctx); err != nil || n != 0 {
		t.Fatalf("second cleanup = %d %v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'rollout.cleanup'`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("idle cleanup wrote an audit entry (%d)", audits)
	}

	// Retention zero keeps everything.
	mgr.cfg.Retention.Duration = 0
	mgr.now = func() time.Time { return now.Add(10000 * day) }
	if n, err := mgr.CleanupFinished(ctx); err != nil || n != 0 {
		t.Fatalf("disabled cleanup = %d %v", n, err)
	}
}
