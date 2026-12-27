package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	mrand "math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

var kindRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// dbTimeout bounds the engine's own bookkeeping queries.
const dbTimeout = 10 * time.Second

type kindEntry struct {
	h HandlerFunc
	o KindOptions
}

// Engine is the Postgres backed job engine. Create it with New, register the
// handlers, then call Run for the lifetime of the panel.
type Engine struct {
	pool     *pgxpool.Pool
	q        *sqlc.Queries
	cfg      Config
	log      *slog.Logger
	instance string
	hub      *hub
	wake     chan struct{}
	metrics  *telemetry.Metrics

	mu      sync.Mutex
	kinds   map[string]kindEntry
	running map[uuid.UUID]context.CancelCauseFunc
	started bool
}

// Option configures optional parts of the engine.
type Option func(*Engine)

// WithMetrics records the job metrics (zenitdeck_jobs_*) in m. Without it the
// engine records into an unexported set (telemetry.Discard).
func WithMetrics(m *telemetry.Metrics) Option {
	return func(e *Engine) { e.metrics = telemetry.Discard(m) }
}

// New creates an engine.
func New(pool *pgxpool.Pool, cfg Config, log *slog.Logger, opts ...Option) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.InstanceID == "" {
		host, _ := os.Hostname()
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		host = textutil.Clean(host, 64)
		cfg.InstanceID = host + "-" + hex.EncodeToString(b)
	}
	e := &Engine{
		pool: pool, q: sqlc.New(pool), cfg: cfg, log: log.With("component", "jobs"), instance: cfg.InstanceID,
		hub: newHub(), wake: make(chan struct{}, cfg.Concurrency),
		kinds: map[string]kindEntry{}, running: map[uuid.UUID]context.CancelCauseFunc{},
	}
	for _, o := range opts {
		o(e)
	}
	if e.metrics == nil {
		e.metrics = telemetry.Discard(nil)
	}
	return e, nil
}

// Kinds returns the registered job kinds, sorted.
func (e *Engine) Kinds() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	kinds := make([]string, 0, len(e.kinds))
	for k := range e.kinds {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	return kinds
}

// QueuedByKind returns the number of queued jobs per kind (all instances).
func (e *Engine) QueuedByKind(ctx context.Context) (map[string]int64, error) {
	rows, err := e.q.CountQueuedJobsByKind(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Kind] = r.Queued
	}
	return out, nil
}

// InstanceID returns the lock owner name of this instance.
func (e *Engine) InstanceID() string { return e.instance }

// Register adds a handler for a job kind. It must be called before Run.
func (e *Engine) Register(kind string, h HandlerFunc, o KindOptions) error {
	if !kindRe.MatchString(kind) {
		return fmt.Errorf("%w: invalid kind %q", ErrInvalidOptions, kind)
	}
	if h == nil {
		return fmt.Errorf("%w: nil handler for %q", ErrInvalidOptions, kind)
	}
	switch o.OnLeaseExpiry {
	case "":
		o.OnLeaseExpiry = LeaseRequeue
	case LeaseRequeue, LeaseFail:
	default:
		return fmt.Errorf("%w: invalid lease policy %q", ErrInvalidOptions, o.OnLeaseExpiry)
	}
	if o.MaxAttempts < 0 || o.MaxAttempts > 100 || o.Timeout < 0 {
		return fmt.Errorf("%w: max attempts / timeout of %q", ErrInvalidOptions, kind)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return fmt.Errorf("%w: register %q after Run", ErrInvalidOptions, kind)
	}
	if _, dup := e.kinds[kind]; dup {
		return fmt.Errorf("%w: kind %q registered twice", ErrInvalidOptions, kind)
	}
	e.kinds[kind] = kindEntry{h: h, o: o}
	return nil
}

// EnqueueOptions are the optional parameters of Enqueue.
type EnqueueOptions struct {
	// RunAt is the earliest start time; zero = now (database clock).
	RunAt time.Time
	// MaxAttempts overrides the kind default (0 = kind default).
	MaxAttempts int
	// DedupeKey: at most one queued/running job per key; Enqueue returns a
	// *DuplicateError carrying the active job's id otherwise.
	DedupeKey string
	// ParentID links the job to a parent job (e.g. a rollout of step 5).
	ParentID uuid.UUID
	// CreatedBy is the acting user name or "system"; CreatedByID the user id.
	CreatedBy   string
	CreatedByID uuid.UUID
	// TargetKind / TargetID name the audit target (e.g. "server", id).
	TargetKind string
	TargetID   string
	// ID presets the job id (UUIDv7 generated when Nil).
	ID uuid.UUID
}

