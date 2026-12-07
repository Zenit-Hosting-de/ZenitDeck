package k8smonitor

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// TxBeginner starts transactions (*pgxpool.Pool).
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

const metricsTable = "k8s_metrics"

// IsHypertable reports whether k8s_metrics is a TimescaleDB hypertable
// (migration 00015 with TimescaleDB available).
func IsHypertable(ctx context.Context, db sqlc.DBTX) (bool, error) {
	var ext bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&ext); err != nil {
		return false, fmt.Errorf("detect timescaledb: %w", err)
	}
	if !ext {
		return false, nil
	}
	var hyper bool
	err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM timescaledb_information.hypertables
		WHERE hypertable_schema = current_schema() AND hypertable_name = $1)`, metricsTable).Scan(&hyper)
	if err != nil {
		return false, fmt.Errorf("detect hypertable: %w", err)
	}
	return hyper, nil
}

// ApplyRetention makes the TimescaleDB retention and compression policies of
// k8s_metrics match the configuration (idempotent; serialized between panel
// instances). It reports whether k8s_metrics is a hypertable; if not, run
// RunCleanup instead.
func ApplyRetention(ctx context.Context, db TxBeginner, cfg Config, log *slog.Logger) (bool, error) {
	var hyper bool
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var err error
		if hyper, err = IsHypertable(ctx, tx); err != nil || !hyper {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('zenitdeck.k8s_metrics.policies'))`); err != nil {
			return err
		}
		for _, p := range []struct {
			proc, key string
			want      time.Duration
		}{
			{"policy_retention", "drop_after", cfg.Retention.Duration},
			{"policy_compression", "compress_after", cfg.CompressAfter.Duration},
		} {
			changed, err := ensurePolicy(ctx, tx, p.proc, p.key, p.want)
			if err != nil {
				return fmt.Errorf("%s on %s: %w", p.proc, metricsTable, err)
			}
			if changed && log != nil {
				log.Info("k8s metrics policy set", "policy", p.proc, p.key, p.want.String())
			}
		}
		return nil
	})
	return hyper, err
}

func ensurePolicy(ctx context.Context, tx pgx.Tx, proc, key string, want time.Duration) (bool, error) {
	var count int
	var matches bool
	err := tx.QueryRow(ctx, `
		SELECT count(*), coalesce(bool_and((config->>$2)::interval = make_interval(secs => $3::float8)), false)
		FROM timescaledb_information.jobs
		WHERE proc_name = $1 AND hypertable_schema = current_schema() AND hypertable_name = '`+metricsTable+`'`,
		proc, key, want.Seconds()).Scan(&count, &matches)
	if err != nil {
		return false, err
	}
	remove := `SELECT remove_retention_policy('` + metricsTable + `'::regclass, if_exists => true)`
	add := `SELECT add_retention_policy('` + metricsTable + `'::regclass, drop_after => justify_hours(make_interval(secs => $1::float8)))`
	if proc == "policy_compression" {
		remove = `SELECT remove_compression_policy('` + metricsTable + `'::regclass, if_exists => true)`
		add = `SELECT add_compression_policy('` + metricsTable + `'::regclass, compress_after => justify_hours(make_interval(secs => $1::float8)))`
	}
	if want <= 0 {
		if count == 0 {
			return false, nil
		}
		_, err := tx.Exec(ctx, remove)
		return true, err
	}
	if count == 1 && matches {
		return false, nil
	}
	if count > 0 {
		if _, err := tx.Exec(ctx, remove); err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, add, want.Seconds())
	return true, err
}

// Cleanup deletes k8s_metrics rows older than the retention (plain
// PostgreSQL).
func Cleanup(ctx context.Context, db sqlc.DBTX, cfg Config, now time.Time) (int64, error) {
	n, err := sqlc.New(db).DeleteK8sMetricsBefore(ctx, now.Add(-cfg.Retention.Duration))
	if err != nil {
		return 0, fmt.Errorf("delete expired k8s metrics: %w", err)
	}
	return n, nil
}

// RunCleanup runs Cleanup now and every cleanup_interval until ctx ends.
// Call it only when ApplyRetention reported no hypertable.
func RunCleanup(ctx context.Context, db sqlc.DBTX, cfg Config, log *slog.Logger) {
	run := func() {
		n, err := Cleanup(ctx, db, cfg, time.Now())
		switch {
		case err != nil && ctx.Err() == nil:
			log.Warn("k8s metrics cleanup failed", "err", err)
		case n > 0:
			log.Info("expired k8s metrics deleted", "rows", n)
		}
	}
	run()
	t := time.NewTicker(cfg.CleanupInterval.Duration)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}
