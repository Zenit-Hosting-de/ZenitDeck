package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
)

const timescaleImage = "timescale/timescaledb:2.17.2-pg16"

// One database container is shared by all integration tests of the package;
// every test uses its own job kinds so tests do not interfere.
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

func testConfig() Config {
	c := DefaultConfig()
	c.Concurrency = 2
	c.PollInterval.Duration = 200 * time.Millisecond
	c.LeaseDuration.Duration = 3 * time.Second
	c.RecoveryInterval.Duration = 200 * time.Millisecond
	c.RetryBackoffBase.Duration = 50 * time.Millisecond
	c.RetryBackoffMax.Duration = 200 * time.Millisecond
	c.WatchPollInterval.Duration = 200 * time.Millisecond
	c.ShutdownGrace.Duration = 100 * time.Millisecond
	return c
}

func newEngine(t *testing.T, pool *pgxpool.Pool, instance string, mutate func(*Config)) *Engine {
	t.Helper()
	c := testConfig()
	c.InstanceID = instance
	if mutate != nil {
		mutate(&c)
	}
	e, err := New(pool, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// start runs the engine until the test ends.
func start(t *testing.T, e *Engine) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = e.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func uniqueKind(t *testing.T, base string) string {
	return fmt.Sprintf("test.%s.%s", base, uuid.NewString()[:8])
}

func waitState(t *testing.T, e *Engine, id uuid.UUID, want State, timeout time.Duration) Record {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		rec, err := e.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if State(rec.State) == want {
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s: state %s (error %q), want %s", id, rec.State, rec.Error, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestIntegrationConcurrencyNoDoubleExecution(t *testing.T) {
	pool := testDB(t)
	kind := uniqueKind(t, "conc")
	var mu sync.Mutex
	runs := map[uuid.UUID]int{}
	var active, maxActive atomic.Int32
	h := func(ctx context.Context, j *Job) (any, error) {
		n := active.Add(1)
		for {
			m := maxActive.Load()
			if n <= m || maxActive.CompareAndSwap(m, n) {
				break
			}
		}
		defer active.Add(-1)
		mu.Lock()
		runs[j.ID]++
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		return map[string]string{"by": j.e.instance}, nil
	}
	a := newEngine(t, pool, "a", nil)
	b := newEngine(t, pool, "b", nil)
	for _, e := range []*Engine{a, b} {
		if err := e.Register(kind, h, KindOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	const n = 60
	ids := make([]uuid.UUID, 0, n)
	for i := range n {
		rec, err := a.Enqueue(context.Background(), pool, kind, map[string]int{"i": i}, EnqueueOptions{CreatedBy: "test"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.ID)
	}
	start(t, a)
	start(t, b)
	byInstance := map[string]int{}
	for _, id := range ids {
		rec := waitState(t, a, id, StateSucceeded, 20*time.Second)
		if rec.Attempts != 1 {
			t.Errorf("job %s attempts = %d", id, rec.Attempts)
		}
		var res map[string]string
		if err := json.Unmarshal(rec.Result, &res); err != nil {
			t.Fatal(err)
		}
		byInstance[res["by"]]++
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range ids {
		if runs[id] != 1 {
			t.Errorf("job %s executed %d times", id, runs[id])
		}
	}
	if maxActive.Load() > 4 {
		t.Errorf("max concurrent handlers = %d, want <= 4 (2 instances x 2 workers)", maxActive.Load())
	}
	if len(byInstance) < 2 {
		t.Logf("note: all jobs ran on one instance: %v", byInstance)
	}
}

func TestIntegrationNotifyWakesImmediately(t *testing.T) {
	pool := testDB(t)
	kind := uniqueKind(t, "notify")
	ran := make(chan time.Time, 1)
	// Long poll interval: only LISTEN/NOTIFY can wake the worker in time.
	a := newEngine(t, pool, "notify-worker", func(c *Config) { c.PollInterval.Duration = time.Minute })
	if err := a.Register(kind, func(context.Context, *Job) (any, error) { ran <- time.Now(); return nil, nil }, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	start(t, a)
	time.Sleep(500 * time.Millisecond) // let the workers go idle and the listener connect
	// Enqueue through another engine instance so the local signal does not apply.
	other := newEngine(t, pool, "notify-producer", nil)
	if err := other.Register(kind, func(context.Context, *Job) (any, error) { return nil, nil }, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if _, err := other.Enqueue(context.Background(), pool, kind, nil, EnqueueOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-ran:
		if d := at.Sub(t0); d > 5*time.Second {
			t.Fatalf("job started after %s", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("job not started: NOTIFY did not wake the worker")
	}
}

func TestIntegrationLeaseExpiryRecovery(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	tests := []struct {
		name        string
		policy      LeasePolicy
		attempts    int
		maxAttempts int
		want        State
		wantRun     bool
	}{
		{"requeue runs again", LeaseRequeue, 1, 3, StateSucceeded, true},
		{"requeue without attempts left fails", LeaseRequeue, 3, 3, StateFailed, false},
		{"fail policy fails", LeaseFail, 1, 3, StateFailed, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind := uniqueKind(t, "lease")
			var runs atomic.Int32
			e := newEngine(t, pool, "survivor", nil)
			if err := e.Register(kind, func(context.Context, *Job) (any, error) { runs.Add(1); return nil, nil },
				KindOptions{OnLeaseExpiry: tt.policy}); err != nil {
				t.Fatal(err)
			}
			rec, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{MaxAttempts: tt.maxAttempts})
			if err != nil {
				t.Fatal(err)
			}
			// Simulate a crashed instance holding an expired lease.
			if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'running', locked_by = 'crashed', attempts = $2,
				locked_until = now() - interval '1 second', started_at = now() WHERE id = $1`, rec.ID, tt.attempts); err != nil {
				t.Fatal(err)
			}
			start(t, e)
			got := waitState(t, e, rec.ID, tt.want, 10*time.Second)
			if (runs.Load() > 0) != tt.wantRun {
				t.Fatalf("handler runs = %d, want run %v", runs.Load(), tt.wantRun)
			}
			if tt.want == StateFailed && got.Error == "" {
				t.Fatal("no error recorded")
			}
		})
	}
}

func TestIntegrationLeaseRenewal(t *testing.T) {
	pool := testDB(t)
	kind := uniqueKind(t, "renew")
	// Lease 1s, handler 2.5s: without renewal the other instance would recover
	// and run the job a second time.
	var runs atomic.Int32
	h := func(ctx context.Context, _ *Job) (any, error) {
		runs.Add(1)
		select {
		case <-time.After(2500 * time.Millisecond):
			return nil, nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	mut := func(c *Config) { c.LeaseDuration.Duration = time.Second }
	a := newEngine(t, pool, "renew-a", mut)
	b := newEngine(t, pool, "renew-b", mut)
	for _, e := range []*Engine{a, b} {
		if err := e.Register(kind, h, KindOptions{MaxAttempts: 3}); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := a.Enqueue(context.Background(), pool, kind, nil, EnqueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	start(t, a)
	start(t, b)
	waitState(t, a, rec.ID, StateSucceeded, 10*time.Second)
	if runs.Load() != 1 {
		t.Fatalf("handler ran %d times", runs.Load())
	}
}

func TestIntegrationCancel(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	kind := uniqueKind(t, "cancel")
	started := make(chan uuid.UUID, 4)
	causes := make(chan error, 4)
	h := func(ctx context.Context, j *Job) (any, error) {
		started <- j.ID
		<-ctx.Done()
		causes <- context.Cause(ctx)
		return nil, ctx.Err()
	}
	runner := newEngine(t, pool, "cancel-runner", func(c *Config) { c.Concurrency = 1 })
	api := newEngine(t, pool, "cancel-api", nil) // other instance: cancel travels via NOTIFY
	for _, e := range []*Engine{runner, api} {
		if err := e.Register(kind, h, KindOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	start(t, runner)

	// Running job canceled from another instance.
	rec, err := api.Enqueue(ctx, pool, kind, nil, EnqueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("job did not start")
	}
	if _, err := api.Cancel(ctx, rec.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-causes:
		if !errors.Is(c, ErrCanceled) {
			t.Fatalf("cause = %v, want ErrCanceled", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handler context not canceled")
	}
	got := waitState(t, api, rec.ID, StateCanceled, time.Second)
	if got.CanceledBy != "alice" {
		t.Fatalf("canceled_by = %q", got.CanceledBy)
	}
	time.Sleep(300 * time.Millisecond) // the runner must not overwrite the state
	waitState(t, api, rec.ID, StateCanceled, time.Second)

	// Queued (scheduled) job: never runs.
	q, err := api.Enqueue(ctx, pool, kind, nil, EnqueueOptions{RunAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.Cancel(ctx, q.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	// Final jobs and unknown ids.
	if _, err := api.Cancel(ctx, q.ID, "bob"); !errors.Is(err, ErrNotCancelable) {
		t.Fatalf("second cancel = %v", err)
	}
	if _, err := api.Cancel(ctx, uuid.New(), "bob"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel unknown = %v", err)
	}
}

func TestIntegrationRetries(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	tests := []struct {
		name        string
		failures    int
		retryable   bool
		maxAttempts int
		want        State
		wantRuns    int32
	}{
		{"succeeds after two transient failures", 2, true, 3, StateSucceeded, 3},
		{"attempts exhausted", 5, true, 3, StateFailed, 3},
		{"permanent error fails at once", 5, false, 3, StateFailed, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind := uniqueKind(t, "retry")
			var runs atomic.Int32
			h := func(context.Context, *Job) (any, error) {
				n := runs.Add(1)
				if int(n) <= tt.failures {
					err := fmt.Errorf("failure %d", n)
					if tt.retryable {
						return nil, Retryable(err)
					}
					return map[string]int{"partial": int(n)}, err
				}
				return map[string]string{"ok": "yes"}, nil
			}
			e := newEngine(t, pool, "retry", nil)
			if err := e.Register(kind, h, KindOptions{MaxAttempts: tt.maxAttempts}); err != nil {
				t.Fatal(err)
			}
			rec, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{})
			if err != nil {
				t.Fatal(err)
			}
			start(t, e)
			got := waitState(t, e, rec.ID, tt.want, 10*time.Second)
			if runs.Load() != tt.wantRuns || got.Attempts != tt.wantRuns {
				t.Fatalf("runs = %d, attempts = %d, want %d", runs.Load(), got.Attempts, tt.wantRuns)
			}
			if tt.want == StateFailed && got.Error == "" {
				t.Fatal("error not stored")
			}
			if tt.name == "permanent error fails at once" && string(got.Result) != `{"partial": 1}` {
				t.Fatalf("partial result = %s", got.Result)
			}
		})
	}
}

func TestIntegrationScheduledRunAt(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	kind := uniqueKind(t, "sched")
	ran := make(chan time.Time, 1)
	e := newEngine(t, pool, "sched", func(c *Config) { c.PollInterval.Duration = 5 * time.Second })
	if err := e.Register(kind, func(context.Context, *Job) (any, error) { ran <- time.Now(); return nil, nil }, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	start(t, e)
	runAt := time.Now().Add(1500 * time.Millisecond)
	if _, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{RunAt: runAt}); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-ran:
		if at.Before(runAt.Add(-50 * time.Millisecond)) {
			t.Fatalf("job ran %s before run_at", runAt.Sub(at))
		}
		// The worker sleeps until the job is due, not a whole poll interval.
		if at.After(runAt.Add(3 * time.Second)) {
			t.Fatalf("job ran %s after run_at", at.Sub(runAt))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("scheduled job did not run")
	}
}

func TestIntegrationDedupeAndWatch(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	kind := uniqueKind(t, "watch")
	release := make(chan struct{})
	e := newEngine(t, pool, "watch", nil)
	if err := e.Register(kind, func(ctx context.Context, j *Job) (any, error) {
		j.Progress("step 1", 10)
		<-release
		j.Log("almost done")
		j.Progress("step 2", 90)
		return map[string]int{"n": 2}, nil
	}, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	rec, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{DedupeKey: "watch:" + kind, TargetKind: "server", TargetID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{DedupeKey: "watch:" + kind})
	var dup *DuplicateError
	if !errors.As(err, &dup) || dup.ExistingID != rec.ID {
		t.Fatalf("duplicate enqueue = %v", err)
	}
	start(t, e)

	var events []Event
	errc := make(chan error, 1)
	go func() {
		errc <- e.Watch(ctx, rec.ID, 0, func(ev Event) error { events = append(events, ev); return nil })
	}()
	time.Sleep(300 * time.Millisecond)
	close(release)
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not end")
	}
	var kinds []string
	var lastSeq int64
	for _, ev := range events {
		if ev.Seq <= lastSeq {
			t.Fatalf("events out of order: %+v", events)
		}
		lastSeq = ev.Seq
		if ev.State == StateRunning {
			continue
		}
		kinds = append(kinds, string(ev.Kind)+":"+string(ev.State)+":"+ev.Message)
	}
	want := []string{"state:queued:queued", "progress::step 1", "log::almost done", "progress::step 2", "state:succeeded:succeeded"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("events = %q, want %q", kinds, want)
	}
	if final := events[len(events)-1]; string(final.Result) != `{"n": 2}` {
		t.Fatalf("final event result = %s", final.Result)
	}
	// After completion the dedupe key is free again.
	if _, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{DedupeKey: "watch:" + kind, RunAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("enqueue after completion: %v", err)
	}
	// Watching a finished job returns the stored events and ends.
	n := 0
	if err := e.Watch(ctx, rec.ID, events[1].Seq, func(Event) error { n++; return nil }); err != nil || n != len(events)-2 {
		t.Fatalf("watch finished job: n=%d err=%v", n, err)
	}
	// List by target.
	list, err := e.List(ctx, ListFilter{TargetKind: "server", TargetID: "x", Kind: kind})
	if err != nil || len(list) != 1 || list[0].ID != rec.ID {
		t.Fatalf("list = %v, %v", list, err)
	}
}

func TestIntegrationEnqueueInTransaction(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	kind := uniqueKind(t, "tx")
	e := newEngine(t, pool, "tx", nil)
	if err := e.Register(kind, func(context.Context, *Job) (any, error) { return nil, nil }, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := e.Enqueue(ctx, tx, kind, nil, EnqueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Get(ctx, rec.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rolled back job visible: %v", err)
	}
	if _, err := e.Enqueue(ctx, pool, "test.unknown", nil, EnqueueOptions{}); !errors.Is(err, ErrUnknownKind) {
		t.Fatalf("unknown kind = %v", err)
	}
	big := make([]byte, DefaultConfig().MaxPayloadBytes+1)
	for i := range big {
		big[i] = 'a'
	}
	if _, err := e.Enqueue(ctx, pool, kind, map[string]string{"x": string(big)}, EnqueueOptions{}); !errors.Is(err, ErrPayloadTooBig) {
		t.Fatalf("big payload = %v", err)
	}
}

func TestIntegrationWatchSynthesizesMissingFinalEvent(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	kind := uniqueKind(t, "synth")
	e := newEngine(t, pool, "synth", func(c *Config) { c.WatchPollInterval.Duration = 100 * time.Millisecond })
	if err := e.Register(kind, func(context.Context, *Job) (any, error) { return nil, nil }, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	rec, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{RunAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	// Final in the jobs table, but the final state event was never stored.
	if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'failed', error = 'boom', finished_at = now() WHERE id = $1`, rec.ID); err != nil {
		t.Fatal(err)
	}
	var got []Event
	if err := e.Watch(ctx, rec.ID, 0, func(ev Event) error { got = append(got, ev); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].State != StateFailed || got[1].Message != "boom" {
		t.Fatalf("events = %+v", got)
	}
	// Nothing newer than what the caller has: return at once.
	n := 0
	start := time.Now()
	if err := e.Watch(ctx, rec.ID, got[0].Seq, func(Event) error { n++; return nil }); err != nil || n != 0 || time.Since(start) > time.Second {
		t.Fatalf("watch = %d events, %v, %s", n, err, time.Since(start))
	}
	if err := e.Watch(ctx, uuid.New(), 0, func(Event) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("watch unknown = %v", err)
	}
}

// TestIntegrationHandlerFailures covers recovered panics and the kind
// timeout; the engine keeps working afterwards.
func TestIntegrationHandlerFailures(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	tests := []struct {
		name         string
		opts         KindOptions
		handler      func(attempt int) HandlerFunc
		want         State
		wantErr      string
		wantAttempts int32
	}{
		{name: "panic fails the job", opts: KindOptions{MaxAttempts: 3},
			handler: func(int) HandlerFunc {
				return func(context.Context, *Job) (any, error) { panic("boom") }
			},
			want: StateFailed, wantErr: "handler panic: boom", wantAttempts: 1},
		{name: "timeout fails the job", opts: KindOptions{MaxAttempts: 3, Timeout: 100 * time.Millisecond},
			handler: func(int) HandlerFunc {
				return func(ctx context.Context, _ *Job) (any, error) { <-ctx.Done(); return nil, context.Cause(ctx) }
			},
			want: StateFailed, wantErr: "job timed out after 100ms", wantAttempts: 1},
		{name: "retryable timeout is retried", opts: KindOptions{MaxAttempts: 3, Timeout: 100 * time.Millisecond},
			handler: func(attempt int) HandlerFunc {
				return func(ctx context.Context, _ *Job) (any, error) {
					if attempt == 1 {
						<-ctx.Done()
						return nil, Retryable(context.Cause(ctx))
					}
					return map[string]bool{"ok": true}, nil
				}
			},
			want: StateSucceeded, wantAttempts: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, healthy := uniqueKind(t, "fail"), uniqueKind(t, "healthy")
			e := newEngine(t, pool, "failures", nil)
			var runs atomic.Int32
			if err := e.Register(kind, func(ctx context.Context, j *Job) (any, error) {
				return tt.handler(int(runs.Add(1)))(ctx, j)
			}, tt.opts); err != nil {
				t.Fatal(err)
			}
			if err := e.Register(healthy, func(context.Context, *Job) (any, error) { return nil, nil }, KindOptions{}); err != nil {
				t.Fatal(err)
			}
			rec, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{})
			if err != nil {
				t.Fatal(err)
			}
			start(t, e)
			got := waitState(t, e, rec.ID, tt.want, 10*time.Second)
			if got.Attempts != tt.wantAttempts || (tt.wantErr != "" && !strings.Contains(got.Error, tt.wantErr)) {
				t.Fatalf("attempts %d error %q, want %d %q", got.Attempts, got.Error, tt.wantAttempts, tt.wantErr)
			}
			// The engine survived the failure.
			next, err := e.Enqueue(ctx, pool, healthy, nil, EnqueueOptions{})
			if err != nil {
				t.Fatal(err)
			}
			waitState(t, e, next.ID, StateSucceeded, 10*time.Second)
		})
	}
}

// TestIntegrationShutdownInterruptsRunningJobs stops the engine while a
// handler runs past jobs.shutdown_grace: requeue kinds are released to the
// queue, fail kinds end failed with "outcome unknown".
func TestIntegrationShutdownInterruptsRunningJobs(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	tests := []struct {
		name      string
		policy    LeasePolicy
		want      State
		wantErr   string
		wantEvent string
		wantCount string
	}{
		{"requeue kind is released", LeaseRequeue, StateQueued, "", ShutdownReleased, telemetry.JobReleased},
		{"fail kind fails as outcome unknown", LeaseFail, StateFailed, ShutdownOutcomeUnknown, ShutdownOutcomeUnknown, telemetry.JobFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind := uniqueKind(t, "shutdown")
			m := telemetry.New()
			c := testConfig()
			c.InstanceID = "shutdown"
			e, err := New(pool, c, slog.New(slog.NewTextHandler(io.Discard, nil)), WithMetrics(m))
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			if err := e.Register(kind, func(ctx context.Context, _ *Job) (any, error) {
				close(started)
				<-ctx.Done() // ignores the shutdown until the grace period ends
				return nil, context.Cause(ctx)
			}, KindOptions{OnLeaseExpiry: tt.policy, MaxAttempts: 3}); err != nil {
				t.Fatal(err)
			}
			rec, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{})
			if err != nil {
				t.Fatal(err)
			}
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { _ = e.Run(runCtx); close(done) }()
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("job did not start")
			}
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("engine did not stop")
			}
			got, err := e.Get(ctx, rec.ID)
			if err != nil {
				t.Fatal(err)
			}
			if State(got.State) != tt.want || got.Error != tt.wantErr {
				t.Fatalf("state %q error %q, want %q %q", got.State, got.Error, tt.want, tt.wantErr)
			}
			evs, err := e.Events(ctx, rec.ID, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			if last := evs[len(evs)-1]; last.Message != tt.wantEvent || last.State != tt.want {
				t.Fatalf("last event %+v, want %q", last, tt.wantEvent)
			}
			if v := testutil.ToFloat64(m.JobsFinished.WithLabelValues(kind, tt.wantCount)); v != 1 {
				t.Fatalf("jobs_finished_total{result=%q} = %v", tt.wantCount, v)
			}
		})
	}
}

// TestIntegrationRetentionCleanup deletes finished top-level jobs older than
// jobs.retention with their children and keeps recent or active jobs.
func TestIntegrationRetentionCleanup(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	kind := uniqueKind(t, "retention")
	e := newEngine(t, pool, "retention", nil)
	if err := e.Register(kind, func(context.Context, *Job) (any, error) { return nil, nil }, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(24 * time.Hour) // never claimed during the test
	enqueue := func(parent uuid.UUID) uuid.UUID {
		t.Helper()
		rec, err := e.Enqueue(ctx, pool, kind, nil, EnqueueOptions{RunAt: future, ParentID: parent})
		if err != nil {
			t.Fatal(err)
		}
		return rec.ID
	}
	finish := func(id uuid.UUID, state State, age time.Duration) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE jobs SET state = $2, finished_at = now() - $3 * interval '1 second' WHERE id = $1`,
			id, string(state), age.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	retention := testConfig().Retention.Duration
	oldParent := enqueue(uuid.Nil)
	oldChild := enqueue(oldParent)
	finish(oldParent, StateSucceeded, retention+time.Hour)
	finish(oldChild, StateFailed, retention+time.Hour)
	oldCanceled := enqueue(uuid.Nil)
	finish(oldCanceled, StateCanceled, retention+time.Hour)
	recent := enqueue(uuid.Nil)
	finish(recent, StateFailed, time.Hour)
	active := enqueue(uuid.Nil) // queued: never deleted
	activeChildOld := enqueue(active)
	finish(activeChildOld, StateSucceeded, retention+time.Hour) // children go with their parent only

	start(t, e)
	exists := func(id uuid.UUID) bool {
		_, err := e.Get(ctx, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for exists(oldParent) || exists(oldCanceled) {
		if time.Now().After(deadline) {
			t.Fatal("old finished jobs were not deleted")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tests := []struct {
		name string
		id   uuid.UUID
		want bool
	}{
		{"old parent deleted", oldParent, false},
		{"its child deleted with it", oldChild, false},
		{"old canceled deleted", oldCanceled, false},
		{"recent finished kept", recent, true},
		{"active kept", active, true},
		{"old child of an active parent kept", activeChildOld, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := exists(tt.id); got != tt.want {
				t.Fatalf("exists = %v, want %v", got, tt.want)
			}
		})
	}
	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM job_events WHERE job_id = ANY($1)`,
		[]uuid.UUID{oldParent, oldChild, oldCanceled}).Scan(&events); err != nil || events != 0 {
		t.Fatalf("events of deleted jobs: %d (%v)", events, err)
	}
}

// TestIntegrationMetrics checks the job metrics after one succeeded, one
// retried (then succeeded) and one failed job, and a recovered lease.
func TestIntegrationMetrics(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	kind := uniqueKind(t, "metrics")
	m := telemetry.New()
	c := testConfig()
	c.InstanceID = "metrics"
	e, err := New(pool, c, slog.New(slog.NewTextHandler(io.Discard, nil)), WithMetrics(m))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	calls := map[string]int{}
	if err := e.Register(kind, func(_ context.Context, j *Job) (any, error) {
		var p struct{ Mode string }
		if err := j.Decode(&p); err != nil {
			return nil, err
		}
		mu.Lock()
		calls[p.Mode]++
		n := calls[p.Mode]
		mu.Unlock()
		switch {
		case p.Mode == "fail":
			return nil, errors.New("permanent")
		case p.Mode == "retry" && n == 1:
			return nil, Retryable(errors.New("transient"))
		}
		return nil, nil
	}, KindOptions{MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}
	// A crashed instance left a running job with an expired lease.
	lost, err := e.Enqueue(ctx, pool, kind, map[string]string{"mode": "ok"}, EnqueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'running', locked_by = 'crashed', attempts = 1,
		locked_until = now() - interval '1 second', started_at = now() WHERE id = $1`, lost.ID); err != nil {
		t.Fatal(err)
	}
	if req, _, err := e.RecoverExpired(ctx); err != nil || req < 1 {
		t.Fatalf("recover = %d, %v", req, err)
	}
	ids := map[string]uuid.UUID{"lost": lost.ID}
	for _, mode := range []string{"ok", "retry", "fail"} {
		rec, err := e.Enqueue(ctx, pool, kind, map[string]string{"mode": mode}, EnqueueOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ids[mode] = rec.ID
	}
	start(t, e)
	waitState(t, e, ids["ok"], StateSucceeded, 10*time.Second)
	waitState(t, e, ids["lost"], StateSucceeded, 10*time.Second)
	waitState(t, e, ids["retry"], StateSucceeded, 10*time.Second)
	waitState(t, e, ids["fail"], StateFailed, 10*time.Second)

	tests := []struct {
		result string
		want   float64
	}{
		{telemetry.JobSucceeded, 3}, // ok, recovered, retry (second attempt)
		{telemetry.JobRetried, 1},
		{telemetry.JobFailed, 1},
		{telemetry.JobCanceled, 0},
		{telemetry.JobLeaseLost, 0},
		{telemetry.JobReleased, 0},
	}
	for _, tt := range tests {
		t.Run(tt.result, func(t *testing.T) {
			if got := testutil.ToFloat64(m.JobsFinished.WithLabelValues(kind, tt.result)); got != tt.want {
				t.Fatalf("jobs_finished_total{kind,result=%q} = %v, want %v", tt.result, got, tt.want)
			}
		})
	}
	if got := testutil.ToFloat64(m.JobsLeaseExpired.WithLabelValues(telemetry.LeaseExpiredRequeued)); got < 1 {
		t.Fatalf("lease expired requeued = %v", got)
	}
	if got := testutil.ToFloat64(m.JobsRunning); got != 0 {
		t.Fatalf("jobs running = %v", got)
	}
	if n := testutil.CollectAndCount(m.JobDuration, "zenitdeck_job_duration_seconds"); n < 1 {
		t.Fatalf("duration series = %d", n)
	}
	queued, err := e.QueuedByKind(ctx)
	if err != nil || queued[kind] != 0 {
		t.Fatalf("queued = %v, %v", queued, err)
	}
}
