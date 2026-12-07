package backups

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// TickResult reports what one scheduler tick did.
type TickResult struct {
	Backups      int
	RestoreTests int
	Skipped      int
	// Failed counts claimed jobs whose activation failed; their next time
	// was advanced nevertheless.
	Failed      int
	StaleFailed int64
}

// Tick queues due scheduled backups and restore tests and advances their
// next times. Jobs are claimed with FOR UPDATE SKIP LOCKED, so several panel
// instances can run the scheduler. A server with an active run of the same
// kind is skipped for this activation.
//
// Each claimed job is queued in its own savepoint: an error for one job
// (enqueue, constraint, server lookup) rolls back only that job's runs, is
// logged with the job id and name and counted
// (zenitdeck_backup_scheduler_job_errors_total), and the job's next time is
// still advanced, so one broken job can neither block the other jobs of the
// batch nor fail again on every tick.
func (s *Service) Tick(ctx context.Context) (res TickResult, err error) {
	defer func() { s.m.tick(err, s.now()) }()
	stale, err := s.q.FailStaleBackupRuns(ctx)
	if err != nil {
		return res, err
	}
	res.StaleFailed = int64(len(stale))
	for _, kind := range stale {
		s.m.runFinished(kind, StatusFailed)
	}
	now := s.now()
	system := Actor{Name: "system"}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)

	due, err := q.ClaimDueBackupJobs(ctx, sqlc.ClaimDueBackupJobsParams{NextRunAt: &now, Limit: int32(s.cfg.SchedulerBatch)})
	if err != nil {
		return res, err
	}
	for _, j := range due {
		runs, ok := s.activate(ctx, tx, j, RunBackup, system)
		res.Backups += runs
		if !ok {
			res.Failed++
		} else if runs == 0 {
			res.Skipped++
		}
		if err := q.SetBackupJobNextRun(ctx, sqlc.SetBackupJobNextRunParams{ID: j.ID, NextRunAt: s.nextFireOf(j, j.Schedule, "schedule", now)}); err != nil {
			return res, err
		}
	}
	tests, err := q.ClaimDueRestoreTests(ctx, sqlc.ClaimDueRestoreTestsParams{NextRestoreTestAt: &now, Limit: int32(s.cfg.SchedulerBatch)})
	if err != nil {
		return res, err
	}
	for _, j := range tests {
		runs, ok := s.activate(ctx, tx, j, RunRestoreTest, system)
		res.RestoreTests += runs
		if !ok {
			res.Failed++
		} else if runs == 0 {
			res.Skipped++
		}
		if err := q.SetBackupJobNextRestoreTest(ctx, sqlc.SetBackupJobNextRestoreTestParams{ID: j.ID,
			NextRestoreTestAt: s.nextFireOf(j, j.RestoreTestSchedule, "restore_test_schedule", now)}); err != nil {
			return res, err
		}
	}
	return res, tx.Commit(ctx)
}

// activate queues the scheduled runs of one job in a savepoint of tx. On
// an error the savepoint is rolled back (nothing of this job is queued), the
// error is logged and counted, and ok is false.
func (s *Service) activate(ctx context.Context, tx pgx.Tx, j sqlc.BackupJob, kind string, a Actor) (runs int, ok bool) {
	sp, err := tx.Begin(ctx)
	if err == nil {
		runs, err = s.queueScheduled(ctx, sp, sqlc.New(sp), j, kind, a)
		if err == nil {
			err = sp.Commit(ctx)
		}
		if err != nil {
			_ = sp.Rollback(context.WithoutCancel(ctx))
		}
	}
	if err != nil {
		s.m.jobError(kind)
		s.log.Error("backups: scheduled activation failed", "job_id", j.ID, "job", j.Name, "kind", kind, "err", err)
		return 0, false
	}
	return runs, true
}

// nextFireOf is nextFire plus a warning when a non-empty schedule yields no
// next time (invalid expression or time zone): the schedule is then off.
func (s *Service) nextFireOf(j sqlc.BackupJob, expr, field string, now time.Time) *time.Time {
	next := nextFire(expr, j.Timezone, now)
	if next == nil && expr != "" {
		s.log.Warn("backups: schedule has no next time, scheduling disabled for the job", "job_id", j.ID, "job", j.Name,
			"field", field, "expression", expr, "timezone", j.Timezone)
	}
	return next
}

func (s *Service) queueScheduled(ctx context.Context, tx sqlc.DBTX, q *sqlc.Queries, j sqlc.BackupJob, kind string, a Actor) (int, error) {
	servers, err := s.jobServers(ctx, q, j)
	if err != nil {
		s.log.Warn("backups: scheduled run skipped", "job_id", j.ID, "job", j.Name, "kind", kind, "err", err)
		s.m.skipped(kind)
		return 0, nil
	}
	n := 0
	for _, srv := range servers {
		_, err := s.queueRun(ctx, tx, j, srv, kind, TriggerSchedule, "", nil, a)
		if errors.Is(err, ErrBusy) {
			s.log.Warn("backups: scheduled run skipped (previous run still active)", "job_id", j.ID, "job", j.Name, "server", srv.Name, "kind", kind)
			s.m.skipped(kind)
			continue
		}
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// RunScheduler calls Tick every SchedulerInterval until ctx ends.
func (s *Service) RunScheduler(ctx context.Context) {
	t := time.NewTicker(s.cfg.SchedulerInterval.Duration)
	defer t.Stop()
	for {
		if res, err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("backups: scheduler tick", "err", err)
		} else if res.Backups+res.RestoreTests+res.Failed > 0 || res.StaleFailed > 0 {
			s.log.Info("backups: scheduler", "backups", res.Backups, "restore_tests", res.RestoreTests,
				"skipped", res.Skipped, "failed", res.Failed, "stale_failed", res.StaleFailed)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
