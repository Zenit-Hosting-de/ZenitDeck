// Package dbconn separates the database role that owns the schema and applies
// the migrations from the role the panel runs with (docs/SECURITY.md 4.8,
// docs/INSTALL.md 3.3).
//
// Without ZENITDECK_MIGRATION_DATABASE_URL one role does both, as before.
// With it, "zenitdeck-panel migrate" (and "serve" when the variable is set
// for it) connects with the migration role, applies the goose migrations and
// the TimescaleDB policies of the metrics and the Kubernetes metrics (both
// need the owner) and then grants the runtime
// role of ZENITDECK_DATABASE_URL DML privileges only. The runtime role cannot
// create, alter, drop or truncate tables; TimescaleDB background jobs
// (continuous aggregate refresh, retention, compression) run as the owner.
package dbconn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smonitor"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
)

// MigrationEnv is the environment variable with the migration role's URL.
const MigrationEnv = "ZENITDECK_MIGRATION_DATABASE_URL"

// VersionTable is goose's version table; the runtime role may only read it.
const VersionTable = "goose_db_version"

// AppendOnlyTables may only be read and appended to by the runtime role (the
// audit log; its triggers stop UPDATE, DELETE and TRUNCATE in addition).
var AppendOnlyTables = []string{"audit_log"}

// Separate reports whether a separate migration role is configured.
func Separate(cfg config.DBConfig) bool { return cfg.MigrationURL != "" }

// Open connects with url and verifies the connection. maxConns <= 0 keeps
// the pgx default.
func Open(ctx context.Context, url string, maxConns int32) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		// The error of ParseConfig can contain the URL (and its password).
		return nil, errors.New("parse database url: invalid connection string")
	}
	if maxConns > 0 {
		pc.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect database: %w", err)
	}
	return pool, nil
}

// RuntimeRole returns the role name of the runtime connection string (the
// operating system user for URLs without one, as libpq does).
func RuntimeRole(url string) (string, error) {
	pc, err := pgconn.ParseConfig(url)
	if err != nil {
		return "", errors.New("parse database url: invalid connection string")
	}
	if pc.User == "" {
		return "", errors.New("database url names no user")
	}
	return pc.User, nil
}

// Migrate applies the migrations with the migration role, sets the metrics
// policies and grants the runtime role its privileges. It requires
// cfg.DB.MigrationURL (Separate).
func Migrate(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if !Separate(cfg.DB) {
		return errors.New("no migration role configured (" + MigrationEnv + ")")
	}
	role, err := RuntimeRole(cfg.DB.URL)
	if err != nil {
		return err
	}
	pool, err := Open(ctx, cfg.DB.MigrationURL, 4)
	if err != nil {
		return fmt.Errorf("migration role: %w", err)
	}
	defer pool.Close()
	if err := ApplyMigrations(ctx, pool, log); err != nil {
		return err
	}
	// The policies of TimescaleDB can only be changed by the owner of the
	// hypertables. The panel applies them again on start (server.New); with
	// the policies in place that only reads.
	if _, err := metrics.ApplyRetention(ctx, pool, cfg.Metrics, log.With("component", "metrics")); err != nil {
		return fmt.Errorf("metrics retention: %w", err)
	}
	if _, err := k8smonitor.ApplyRetention(ctx, pool, cfg.K8sMonitoring, log.With("component", "k8s.monitor")); err != nil {
		return fmt.Errorf("kubernetes metrics retention: %w", err)
	}
	return GrantRuntime(ctx, pool, role, log)
}

// ApplyMigrations applies all pending embedded goose migrations over pool.
func ApplyMigrations(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	results, err := p.Up(ctx)
	if err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	for _, r := range results {
		log.Info("migration applied", "version", r.Source.Version, "file", r.Source.Path, "duration", r.Duration)
	}
	return nil
}