// Enqueue inserts a job using db, which may be a transaction: the job (and the
// wake-up NOTIFY) only become visible when it commits, so a job can be enqueued
// atomically with its audit entry or other changes. payload is marshaled to
// JSON (json.RawMessage and []byte are used as-is).
func (e *Engine) Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o EnqueueOptions) (Record, error) {
	e.mu.Lock()
	k, ok := e.kinds[kind]
	e.mu.Unlock()
	if !ok {
		return Record{}, fmt.Errorf("%w: %q", ErrUnknownKind, kind)
	}
	var body []byte
	switch p := payload.(type) {
	case nil:
		body = []byte("{}")
	case json.RawMessage:
		body = p
	case []byte:
		body = p
	default:
		var err error
		if body, err = json.Marshal(p); err != nil {
			return Record{}, fmt.Errorf("marshal payload: %w", err)
		}
	}
	if !json.Valid(body) {
		return Record{}, fmt.Errorf("%w: payload is not valid JSON", ErrInvalidOptions)
	}
	if len(body) > e.cfg.MaxPayloadBytes {
		return Record{}, ErrPayloadTooBig
	}
	maxAttempts := o.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = k.o.MaxAttempts
	}
	if maxAttempts == 0 {
		maxAttempts = e.cfg.DefaultMaxAttempts
	}
	if maxAttempts < 1 || maxAttempts > 100 {
		return Record{}, fmt.Errorf("%w: max attempts %d", ErrInvalidOptions, maxAttempts)
	}
	if len(o.DedupeKey) > 200 || len(o.TargetKind) > 64 || len(o.TargetID) > 200 || len(o.CreatedBy) > 200 {
		return Record{}, fmt.Errorf("%w: field too long", ErrInvalidOptions)
	}
	if !textutil.IsClean(o.DedupeKey) || !textutil.IsClean(o.TargetKind) || !textutil.IsClean(o.TargetID) || !textutil.IsClean(o.CreatedBy) {
		return Record{}, fmt.Errorf("%w: field is not valid UTF-8 text", ErrInvalidOptions)
	}
	if containsJSONNUL(body) {
		return Record{}, fmt.Errorf("%w: payload contains NUL character", ErrInvalidOptions)
	}
	id := o.ID
	if id == uuid.Nil {
		var err error
		if id, err = uuid.NewV7(); err != nil {
			return Record{}, err
		}
	}
	var runAt *time.Time
	if !o.RunAt.IsZero() {
		t := o.RunAt.UTC()
		runAt = &t
	}
	q := sqlc.New(db)
	rec, err := q.InsertJob(ctx, sqlc.InsertJobParams{
		ID: id, Kind: kind, Payload: body, RunAt: runAt, MaxAttempts: int32(maxAttempts),
		OnLeaseExpiry: string(k.o.OnLeaseExpiry),
		ParentID:      uuid.NullUUID{UUID: o.ParentID, Valid: o.ParentID != uuid.Nil},
		DedupeKey:     pgtype.Text{String: o.DedupeKey, Valid: o.DedupeKey != ""},
		CreatedBy:     o.CreatedBy, CreatedByUserID: uuid.NullUUID{UUID: o.CreatedByID, Valid: o.CreatedByID != uuid.Nil},
		TargetKind: o.TargetKind, TargetID: o.TargetID,
	})
	if errors.Is(err, pgx.ErrNoRows) && o.DedupeKey != "" {
		active, gerr := q.GetActiveJobByDedupeKey(ctx, pgtype.Text{String: o.DedupeKey, Valid: true})
		if gerr != nil {
			return Record{}, fmt.Errorf("lookup duplicate job: %w", gerr)
		}
		return active, &DuplicateError{ExistingID: active.ID}
	}
	if err != nil {
		return Record{}, fmt.Errorf("insert job: %w", err)
	}
	if _, err := q.InsertJobEvent(ctx, sqlc.InsertJobEventParams{
		JobID: id, Kind: string(EventState), State: string(StateQueued), Message: "queued", Percent: -1,
	}); err != nil {
		return Record{}, fmt.Errorf("insert job event: %w", err)
	}
	if _, err := db.Exec(ctx, "SELECT pg_notify($1, $2)", e.cfg.NotifyChannel, "q"); err != nil {
		return Record{}, fmt.Errorf("notify: %w", err)
	}
	// Same instance: wake immediately (the NOTIFY arrives only after commit).
	e.signal()
	return rec, nil
}

