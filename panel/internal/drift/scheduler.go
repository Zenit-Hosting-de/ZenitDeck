package drift

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// SchedulerStore is the database access of the Scheduler (*sqlc.Queries).
type SchedulerStore interface {
	ListClustersDueForDriftCheck(ctx context.Context, checkedBefore time.Time) ([]uuid.UUID, error)
	ListClusterMembers(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ListClusterMembersRow, error)
}

var _ SchedulerStore = (*sqlc.Queries)(nil)

// Enqueuer enqueues jobs (*jobs.Engine).
type Enqueuer interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

var _ Enqueuer = (*jobs.Engine)(nil)

// SchedulerDeps are the dependencies of the Scheduler.
type SchedulerDeps struct {
	Store SchedulerStore
	Jobs  Enqueuer
	// DB is the connection jobs are enqueued with (the pool).
	DB  sqlc.DBTX
	Log *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time
}

// Scheduler enqueues the periodic drift checks (drift.check_interval).
type Scheduler struct {
	d      SchedulerDeps
	checks *Checker
}

// NewScheduler creates the scheduler for the checker's configuration.
func NewScheduler(c *Checker, d SchedulerDeps) (*Scheduler, error) {
	if c == nil || d.Store == nil || d.Jobs == nil || d.DB == nil || d.Log == nil {
		return nil, errors.New("drift scheduler: missing dependency")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	d.Log = d.Log.With("component", "drift-scheduler")
	return &Scheduler{d: d, checks: c}, nil
}

// pollInterval is how often due clusters are looked up: a quarter of the
// check interval, at least one minute and at most one hour.
func pollInterval(checkInterval time.Duration) time.Duration {
	return min(max(checkInterval/4, time.Minute), time.Hour)
}

// EnqueueDue enqueues a full drift.check (skipping unavailable servers) for
// every cluster with configuration items whose newest report is older than
// the check interval. Clusters without an available member are skipped, a
// cluster with an active full check keeps it (dedupe key
// "drift.check:<cluster>"). It returns the number of enqueued jobs.
func (s *Scheduler) EnqueueDue(ctx context.Context) (int, error) {
	interval := s.checks.cfg.CheckInterval.Duration
	if interval <= 0 {
		return 0, nil
	}
	now := s.d.Now()
	due, err := s.d.Store.ListClustersDueForDriftCheck(ctx, now.Add(-interval))
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, id := range due {
		if ctx.Err() != nil {
			break
		}
		members, err := s.d.Store.ListClusterMembers(ctx, id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		available := 0
		for _, m := range members {
			if s.checks.available(m, now) {
				available++
			}
		}
		if available == 0 {
			continue
		}
		_, err = s.d.Jobs.Enqueue(ctx, s.d.DB, KindCheck, CheckPayload{ClusterID: id, SkipUnavailable: true}, jobs.EnqueueOptions{
			DedupeKey: "drift.check:" + id.String(), CreatedBy: "system", TargetKind: "cluster", TargetID: id.String(),
		})
		var dup *jobs.DuplicateError
		switch {
		case errors.As(err, &dup):
		case err != nil:
			errs = append(errs, err)
		default:
			n++
		}
	}
	if n > 0 {
		s.d.Log.Info("periodic drift checks enqueued", "count", n)
	}
	if err := ctx.Err(); err != nil {
		errs = append(errs, err)
	}
	return n, errors.Join(errs...)
}

// Run looks for due clusters at once and then periodically until ctx ends.
// It returns at once when drift.check_interval is zero.
func (s *Scheduler) Run(ctx context.Context) {
	interval := s.checks.cfg.CheckInterval.Duration
	if interval <= 0 {
		return
	}
	t := time.NewTicker(pollInterval(interval))
	defer t.Stop()
	for {
		if _, err := s.EnqueueDue(ctx); err != nil && ctx.Err() == nil {
			s.d.Log.Warn("periodic drift check", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
