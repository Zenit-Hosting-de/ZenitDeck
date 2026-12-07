// Package server wires the panel components together: database, key material,
// authentication, enrollment, the agent gateway and the HTTP(S) listeners.
package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// NewLogger creates the process logger from the log configuration.
func NewLogger(cfg config.LogConfig, w io.Writer) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Level)); err != nil {
		return nil, fmt.Errorf("log.level %q: %w", cfg.Level, err)
	}
	opts := &slog.HandlerOptions{Level: level}
	switch strings.ToLower(cfg.Format) {
	case "", "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	}
	return nil, fmt.Errorf("log.format %q must be json or text", cfg.Format)
}

// OpenPool connects to PostgreSQL and verifies the connection.
func OpenPool(ctx context.Context, cfg config.DBConfig) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if cfg.MaxConns > 0 {
		pc.MaxConns = cfg.MaxConns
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

// Migrate applies all pending embedded goose migrations.
func Migrate(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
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

// Deps are the components shared by all subcommands that touch the database.
type Deps struct {
	Cfg    config.Config
	Log    *slog.Logger
	Pool   *pgxpool.Pool
	Q      *sqlc.Queries
	Sealer *crypto.Sealer
	Audit  *audit.Logger
	Auth   *auth.Service
}

// OpenDeps connects to the database and loads the master key. It fails closed:
// without a key encryption key nothing starts.
func OpenDeps(ctx context.Context, cfg config.Config, log *slog.Logger) (*Deps, error) {
	kek, err := crypto.LoadKEK(cfg.Secrets.MasterKey, cfg.Secrets.MasterKeyFile)
	if err != nil {
		return nil, err
	}
	pool, err := OpenPool(ctx, cfg.DB)
	if err != nil {
		return nil, err
	}
	d := &Deps{Cfg: cfg, Log: log, Pool: pool, Q: sqlc.New(pool), Sealer: crypto.NewSealer(kek), Audit: audit.New(pool, log)}
	d.Auth, err = auth.NewService(d.Q, d.Sealer, auth.Options{
		IdleTimeout:       cfg.Auth.SessionIdleTimeout.Duration,
		MaxAge:            cfg.Auth.SessionMaxAge.Duration,
		PendingMFATimeout: cfg.Auth.PendingMFATimeout.Duration,
		MaxFailedLogins:   cfg.Auth.MaxFailedLogins,
		LockoutBase:       cfg.Auth.LockoutBase.Duration,
		Argon2:            auth.Argon2Params{Memory: cfg.Auth.Argon2.MemoryKiB, Time: cfg.Auth.Argon2.Time, Threads: cfg.Auth.Argon2.Threads},
		Issuer:            cfg.Auth.Issuer,
	})
	if err != nil {
		pool.Close()
		return nil, err
	}
	return d, nil
}

// Close releases the database pool.
func (d *Deps) Close() { d.Pool.Close() }

// CreateUser creates a local user with TOTP (used by "admin create") and audits it.
func (d *Deps) CreateUser(ctx context.Context, username, displayName, password string, role auth.Role) (auth.CreateUserResult, error) {
	res, err := d.Auth.CreateUser(ctx, username, displayName, password, role)
	entry := audit.Entry{Actor: "cli", Action: "user.create", TargetKind: "user",
		Details: map[string]any{"username": username, "role": role.String()}}
	if err != nil {
		entry.Result, entry.Error = audit.ResultError, err.Error()
		_ = d.Audit.Write(ctx, entry)
		return res, err
	}
	entry.TargetID = res.User.ID.String()
	if err := d.Audit.Write(ctx, entry); err != nil {
		return res, fmt.Errorf("user %s created but audit failed: %w", username, err)
	}
	return res, nil
}

// VerifyAudit checks the audit hash chain and returns the id of the first broken
// entry (0 when intact).
func (d *Deps) VerifyAudit(ctx context.Context) (int64, error) {
	return d.Audit.Verify(ctx)
}
