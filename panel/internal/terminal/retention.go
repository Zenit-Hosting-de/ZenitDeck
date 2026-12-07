package terminal

import (
	"context"
	"log/slog"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
)

// RecordingPurger deletes ended sessions and their recordings (*PGStore).
type RecordingPurger interface {
	DeleteEndedSessions(ctx context.Context, before time.Time, limit int) (int64, error)
}

var _ RecordingPurger = (*PGStore)(nil)

// RetentionOptions configures the recording retention cleanup.
type RetentionOptions struct {
	Config Config
	Store  RecordingPurger
	Audit  Auditor
	Log    *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time
}

// CleanupRecordings deletes every session (and its recording) that ended
// more than terminal.recording_retention ago, in batches of
// cleanup_batch_size. It writes one audit entry when something was deleted,
// so an idle cleanup does not flood the audit log. Retention zero keeps
// everything.
func CleanupRecordings(ctx context.Context, o RetentionOptions) (int64, error) {
	retention := o.Config.RecordingRetention.Duration
	if retention <= 0 {
		return 0, nil
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	cutoff := now().Add(-retention)
	batch := o.Config.CleanupBatchSize
	var total int64
	var err error
	for ctx.Err() == nil {
		var n int64
		n, err = o.Store.DeleteEndedSessions(ctx, cutoff, batch)
		total += n
		if err != nil || n < int64(batch) {
			break
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if total > 0 {
		if o.Log != nil {
			o.Log.Info("terminal recordings deleted (retention)", "count", total, "ended_before", cutoff)
		}
		if o.Audit != nil {
			entry := audit.Entry{
				Time: now(), Actor: "system", Action: "terminal.recordings.cleanup", TargetKind: "terminal_session",
				Details: map[string]any{"deleted": total, "ended_before": cutoff.UTC().Format(time.RFC3339), "retention": retention.String()},
				Result:  audit.ResultOK,
			}
			// The audit write must not be lost when ctx ends mid-cleanup.
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if aerr := o.Audit.Write(actx, entry); aerr != nil && o.Log != nil {
				o.Log.Error("audit write failed", "action", entry.Action, "err", aerr)
			}
			cancel()
		}
	}
	return total, err
}

// RunRecordingCleanup runs CleanupRecordings now and then every
// cleanup_interval until ctx ends. It returns at once when retention is
// zero.
func RunRecordingCleanup(ctx context.Context, o RetentionOptions) {
	if o.Config.RecordingRetention.Duration <= 0 {
		return
	}
	t := time.NewTicker(o.Config.CleanupInterval.Duration)
	defer t.Stop()
	for {
		if _, err := CleanupRecordings(ctx, o); err != nil && ctx.Err() == nil && o.Log != nil {
			o.Log.Error("terminal recording cleanup failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
