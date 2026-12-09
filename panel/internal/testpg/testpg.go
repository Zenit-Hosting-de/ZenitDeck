// Package testpg starts throw-away PostgreSQL/TimescaleDB containers for
// integration tests and applies the panel migrations.
//
// It replaces the per-package copies of the testcontainers boilerplate:
//
//   - tests are skipped in -short mode and when Docker is not reachable;
//   - container starts are retried on transient Docker/registry errors;
//   - a container that still cannot be started skips the test (or fails it
//     with [FailIfUnavailable]);
//   - migration errors always fail the test;
//   - pool, migration provider and container are released via t.Cleanup
//     ([Start]) or [Shared.Close] (one container per package).
//
// The package is only meant to be imported from _test.go files.
package testpg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
)

const (
	// TimescaleImage is the default image (production uses TimescaleDB).
	TimescaleImage = "timescale/timescaledb:2.17.2-pg16"
	// PostgresImage is plain PostgreSQL without the timescaledb extension.
	PostgresImage = "postgres:16-alpine"

	dbName     = "zenitdeck"
	dbUser     = "zenitdeck"
	dbPassword = "zenitdeck"
)

// DB is a started, migrated database.
type DB struct {
	Pool *pgxpool.Pool
	// DSN is the connection string of the container (sslmode=disable).
	DSN string
	// Migrations is the goose provider used for the initial Up; tests can
	// use it for Down/Up round trips. Nil with [WithoutMigrations].
	Migrations *goose.Provider
}

type config struct {
	image           string
	failOnStartErr  bool
	allowOutOfOrder bool
	noMigrations    bool
	attempts        int
	backoff         time.Duration
}

// Option customizes [Start] and [NewShared].
type Option func(*config)

// WithImage selects the container image (default [TimescaleImage]).
func WithImage(image string) Option { return func(c *config) { c.image = image } }

// FailIfUnavailable fails the test instead of skipping it when the container
// cannot be started even after the retries (Docker itself being unreachable
// still skips).
func FailIfUnavailable() Option { return func(c *config) { c.failOnStartErr = true } }

// AllowOutOfOrder applies migrations with goose.WithAllowOutofOrder(true).
func AllowOutOfOrder() Option { return func(c *config) { c.allowOutOfOrder = true } }

// WithoutMigrations leaves the database empty.
func WithoutMigrations() Option { return func(c *config) { c.noMigrations = true } }

func newConfig(opts []Option) config {
	c := config{image: TimescaleImage, attempts: 3, backoff: 2 * time.Second}
	for _, o := range opts {
		o(&c)
	}
	return c
}

// preflight skips the test in -short mode or without a healthy Docker provider.
func preflight(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
}

// Start starts a fresh container for this test, applies the migrations and
// registers cleanup with t.Cleanup.
func Start(t *testing.T, opts ...Option) *DB {
	t.Helper()
	preflight(t)
	cfg := newConfig(opts)
	ctx := context.Background()

	ctr, err := runContainer(ctx, cfg)
	if err != nil {
		unavailable(t, cfg, err)
	}
	testcontainers.CleanupContainer(t, ctr)

	db, closeFn, err := connect(ctx, ctr, cfg)
	t.Cleanup(closeFn)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// Pool is shorthand for Start(t, opts...).Pool.
func Pool(t *testing.T, opts ...Option) *pgxpool.Pool {
	t.Helper()
	return Start(t, opts...).Pool
}

func unavailable(t *testing.T, cfg config, err error) {
	t.Helper()
	if cfg.failOnStartErr {
		t.Fatalf("start %s: %v", cfg.image, err)
	}
	t.Skipf("database container %s not available: %v", cfg.image, err)
}

// Shared lazily starts one container for all tests of a package. Call
// [Shared.Close] from TestMain after m.Run.
type Shared struct {
	cfg     config
	once    sync.Once
	db      *DB
	startEr error // container could not be started -> skip/fail per config
	err     error // container started but setup failed -> fail
	ctr     testcontainers.Container
	closeFn func()
}

// NewShared returns a lazily started per-package database.
func NewShared(opts ...Option) *Shared { return &Shared{cfg: newConfig(opts)} }

// Start returns the shared database, starting it on first use.
func (s *Shared) Start(t *testing.T) *DB {
	t.Helper()
	preflight(t)
	s.once.Do(func() {
		ctx := context.Background()
		ctr, err := runContainer(ctx, s.cfg)
		if err != nil {
			s.startEr = err
			return
		}
		s.ctr = ctr
		s.db, s.closeFn, s.err = connect(ctx, ctr, s.cfg)
	})
	if s.startEr != nil {
		unavailable(t, s.cfg, s.startEr)
	}
	if s.err != nil {
		t.Fatal(s.err)
	}
	if s.db == nil {
		// The first start panicked inside once.Do; never hand out a nil DB.
		t.Fatal("testpg: shared database was not initialized (earlier start panicked)")
	}
	return s.db
}

// Pool is shorthand for s.Start(t).Pool.
func (s *Shared) Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return s.Start(t).Pool
}