// Get returns a job.
func (e *Engine) Get(ctx context.Context, id uuid.UUID) (Record, error) {
	rec, err := e.q.GetJob(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	return rec, err
}

// ListFilter selects jobs for List. Zero values do not filter.
type ListFilter struct {
	TargetKind string
	TargetID   string
	Kind       string
	ParentID   uuid.UUID
	States     []State
	// BeforeID returns jobs older than this id (keyset paging, newest first).
	BeforeID uuid.UUID
	Limit    int
}

// List returns jobs newest first.
func (e *Engine) List(ctx context.Context, f ListFilter) ([]Record, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 50
	}
	states := make([]string, 0, len(f.States))
	for _, s := range f.States {
		states = append(states, string(s))
	}
	txt := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
	nid := func(id uuid.UUID) uuid.NullUUID { return uuid.NullUUID{UUID: id, Valid: id != uuid.Nil} }
	return e.q.ListJobs(ctx, sqlc.ListJobsParams{
		TargetKind: txt(f.TargetKind), TargetID: txt(f.TargetID), Kind: txt(f.Kind), ParentID: nid(f.ParentID),
		States: states, BeforeID: nid(f.BeforeID), RowLimit: int32(f.Limit),
	})
}

// Events returns stored events with seq > afterSeq.
func (e *Engine) Events(ctx context.Context, id uuid.UUID, afterSeq int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := e.q.ListJobEvents(ctx, sqlc.ListJobEventsParams{JobID: id, AfterSeq: afterSeq, RowLimit: int32(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Event, len(rows))
	for i, r := range rows {
		out[i] = Event{JobID: r.JobID, Seq: r.Seq, Time: r.Ts, Kind: EventKind(r.Kind), State: State(r.State),
			Message: r.Message, Percent: int(r.Percent)}
	}
	return out, nil
}

// Cancel cancels a queued or running job. A running job's handler context is
// canceled with cause ErrCanceled on whichever instance runs it (NOTIFY, with
// the lease renewal as fallback). by is the acting user for the record.
func (e *Engine) Cancel(ctx context.Context, id uuid.UUID, by string) (Record, error) {
	by = textutil.Clean(by, 200)
	rec, err := e.q.CancelJob(ctx, sqlc.CancelJobParams{ID: id, CanceledBy: by})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := e.q.GetJob(ctx, id); errors.Is(gerr, pgx.ErrNoRows) {
			return Record{}, ErrNotFound
		} else if gerr != nil {
			return Record{}, gerr
		}
		return Record{}, ErrNotCancelable
	}
	if err != nil {
		return Record{}, err
	}
	msg := "canceled"
	if by != "" {
		msg = "canceled by " + by
	}
	msg = truncateUTF8(sanitize(msg), e.cfg.MaxMessageLength)
	e.appendEvent(id, EventState, StateCanceled, msg, -1)
	if _, err := e.pool.Exec(ctx, "SELECT pg_notify($1, $2)", e.cfg.NotifyChannel, "c:"+id.String()); err != nil {
		e.log.Warn("notify cancel", "job_id", id, "err", err)
	}
	e.cancelLocal(id)
	return rec, nil
}

// CancelQueuedForTarget cancels the queued (including scheduled and
// waiting-for-retry) jobs of a target in db (e.g. the transaction that
// deletes a server) and returns their ids. Running jobs are not touched.
// Call CanceledQueued with the ids after db committed.
func (e *Engine) CancelQueuedForTarget(ctx context.Context, db sqlc.DBTX, targetKind, targetID, by, reason string) ([]uuid.UUID, error) {
	if !textutil.IsClean(targetKind) || !textutil.IsClean(targetID) {
		return nil, fmt.Errorf("%w: target is not valid UTF-8 text", ErrInvalidOptions)
	}
	by = textutil.Clean(by, 200)
	reason = truncateUTF8(sanitize(reason), e.cfg.MaxMessageLength)
	rows, err := sqlc.New(db).CancelQueuedJobsForTarget(ctx, sqlc.CancelQueuedJobsForTargetParams{
		CanceledBy: by, Error: reason, TargetKind: targetKind, TargetID: targetID,
	})
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids, nil
}

// CanceledQueued records the state event of jobs canceled by
// CancelQueuedForTarget (after the transaction committed) and wakes watchers.
func (e *Engine) CanceledQueued(ids []uuid.UUID, reason string) {
	msg := truncateUTF8(sanitize("canceled: "+reason), e.cfg.MaxMessageLength)
	for _, id := range ids {
		e.appendEvent(id, EventState, StateCanceled, msg, -1)
	}
}

func (e *Engine) cancelLocal(id uuid.UUID) {
	e.mu.Lock()
	cancel := e.running[id]
	e.mu.Unlock()
	if cancel != nil {
		cancel(ErrCanceled)
	}
}

// signal wakes idle workers.
func (e *Engine) signal() {
	for range cap(e.wake) {
		select {
		case e.wake <- struct{}{}:
		default:
			return
		}
	}
}

// Run starts the LISTEN loop, the recovery loop and the workers and blocks
// until ctx is canceled and all workers have finished (running handlers get
// ShutdownGrace before their context is canceled).
func (e *Engine) Run(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return errors.New("jobs: engine already running")
	}
	e.started = true
	kinds := make([]string, 0, len(e.kinds))
	for k := range e.kinds {
		kinds = append(kinds, k)
	}
	e.mu.Unlock()
	slices.Sort(kinds)
	e.metrics.RegisterJobKinds(kinds)
	e.log.Info("job engine started", "instance", e.instance, "concurrency", e.cfg.Concurrency, "kinds", kinds)

	var wg sync.WaitGroup
	wg.Go(func() { e.listenLoop(ctx) })
	wg.Go(func() { e.recoveryLoop(ctx) })
	if len(kinds) > 0 {
		for range e.cfg.Concurrency {
			wg.Go(func() { e.worker(ctx, kinds) })
		}
	}
	wg.Wait()
	e.log.Info("job engine stopped")
	return nil
}

