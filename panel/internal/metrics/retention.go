package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Mode tells how metrics are stored.
type Mode int

// Modes.
const (
	// ModePlain: plain tables and views; the panel deletes expired rows (RunCleanup).
	ModePlain Mode = iota
	// ModeTimescale: hypertables and continuous aggregates with TimescaleDB policies.
	ModeTimescale
)

func (m Mode) String() string {
	if m == ModeTimescale {
		return "timescaledb"
	}
	return "plain"
}

// DetectMode reports whether the metric tables are TimescaleDB hypertables.
// The extension alone is not enough: it may have been installed after the
// migration ran.
func DetectMode(ctx context.Context, db sqlc.DBTX) (Mode, error) {
	var ext bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&ext); err != nil {
		return ModePlain, fmt.Errorf("detect timescaledb: %w", err)
	}
	if !ext {
		return ModePlain, nil
	}
	var hyper bool
	err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM timescaledb_information.hypertables
		WHERE hypertable_schema = current_schema() AND hypertable_name = 'server_metrics')`).Scan(&hyper)
	if err != nil {
		return ModePlain, fmt.Errorf("detect hypertables: %w", err)
	}
	if hyper {
		return ModeTimescale, nil
	}
	return ModePlain, nil
}

// policyTarget is a relation with its retention.
type policyTarget struct {
	relation  string
	retention func(Config) time.Duration
	compress  bool // raw hypertable with compression enabled in the migration
}

var policyTargets = []policyTarget{
	{"server_metrics", func(c Config) time.Duration { return c.RetentionRaw.Duration }, true},
	{"server_disk_metrics", func(c Config) time.Duration { return c.RetentionRaw.Duration }, true},
	{"server_net_metrics", func(c Config) time.Duration { return c.RetentionRaw.Duration }, true},
	{"server_metrics_1m", func(c Config) time.Duration { return c.Retention1m.Duration }, false},
	{"server_metrics_1h", func(c Config) time.Duration { return c.Retention1h.Duration }, false},
	{"server_disk_metrics_1h", func(c Config) time.Duration { return c.Retention1h.Duration }, false},
}

// ApplyRetention detects the storage mode and, with TimescaleDB, makes the
// retention and compression policies match cfg. It is idempotent: policies that
// already have the configured interval are left alone (their schedule is kept),
// others are replaced. In ModePlain it does nothing; run RunCleanup instead.
func ApplyRetention(ctx context.Context, db TxBeginner, cfg Config, log *slog.Logger) (Mode, error) {
	var mode Mode
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var err error
		mode, err = DetectMode(ctx, tx)
		if err != nil || mode != ModeTimescale {
			return err
		}
		// Serialize concurrent panel instances.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('zenitdeck.metrics.policies'))`); err != nil {
			return err
		}
		for _, t := range policyTargets {
			changed, err := ensurePolicy(ctx, tx, t.relation, "policy_retention", "drop_after", t.retention(cfg))
			if err != nil {
				return fmt.Errorf("retention policy %s: %w", t.relation, err)
			}
			if changed && log != nil {
				log.Info("metrics retention policy set", "relation", t.relation, "drop_after", Duration{t.retention(cfg)}.String())
			}
			if !t.compress {
				continue
			}
			changed, err = ensurePolicy(ctx, tx, t.relation, "policy_compression", "compress_after", cfg.CompressAfter.Duration)
			if err != nil {
				return fmt.Errorf("compression policy %s: %w", t.relation, err)
			}
			if changed && log != nil {
				log.Info("metrics compression policy set", "relation", t.relation, "compress_after", cfg.CompressAfter.String())
			}
		}
		return nil
	})
	return mode, err
}

// ensurePolicy makes the TimescaleDB policy proc on relation have the interval
// want in config key; want == 0 removes it. It reports whether anything changed.
func ensurePolicy(ctx context.Context, tx pgx.Tx, relation, proc, key string, want time.Duration) (bool, error) {
	// Continuous aggregate policies are attached to the materialization hypertable.
	var schema, table string
	err := tx.QueryRow(ctx, `
		SELECT materialization_hypertable_schema, materialization_hypertable_name
		FROM timescaledb_information.continuous_aggregates
		WHERE view_schema = current_schema() AND view_name = $1`, relation).Scan(&schema, &table)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if err := tx.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
			return false, err
		}
		table = relation
	case err != nil:
		return false, err
	}

	var (
		count   int
		matches bool
	)
	// Older TimescaleDB versions (e.g. 2.17) report continuous aggregate policies under the
	// materialization hypertable, newer versions (e.g. 2.32) under the view itself:
	// accept both, otherwise the policy is re-added on every start and fails.
	err = tx.QueryRow(ctx, `
		SELECT count(*), coalesce(bool_and((config->>$4)::interval = make_interval(secs => $5::float8)), false)
		FROM timescaledb_information.jobs
		WHERE proc_name = $1
		  AND ((hypertable_schema = $2 AND hypertable_name = $3)
		    OR (hypertable_schema = current_schema() AND hypertable_name = $6))`,
		proc, schema, table, key, want.Seconds(), relation).Scan(&count, &matches)
	if err != nil {
		return false, err
	}
	if want <= 0 {
		if count == 0 {
			return false, nil
		}
		_, err := tx.Exec(ctx, removeSQL(proc), relation)
		return true, err
	}
	if count == 1 && matches {
		return false, nil
	}
	if count > 0 {
		if _, err := tx.Exec(ctx, removeSQL(proc), relation); err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, addSQL(proc, key), relation, want.Seconds())
	return true, err
}

func removeSQL(proc string) string {
	if proc == "policy_compression" {
		return `SELECT remove_compression_policy($1::regclass, if_exists => true)`
	}
	return `SELECT remove_retention_policy($1::regclass, if_exists => true)`
}

func addSQL(proc, key string) string {
	fn := "add_retention_policy"
	if proc == "policy_compression" {
		fn = "add_compression_policy"
	}
	// justify_hours stores "7 days" instead of "168:00:00" (both compare equal).
	return fmt.Sprintf(`SELECT %s($1::regclass, %s => justify_hours(make_interval(secs => $2::float8)))`, fn, key)
}

// Cleanup deletes raw rows older than the raw retention. It is the retention
// mechanism without TimescaleDB; the plain *_1m / *_1h views aggregate raw data
// and need no cleanup.
func Cleanup(ctx context.Context, db sqlc.DBTX, cfg Config, now time.Time) (int64, error) {
	q := sqlc.New(db)
	before := now.Add(-cfg.RetentionRaw.Duration)
	var total int64
	for _, del := range []func(context.Context, time.Time) (int64, error){
		q.DeleteServerMetricsBefore, q.DeleteServerDiskMetricsBefore, q.DeleteServerNetMetricsBefore,
	} {
		n, err := del(ctx, before)
		if err != nil {
			return total, fmt.Errorf("delete expired metrics: %w", err)
		}
		total += n
	}
	return total, nil
}

// RunCleanup runs Cleanup immediately and then every cfg.CleanupInterval until
// ctx is done. Call it only in ModePlain.
func RunCleanup(ctx context.Context, db sqlc.DBTX, cfg Config, log *slog.Logger) {
	if ctx.Err() != nil || cfg.CleanupInterval.Duration <= 0 {
		return
	}
	run := func() {
		n, err := Cleanup(ctx, db, cfg, time.Now())
		if log == nil {
			return
		}
		switch {
		case err != nil && ctx.Err() == nil:
			log.Warn("metrics cleanup failed", "err", err)
		case n > 0:
			log.Info("expired metrics deleted", "rows", n)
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