// Close releases the pool and terminates the container (if it was started).
func (s *Shared) Close() {
	if s.closeFn != nil {
		s.closeFn()
	}
	if s.ctr != nil {
		_ = testcontainers.TerminateContainer(s.ctr)
	}
}

// runPostgres starts one container; a variable so the retry loop can be
// tested without Docker.
var runPostgres = func(ctx context.Context, image string) (*postgres.PostgresContainer, error) {
	return postgres.Run(ctx, image,
		postgres.WithDatabase(dbName), postgres.WithUsername(dbUser), postgres.WithPassword(dbPassword),
		postgres.BasicWaitStrategies(),
	)
}

// runContainer starts the container, retrying transient failures. A
// half-started container of a failed attempt is terminated.
func runContainer(ctx context.Context, cfg config) (*postgres.PostgresContainer, error) {
	var lastErr error
	for attempt := 1; attempt <= cfg.attempts; attempt++ {
		ctr, err := runPostgres(ctx, cfg.image)
		if err == nil {
			return ctr, nil
		}
		if ctr != nil {
			_ = testcontainers.TerminateContainer(ctr)
		}
		lastErr = err
		if !isTransient(err) || attempt == cfg.attempts {
			break
		}
		time.Sleep(time.Duration(attempt) * cfg.backoff)
	}
	return nil, lastErr
}

// connect opens the pool and applies the migrations. closeFn is always
// non-nil and releases everything connect opened.
func connect(ctx context.Context, ctr *postgres.PostgresContainer, cfg config) (*DB, func(), error) {
	var closers []func()
	closeFn := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return nil, closeFn, fmt.Errorf("connection string: %w", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, closeFn, fmt.Errorf("open pool: %w", err)
	}
	closers = append(closers, pool.Close)
	db := &DB{Pool: pool, DSN: dsn}
	if cfg.noMigrations {
		return db, closeFn, nil
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	closers = append(closers, func() { _ = sqlDB.Close() })
	p, err := newProvider(sqlDB, cfg)
	if err != nil {
		return nil, closeFn, fmt.Errorf("migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return nil, closeFn, fmt.Errorf("migrations up: %w", err)
	}
	db.Migrations = p
	return db, closeFn, nil
}

func newProvider(sqlDB *sql.DB, cfg config) (*goose.Provider, error) {
	var gopts []goose.ProviderOption
	if cfg.allowOutOfOrder {
		gopts = append(gopts, goose.WithAllowOutofOrder(true))
	}
	return goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS, gopts...)
}

// transientMarkers are substrings of Docker daemon / registry / network
// errors that usually go away on retry.
var transientMarkers = []string{
	"connection reset",
	"connection refused",
	"broken pipe",
	"i/o timeout",
	"tls handshake timeout",
	"unexpected eof",
	"context deadline exceeded",
	"timeout",
	"toomanyrequests",
	"too many requests",
	"bad gateway",
	"service unavailable",
	"gateway timeout",
	"internal server error",
	"port is already allocated",
	"address already in use",
	"no such container",
	"is already in progress",
	"container is not running",
	"temporary failure",
}

// isTransient reports whether a container start error is worth retrying.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, m := range transientMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}