func (e *Engine) worker(ctx context.Context, kinds []string) {
	for ctx.Err() == nil {
		rec, err := e.q.ClaimJob(ctx, sqlc.ClaimJobParams{
			LockedBy: e.instance, LeaseSeconds: e.cfg.LeaseDuration.Seconds(), Kinds: kinds,
		})
		if err == nil {
			e.execute(ctx, rec)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		wait := e.cfg.PollInterval.Duration
		if !errors.Is(err, pgx.ErrNoRows) {
			e.log.Error("claim job", "err", err)
		} else if secs, werr := e.q.NextQueuedWait(ctx, kinds); werr == nil && !math.IsNaN(secs) && secs < wait.Seconds() {
			// A scheduled job: sleep until it is due (at most PollInterval).
			d := time.Duration(max(secs, 0)*float64(time.Second)) + 10*time.Millisecond
			wait = min(wait, max(d, 50*time.Millisecond))
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-e.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

// execute runs one claimed job to completion.
func (e *Engine) execute(engineCtx context.Context, rec Record) {
	e.mu.Lock()
	k := e.kinds[rec.Kind]
	e.mu.Unlock()
	log := e.log.With("job_id", rec.ID, "kind", rec.Kind, "attempt", rec.Attempts)

	// The handler context is not derived from engineCtx: a shutdown first gives
	// running handlers ShutdownGrace to finish.
	jctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	hctx := jctx
	if k.o.Timeout > 0 {
		var tcancel context.CancelFunc
		hctx, tcancel = context.WithTimeoutCause(jctx, k.o.Timeout, fmt.Errorf("job timed out after %s", k.o.Timeout))
		defer tcancel()
	}
	e.mu.Lock()
	e.running[rec.ID] = cancel
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.running, rec.ID)
		e.mu.Unlock()
	}()

	j := &Job{
		ID: rec.ID, Kind: rec.Kind, Payload: json.RawMessage(rec.Payload), Attempt: int(rec.Attempts),
		MaxAttempts: int(rec.MaxAttempts), CreatedBy: rec.CreatedBy, CreatedByID: rec.CreatedByUserID,
		TargetKind: rec.TargetKind, TargetID: rec.TargetID, ParentID: rec.ParentID, e: e,
	}
	if n, err := e.q.CountJobEvents(context.Background(), rec.ID); err == nil {
		j.events = int(n)
	}
	e.appendEvent(rec.ID, EventState, StateRunning, fmt.Sprintf("started (attempt %d of %d) on %s", rec.Attempts, rec.MaxAttempts, e.instance), -1)
	log.Info("job started")

	done := make(chan struct{})
	hbCtx, hbCancel := context.WithCancel(context.Background())
	defer hbCancel()
	var bg sync.WaitGroup
	bg.Go(func() { e.heartbeat(hbCtx, rec.ID, cancel, done) })
	bg.Go(func() {
		select {
		case <-done:
		case <-engineCtx.Done():
			t := time.NewTimer(e.cfg.ShutdownGrace.Duration)
			defer t.Stop()
			select {
			case <-done:
			case <-t.C:
				cancel(ErrShutdown)
			}
		}
	})

	e.metrics.JobsRunning.Inc()
	start := time.Now()
	result, err := safeCall(hctx, k.h, j)
	close(done)
	hbCancel()
	e.metrics.JobDuration.WithLabelValues(rec.Kind).Observe(time.Since(start).Seconds())
	e.metrics.JobsRunning.Dec()
	bg.Wait()

	cause := context.Cause(jctx)
	e.finish(log, rec, k, result, err, cause)
}

func safeCall(ctx context.Context, h HandlerFunc, j *Job) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("handler panic: %v", r)
		}
	}()
	return h(ctx, j)
}

