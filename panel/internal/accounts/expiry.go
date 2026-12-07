package accounts

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Sweeper re-syncs the targets of keys that expired. Several panel instances
// may run it: keys are claimed with FOR UPDATE SKIP LOCKED and marked
// processed in the same transaction that enqueues the sync jobs and writes
// the audit entry.
type Sweeper struct {
	pool  Pool
	audit Auditor
	jobs  Enqueuer
	cfg   Config
	log   *slog.Logger
	now   func() time.Time
}

// NewSweeper creates the expiry sweeper.
func NewSweeper(pool Pool, al Auditor, eq Enqueuer, cfg Config, log *slog.Logger) (*Sweeper, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if pool == nil || al == nil || eq == nil {
		return nil, errors.New("accounts: missing dependency")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Sweeper{pool: pool, audit: al, jobs: eq, cfg: cfg, log: log.With("component", "accounts.expiry"), now: time.Now}, nil
}

// SetClock replaces the clock (tests).
func (s *Sweeper) SetClock(now func() time.Time) { s.now = now }

// Run sweeps every ExpirySweepInterval until ctx ends.
func (s *Sweeper) Run(ctx context.Context) error {
	t := time.NewTicker(s.cfg.ExpirySweepInterval.Duration)
	defer t.Stop()
	for {
		if _, err := s.SweepOnce(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("expiry sweep failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// SweepResult describes one sweep.
type SweepResult struct {
	Keys   []uuid.UUID
	JobIDs []uuid.UUID
}

// SweepOnce handles the keys that expired since the last sweep (at most
// MaxExpiredPerSweep): one sync job per affected target, keys marked
// processed, one audit entry per key (actor "system").
func (s *Sweeper) SweepOnce(ctx context.Context) (SweepResult, error) {
	var res SweepResult
	now := s.now()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		rows, err := q.ClaimExpiredSSHKeys(ctx, sqlc.ClaimExpiredSSHKeysParams{Now: now, MaxKeys: int32(s.cfg.MaxExpiredPerSweep)})
		if err != nil || len(rows) == 0 {
			return err
		}
		ids := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		targets, err := q.ListSSHKeyAssignmentTargets(ctx, ids)
		if err != nil {
			return err
		}
		var jobIDs []uuid.UUID
		for _, p := range GroupTargets(targets, "expiry") {
			rec, err := s.jobs.Enqueue(ctx, tx, KindSync, p, jobEnqueueOptionsSystem(p))
			if err != nil {
				return err
			}
			jobIDs = append(jobIDs, rec.ID)
		}
		if _, err := q.MarkSSHKeysExpiryProcessed(ctx, sqlc.MarkSSHKeysExpiryProcessedParams{Now: now, Ids: ids}); err != nil {
			return err
		}
		for _, r := range rows {
			e := audit.Entry{
				Actor: "system", Action: AuditKeyExpired, TargetKind: "ssh_key", TargetID: r.ID.String(),
				Result:  audit.ResultOK,
				Details: map[string]any{"name": r.Name, "fingerprint": r.Fingerprint, "sync_jobs": idStrings(jobIDs)},
			}
			if r.ExpiresAt != nil {
				e.Details["expires_at"] = r.ExpiresAt.UTC().Format(time.RFC3339)
			}
			if err := s.audit.WriteTx(ctx, tx, e); err != nil {
				return err
			}
		}
		res = SweepResult{Keys: ids, JobIDs: jobIDs}
		return nil
	})
	if err != nil {
		return SweepResult{}, err
	}
	if len(res.Keys) > 0 {
		s.log.Info("expired SSH keys handled", "keys", len(res.Keys), "sync_jobs", len(res.JobIDs))
	}
	return res, nil
}
