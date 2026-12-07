package updates

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Scheduler enqueues updates.refresh jobs for online servers whose last refresh
// attempt is older than RefreshInterval. Jobs of one run are spread randomly
// over RefreshStagger; the dedupe key prevents duplicates across runs and panel
// instances, so several instances may run a scheduler.
type Scheduler struct {
	store Store
	jobs  JobQueue
	cfg   Config
	log   *slog.Logger
	db    sqlc.DBTX
	now   func() time.Time
	rnd   func(n int64) int64
}

// NewScheduler creates the periodic refresh scheduler. db is used for Enqueue
// (normally the pool).
func NewScheduler(store Store, q JobQueue, db sqlc.DBTX, cfg Config, log *slog.Logger) *Scheduler {
	return &Scheduler{store: store, jobs: q, db: db, cfg: cfg, log: log.With("component", "updates.scheduler"),
		now: time.Now, rnd: rand.Int64N}
}

// Run checks every RefreshCheckInterval until ctx ends. It returns at once if
// periodic refresh is disabled.
func (s *Scheduler) Run(ctx context.Context) {
	if !s.cfg.PeriodicRefresh {
		return
	}
	t := time.NewTicker(s.cfg.RefreshCheckInterval.Duration)
	defer t.Stop()
	for {
		if n, err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("periodic update refresh", "err", err)
		} else if n > 0 {
			s.log.Info("update refresh jobs enqueued", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick enqueues refresh jobs for due servers and returns how many were new.
func (s *Scheduler) Tick(ctx context.Context) (int, error) {
	cands, err := s.store.ListRefreshCandidates(ctx)
	if err != nil {
		return 0, err
	}
	now := s.now()
	n := 0
	for _, c := range cands {
		if n >= s.cfg.MaxRefreshesPerCheck {
			break
		}
		if c.LastAttemptAt != nil && now.Sub(*c.LastAttemptAt) < s.cfg.RefreshInterval.Duration {
			continue
		}
		var stagger time.Duration
		if w := int64(s.cfg.RefreshStagger.Duration); w > 0 {
			stagger = time.Duration(s.rnd(w))
		}
		_, err := s.jobs.Enqueue(ctx, s.db, KindRefresh, RefreshPayload{ServerID: c.ID}, jobs.EnqueueOptions{
			RunAt: now.Add(stagger), DedupeKey: refreshDedupeKey(c.ID.String()), CreatedBy: "system",
			TargetKind: "server", TargetID: c.ID.String(),
		})
		var dup *jobs.DuplicateError
		switch {
		case errors.As(err, &dup):
			continue
		case err != nil:
			return n, err
		}
		n++
	}
	return n, nil
}

func refreshDedupeKey(serverID string) string { return KindRefresh + ":" + serverID }