func (e *Engine) heartbeat(hbCtx context.Context, id uuid.UUID, cancel context.CancelCauseFunc, done <-chan struct{}) {
	t := time.NewTicker(max(e.cfg.LeaseDuration.Duration/3, 50*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		ctx, c := context.WithTimeout(hbCtx, dbTimeout)
		n, err := e.q.RenewJobLease(ctx, sqlc.RenewJobLeaseParams{ID: id, LockedBy: e.instance, LeaseSeconds: e.cfg.LeaseDuration.Seconds()})
		if err != nil {
			c()
			if hbCtx.Err() != nil {
				return
			}
			e.log.Warn("renew job lease", "job_id", id, "err", err)
			continue // transient; if the lease really expires another instance recovers the job
		}
		if n == 0 {
			if hbCtx.Err() != nil {
				c()
				return
			}
			rec, gerr := e.q.GetJob(ctx, id)
			c()
			if hbCtx.Err() != nil {
				return
			}
			if gerr == nil && State(rec.State) == StateCanceled {
				cancel(ErrCanceled)
			} else {
				cancel(ErrLeaseLost)
			}
			return
		}
		c()
	}
}

// finish records the outcome of an attempt. All updates are conditional on
// this instance still owning the running job, so a canceled or recovered job
// is never overwritten.
func (e *Engine) finish(log *slog.Logger, rec Record, k kindEntry, result any, herr, cause error) {
	ctx, c := context.WithTimeout(context.Background(), dbTimeout)
	defer c()
	count := func(result string) { e.metrics.JobsFinished.WithLabelValues(rec.Kind, result).Inc() }
	switch {
	case errors.Is(cause, ErrCanceled):
		count(telemetry.JobCanceled)
		log.Info("job canceled")
		return
	case errors.Is(cause, ErrLeaseLost):
		count(telemetry.JobLeaseLost)
		if herr != nil {
			log.Warn("job lease lost; outcome discarded", "err", truncateUTF8(sanitize(herr.Error()), e.cfg.MaxMessageLength))
		} else {
			log.Warn("job lease lost; outcome discarded")
		}
		return
	case errors.Is(cause, ErrShutdown) && herr != nil:
		if k.o.OnLeaseExpiry == LeaseFail {
			if n, err := e.q.FailJob(ctx, sqlc.FailJobParams{ID: rec.ID, LockedBy: e.instance, Error: ShutdownOutcomeUnknown, Result: e.marshalResult(log, result)}); err == nil && n == 1 {
				count(telemetry.JobFailed)
				e.appendEvent(rec.ID, EventState, StateFailed, ShutdownOutcomeUnknown, -1)
			}
		} else if n, err := e.q.ReleaseJob(ctx, sqlc.ReleaseJobParams{ID: rec.ID, LockedBy: e.instance}); err == nil && n == 1 {
			count(telemetry.JobReleased)
			e.appendEvent(rec.ID, EventState, StateQueued, ShutdownReleased, -1)
		}
		log.Info("job interrupted by shutdown")
		return
	}
	if herr == nil {
		n, err := e.q.SucceedJob(ctx, sqlc.SucceedJobParams{ID: rec.ID, LockedBy: e.instance, Result: e.marshalResult(log, result)})
		if err != nil {
			log.Error("store job success", "err", err)
			return
		}
		if n == 1 {
			count(telemetry.JobSucceeded)
			e.appendEvent(rec.ID, EventState, StateSucceeded, "succeeded", 100)
			log.Info("job succeeded")
		}
		return
	}
	msg := truncateUTF8(sanitize(herr.Error()), e.cfg.MaxMessageLength)
	if after, ok := IsRetryable(herr); ok && int(rec.Attempts) < int(rec.MaxAttempts) {
		if after <= 0 {
			after = e.backoff(int(rec.Attempts))
		}
		n, err := e.q.RetryJob(ctx, sqlc.RetryJobParams{ID: rec.ID, LockedBy: e.instance, Error: msg, DelaySeconds: after.Seconds()})
		if err != nil {
			log.Error("requeue job", "err", err)
			return
		}
		if n == 1 {
			count(telemetry.JobRetried)
			e.appendEvent(rec.ID, EventState, StateQueued,
				fmt.Sprintf("attempt %d failed: %s; retrying in %s", rec.Attempts, msg, after.Round(time.Millisecond)), -1)
			log.Warn("job failed, retrying", "err", msg, "retry_in", after)
		}
		return
	}
	n, err := e.q.FailJob(ctx, sqlc.FailJobParams{ID: rec.ID, LockedBy: e.instance, Error: msg, Result: e.marshalResult(log, result)})
	if err != nil {
		log.Error("store job failure", "err", err)
		return
	}
	if n == 1 {
		count(telemetry.JobFailed)
		e.appendEvent(rec.ID, EventState, StateFailed, msg, -1)
		log.Warn("job failed", "err", msg)
	}
}

func (e *Engine) marshalResult(log *slog.Logger, result any) []byte {
	if result == nil {
		return nil
	}
	var b []byte
	if raw, ok := result.(json.RawMessage); ok {
		if !json.Valid(raw) {
			log.Error("marshal job result", "err", "invalid JSON")
			return nil
		}
		b = raw
	} else {
		var err error
		if b, err = json.Marshal(result); err != nil {
			log.Error("marshal job result", "err", err)
			return nil
		}
	}
	return cleanJSONNUL(b)
}

var jsonNULSeq = []byte(`\u0000`)

func containsJSONNUL(b []byte) bool {
	if !bytes.Contains(b, jsonNULSeq) {
		return false
	}
	v, err := decodeJSONUseNumber(b)
	if err != nil {
		return false
	}
	return valueContainsNUL(v)
}

func cleanJSONNUL(b []byte) []byte {
	if !bytes.Contains(b, jsonNULSeq) {
		return b
	}
	v, err := decodeJSONUseNumber(b)
	if err != nil || !valueContainsNUL(v) {
		return b
	}
	cleaned, err := json.Marshal(stripJSONNUL(v))
	if err != nil {
		return nil
	}
	return cleaned
}

func decodeJSONUseNumber(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func valueContainsNUL(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.IndexByte(t, 0) >= 0
	case []any:
		for _, e := range t {
			if valueContainsNUL(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range t {
			if strings.IndexByte(k, 0) >= 0 || valueContainsNUL(e) {
				return true
			}
		}
	}
	return false
}

func stripJSONNUL(v any) any {
	switch t := v.(type) {
	case string:
		return textutil.Clean(t, 0)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = stripJSONNUL(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[textutil.Clean(k, 0)] = stripJSONNUL(e)
		}
		return out
	}
	return v
}

// backoff returns base*2^(attempt-1) capped at max with ±20 % jitter.
func (e *Engine) backoff(attempt int) time.Duration {
	d := e.cfg.RetryBackoffBase.Duration
	maxD := e.cfg.RetryBackoffMax.Duration
	for i := 1; i < attempt && d < maxD; i++ {
		if d > maxD/2 {
			d = maxD
			break
		}
		d *= 2
	}
	d = min(d, maxD)
	jitter := 0.8 + 0.4*mrand.Float64() // #nosec G404 -- retry jitter, not security relevant
	out := float64(d) * jitter
	if out >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return time.Duration(out)
}

// appendEvent stores an event and signals local watchers. Errors are logged.
func (e *Engine) appendEvent(id uuid.UUID, kind EventKind, state State, msg string, percent int) {
	msg = textutil.Clean(msg, 0)
	ctx, c := context.WithTimeout(context.Background(), dbTimeout)
	defer c()
	if _, err := e.q.InsertJobEvent(ctx, sqlc.InsertJobEventParams{
		JobID: id, Kind: string(kind), State: string(state), Message: msg, Percent: int32(percent),
	}); err != nil {
		e.log.Warn("store job event", "job_id", id, "err", err)
		return
	}
	e.hub.publish(id)
}

func (e *Engine) setProgress(id uuid.UUID, msg string, percent int) {
	msg = textutil.Clean(msg, 0)
	ctx, c := context.WithTimeout(context.Background(), dbTimeout)
	defer c()
	if err := e.q.SetJobProgress(ctx, sqlc.SetJobProgressParams{ID: id, LastMessage: msg, Percent: int32(percent)}); err != nil {
		e.log.Warn("store job progress", "job_id", id, "err", err)
	}
}

// listenLoop keeps a LISTEN connection open and reconnects with backoff.
func (e *Engine) listenLoop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := e.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= time.Minute {
			backoff = time.Second
		}
		e.log.Warn("job notification listener stopped; polling until reconnect", "err", err, "retry_in", backoff)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (e *Engine) listenOnce(ctx context.Context) error {
	pc, err := e.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	conn := pc.Hijack() // a LISTENing connection must not go back to the pool
	defer func() {
		cctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		_ = conn.Close(cctx)
		c()
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{e.cfg.NotifyChannel}.Sanitize()); err != nil {
		return err
	}
	e.signal() // catch up with anything enqueued while not listening
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		e.handleNotification(n.Payload)
	}
}

func (e *Engine) handleNotification(payload string) {
	if rest, ok := strings.CutPrefix(payload, "c:"); ok {
		if id, err := uuid.Parse(rest); err == nil {
			e.cancelLocal(id)
		}
		return
	}
	e.signal()
}

// recoveryLoop periodically recovers expired leases and deletes old jobs.
func (e *Engine) recoveryLoop(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	t := time.NewTicker(e.cfg.RecoveryInterval.Duration)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if _, _, err := e.RecoverExpired(ctx); err != nil && ctx.Err() == nil {
			e.log.Error("recover expired jobs", "err", err)
		}
		if ctx.Err() != nil {
			return
		}
		if n, err := e.q.DeleteFinishedJobs(ctx, time.Now().Add(-e.cfg.Retention.Duration)); err != nil && ctx.Err() == nil {
			e.log.Error("delete finished jobs", "err", err)
		} else if n > 0 {
			e.log.Info("deleted finished jobs", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RecoverExpired requeues (policy "requeue", attempts left) or fails running
// jobs whose lease expired. It is called periodically by Run.
func (e *Engine) RecoverExpired(ctx context.Context) (requeued, failed int, err error) {
	req, err := e.q.RequeueExpiredJobs(ctx)
	if err != nil {
		return 0, 0, err
	}
	e.metrics.JobsLeaseExpired.WithLabelValues(telemetry.LeaseExpiredRequeued).Add(float64(len(req)))
	for _, r := range req {
		e.log.Warn("job lease expired, requeued", "job_id", r.ID, "kind", r.Kind)
		e.appendEvent(r.ID, EventState, StateQueued, "lease expired; requeued", -1)
	}
	fl, err := e.q.FailExpiredJobs(ctx)
	if err != nil {
		return len(req), 0, err
	}
	e.metrics.JobsLeaseExpired.WithLabelValues(telemetry.LeaseExpiredFailed).Add(float64(len(fl)))
	for _, r := range fl {
		e.log.Warn("job lease expired, failed", "job_id", r.ID, "kind", r.Kind)
		e.appendEvent(r.ID, EventState, StateFailed, "lease expired; outcome unknown", -1)
	}
	if len(req) > 0 {
		e.signal()
	}
	return len(req), len(fl), nil
}