// TxBeginner starts transactions (pgxpool.Pool, pgx.Conn).
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// GrantRuntime grants role DML privileges on all tables, views and sequences
// of the current schema (owned by the connected migration role), read-only
// access to the goose version table, SELECT and INSERT only on the audit log
// and the same privileges on objects the migration role creates later. It is idempotent and revokes what the panel
// never needs (TRUNCATE, REFERENCES, TRIGGER). A role equal to the
// connected one is left alone (single role setup).
func GrantRuntime(ctx context.Context, db TxBeginner, role string, log *slog.Logger) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var owner, schema string
		var exists, super, member, usage bool
		if err := tx.QueryRow(ctx, `SELECT current_user, current_schema(),
			EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1),
			coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = $1), false)`, role).
			Scan(&owner, &schema, &exists, &super); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("runtime role %q does not exist (create it first, docs/INSTALL.md 3.3)", role)
		}
		if role == owner {
			log.Warn("runtime and migration role are the same: the panel keeps DDL privileges", "role", role)
			return nil
		}
		if super {
			log.Warn("runtime role is a superuser: privileges cannot be restricted", "role", role)
		}
		// A member of the migration role can SET ROLE to it (or inherits its
		// privileges) and keeps every DDL privilege of the owner.
		if err := tx.QueryRow(ctx, `SELECT pg_has_role($1, current_user, 'MEMBER')`, role).Scan(&member); err != nil {
			return err
		}
		if member && !super {
			log.Warn("runtime role is a member of the migration role: it keeps DDL privileges (REVOKE the membership)", "role", role, "owner", owner)
		}
		if err := tx.QueryRow(ctx, `SELECT has_schema_privilege($1, current_schema(), 'USAGE')`, role).Scan(&usage); err != nil {
			return err
		}
		r := pgx.Identifier{role}.Sanitize()
		s := pgx.Identifier{schema}.Sanitize()
		o := pgx.Identifier{owner}.Sanitize()
		stmts := []string{
			// Serialize concurrent grants (several panel instances).
			`SELECT pg_advisory_xact_lock(hashtext('zenitdeck.dbconn.grants'))`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + s + ` TO ` + r,
			`REVOKE TRUNCATE, REFERENCES, TRIGGER ON ALL TABLES IN SCHEMA ` + s + ` FROM ` + r,
			`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ` + s + ` TO ` + r,
			`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ` + s + ` TO ` + r,
			`ALTER DEFAULT PRIVILEGES FOR ROLE ` + o + ` IN SCHEMA ` + s + ` GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO ` + r,
			`ALTER DEFAULT PRIVILEGES FOR ROLE ` + o + ` IN SCHEMA ` + s + ` GRANT USAGE, SELECT ON SEQUENCES TO ` + r,
		}
		if !usage {
			// Usually granted to PUBLIC; only the schema owner can grant it.
			stmts = append(stmts, `GRANT USAGE ON SCHEMA `+s+` TO `+r)
		}
		// Only the migration role changes the schema version; the audit log is
		// append-only.
		revoke := map[string]string{VersionTable: "INSERT, UPDATE, DELETE"}
		for _, t := range AppendOnlyTables {
			revoke[t] = "UPDATE, DELETE"
		}
		for _, t := range append([]string{VersionTable}, AppendOnlyTables...) {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, pgx.Identifier{schema, t}.Sanitize()).Scan(&exists); err != nil {
				return err
			}
			if exists {
				stmts = append(stmts, `REVOKE `+revoke[t]+` ON `+pgx.Identifier{schema, t}.Sanitize()+` FROM `+r)
			}
		}
		for _, q := range stmts {
			if _, err := tx.Exec(ctx, q); err != nil {
				return fmt.Errorf("grant runtime role %s: %w", role, err)
			}
		}
		log.Info("runtime role granted DML privileges", "role", role, "schema", schema, "owner", owner)
		return nil
	})
}

// InsufficientPrivilege reports whether err is PostgreSQL's
// insufficient_privilege (42501), e.g. a runtime role without DDL rights
// trying to change the schema.
func InsufficientPrivilege(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42501")
}
