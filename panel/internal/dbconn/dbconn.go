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
	"io"
	"log/slog"
	neturl "net/url"
	"regexp"
	"slices"
	"strings"
	"time"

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

const (
	defaultConnectTimeout = 15 * time.Second
	maxConnectTimeout     = 2 * time.Minute
	defaultPingTimeout    = 15 * time.Second
	defaultGrantTimeout   = time.Minute
	redactedPlaceholder   = "[redacted]"
	minBareSecretLen      = 4
)

var (
	urlCredRe    = regexp.MustCompile(`(?i)(postgres(?:ql)?://[^/\s:@]*:)[^\s/?#'"]+@`)
	kvPasswordRe = regexp.MustCompile(`(?i)\b((?:ssl)?password\s*=\s*)('(?:\\.|[^'\\])*'|"(?:\\.|[^"\\])*"|[^\s&;),]+)`)
)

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
	applyConnectTimeoutBounds(pc.ConnConfig)
	sc := secretsFromConfig(url, pc.ConnConfig)
	if err := ctx.Err(); err != nil {
		return nil, scrubError(err, sc)
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", scrubError(err, sc))
	}
	ready := false
	defer func() {
		if !ready {
			pool.Close()
		}
	}()
	pingTimeout := min(max(defaultPingTimeout, pc.ConnConfig.ConnectTimeout), maxConnectTimeout)
	pingCtx, cancel := withDefaultTimeout(ctx, pingTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		return nil, fmt.Errorf("connect database: %w", scrubError(err, sc))
	}
	ready = true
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
	if strings.IndexByte(pc.User, 0) >= 0 {
		return "", errors.New("database url names invalid user")
	}
	return pc.User, nil
}

// Migrate applies the migrations with the migration role, sets the metrics
// policies and grants the runtime role its privileges. It requires
// cfg.DB.MigrationURL (Separate).
func Migrate(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if log == nil {
		log = discardLogger()
	}
	if !Separate(cfg.DB) {
		return errors.New("no migration role configured (" + MigrationEnv + ")")
	}
	role, err := RuntimeRole(cfg.DB.URL)
	if err != nil {
		return err
	}
	sc := mergeSecrets(secretsFromURL(cfg.DB.URL), secretsFromURL(cfg.DB.MigrationURL))
	pool, err := Open(ctx, cfg.DB.MigrationURL, 4)
	if err != nil {
		return fmt.Errorf("migration role: %w", scrubError(err, sc))
	}
	defer pool.Close()
	sc = mergeSecrets(sc, secretsFromConfig("", pool.Config().ConnConfig))
	if err := ApplyMigrations(ctx, pool, log); err != nil {
		return scrubError(err, sc)
	}
	// The policies of TimescaleDB can only be changed by the owner of the
	// hypertables. The panel applies them again on start (server.New); with
	// the policies in place that only reads.
	if _, err := metrics.ApplyRetention(ctx, pool, cfg.Metrics, log.With("component", "metrics")); err != nil {
		return fmt.Errorf("metrics retention: %w", scrubError(err, sc))
	}
	if _, err := k8smonitor.ApplyRetention(ctx, pool, cfg.K8sMonitoring, log.With("component", "k8s.monitor")); err != nil {
		return fmt.Errorf("kubernetes metrics retention: %w", scrubError(err, sc))
	}
	return scrubError(GrantRuntime(ctx, pool, role, log), sc)
}

// ApplyMigrations applies all pending embedded goose migrations over pool.
func ApplyMigrations(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
	if pool == nil {
		return errors.New("apply migrations: nil pool")
	}
	if log == nil {
		log = discardLogger()
	}
	sc := secretsFromConfig("", pool.Config().ConnConfig)
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return fmt.Errorf("migrations: %w", scrubError(err, sc))
	}
	results, err := p.Up(ctx)
	if err != nil {
		return fmt.Errorf("apply migrations: %w", scrubError(err, sc))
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
	if db == nil {
		return errors.New("grant runtime role: nil db")
	}
	if log == nil {
		log = discardLogger()
	}
	if role == "" || strings.IndexByte(role, 0) >= 0 {
		return errors.New("grant runtime role: invalid role name")
	}
	sc := secretsFromTxBeginner(db)
	gctx, cancel := withDefaultTimeout(ctx, defaultGrantTimeout)
	defer cancel()
	err := pgx.BeginFunc(gctx, db, func(tx pgx.Tx) error {
		var owner, schema string
		var exists, super, member, usage bool
		if err := tx.QueryRow(gctx, `SELECT current_user, current_schema(),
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
		if err := tx.QueryRow(gctx, `SELECT pg_has_role($1, current_user, 'MEMBER')`, role).Scan(&member); err != nil {
			return err
		}
		if member && !super {
			log.Warn("runtime role is a member of the migration role: it keeps DDL privileges (REVOKE the membership)", "role", role, "owner", owner)
		}
		if err := tx.QueryRow(gctx, `SELECT has_schema_privilege($1, current_schema(), 'USAGE')`, role).Scan(&usage); err != nil {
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
			if err := tx.QueryRow(gctx, `SELECT to_regclass($1) IS NOT NULL`, pgx.Identifier{schema, t}.Sanitize()).Scan(&exists); err != nil {
				return err
			}
			if exists {
				stmts = append(stmts, `REVOKE `+revoke[t]+` ON `+pgx.Identifier{schema, t}.Sanitize()+` FROM `+r)
			}
		}
		for _, q := range stmts {
			if _, err := tx.Exec(gctx, q); err != nil {
				return fmt.Errorf("grant runtime role %q: %w", role, scrubError(err, sc))
			}
		}
		log.Info("runtime role granted DML privileges", "role", role, "schema", schema, "owner", owner)
		return nil
	})
	return scrubError(err, sc)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func applyConnectTimeoutBounds(cc *pgx.ConnConfig) {
	if cc == nil {
		return
	}
	if cc.ConnectTimeout <= 0 {
		cc.ConnectTimeout = defaultConnectTimeout
	} else if cc.ConnectTimeout > maxConnectTimeout {
		cc.ConnectTimeout = maxConnectTimeout
	}
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

type secretSet struct {
	urls    []string
	secrets []string
}

func secretsFromURL(rawURL string) secretSet {
	var sc secretSet
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return sc
	}
	sc.addURL(trimmed)
	if u, err := neturl.Parse(trimmed); err == nil {
		if u.User != nil {
			if pw, ok := u.User.Password(); ok && pw != "" {
				sc.addPassword(pw)
			}
		}
		for k, vals := range u.Query() {
			lk := strings.ToLower(k)
			if lk == "password" || lk == "sslpassword" {
				for _, v := range vals {
					sc.addPassword(v)
				}
			}
		}
	}
	for _, m := range kvPasswordRe.FindAllStringSubmatch(trimmed, -1) {
		if len(m) >= 3 {
			sc.addPassword(unquoteDSNValue(m[2]))
		}
	}
	return sc.finalize()
}

func secretsFromConfig(rawURL string, cc *pgx.ConnConfig) secretSet {
	sc := secretsFromURL(rawURL)
	if cc == nil {
		return sc
	}
	sc.addPassword(cc.Password)
	if cs := strings.TrimSpace(cc.ConnString()); cs != "" {
		sc = mergeSecrets(sc, secretsFromURL(cs))
	}
	return sc.finalize()
}

func secretsFromTxBeginner(db TxBeginner) secretSet {
	switch t := db.(type) {
	case *pgxpool.Pool:
		if t != nil && t.Config() != nil {
			return secretsFromConfig("", t.Config().ConnConfig)
		}
	case *pgx.Conn:
		if t != nil {
			return secretsFromConfig("", t.Config())
		}
	}
	return secretSet{}
}

func mergeSecrets(a, b secretSet) secretSet {
	out := secretSet{
		urls:    append(slices.Clone(a.urls), b.urls...),
		secrets: append(slices.Clone(a.secrets), b.secrets...),
	}
	return out.finalize()
}

func (s *secretSet) addURL(u string) {
	if u != "" && !slices.Contains(s.urls, u) {
		s.urls = append(s.urls, u)
	}
}

func (s *secretSet) addSecret(v string) {
	if len(v) >= minBareSecretLen && !slices.Contains(s.secrets, v) {
		s.secrets = append(s.secrets, v)
	}
}

func (s *secretSet) addPassword(pw string) {
	if pw == "" {
		return
	}
	s.addSecret(pw)
	s.addSecret(neturl.QueryEscape(pw))
	s.addSecret(neturl.PathEscape(pw))
}

func (s secretSet) finalize() secretSet {
	byLenDesc := func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	}
	slices.SortFunc(s.urls, byLenDesc)
	s.urls = slices.Compact(s.urls)
	slices.SortFunc(s.secrets, byLenDesc)
	s.secrets = slices.Compact(s.secrets)
	return s
}

func unquoteDSNValue(v string) string {
	if len(v) < 2 {
		return v
	}
	q := v[0]
	if (q != '\'' && q != '"') || v[len(v)-1] != q {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) - 2)
	for i := 1; i < len(v)-1; i++ {
		if v[i] == '\\' && i+1 < len(v)-1 {
			i++
		}
		b.WriteByte(v[i])
	}
	return b.String()
}

func (s secretSet) scrub(msg string) string {
	if msg == "" {
		return msg
	}
	for _, u := range s.urls {
		msg = strings.ReplaceAll(msg, u, redactedPlaceholder)
	}
	for _, sec := range s.secrets {
		if strings.ContainsAny(sec, "@&;),") {
			msg = strings.ReplaceAll(msg, sec, redactedPlaceholder)
		}
	}
	msg = urlCredRe.ReplaceAllString(msg, "${1}"+redactedPlaceholder+"@")
	msg = kvPasswordRe.ReplaceAllString(msg, "${1}"+redactedPlaceholder)
	for _, sec := range s.secrets {
		msg = strings.ReplaceAll(msg, sec, redactedPlaceholder)
	}
	return msg
}

type scrubbedError struct {
	msg     string
	targets []error
}

func (e *scrubbedError) Error() string   { return e.msg }
func (e *scrubbedError) Unwrap() []error { return e.targets }

func scrubError(err error, sc secretSet) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	clean := sc.scrub(raw)
	var connectErr *pgconn.ConnectError
	hasConnect := errors.As(err, &connectErr)
	var urlErr *neturl.Error
	hasURL := errors.As(err, &urlErr)
	if clean == raw && !hasConnect && !hasURL {
		return err
	}
	// Strip *pgconn.ConnectError (holds *pgconn.Config with Password) and
	// *net/url.Error (holds raw URL), keeping only safe sentinel targets and
	// a scrubbed copy of *pgconn.PgError.
	var targets []error
	if errors.Is(err, context.Canceled) {
		targets = append(targets, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		targets = append(targets, context.DeadlineExceeded)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		targets = append(targets, cloneScrubbedPgError(pgErr, sc))
	}
	return &scrubbedError{msg: clean, targets: targets}
}

func cloneScrubbedPgError(src *pgconn.PgError, sc secretSet) *pgconn.PgError {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Message = sc.scrub(cp.Message)
	cp.Detail = sc.scrub(cp.Detail)
	cp.Hint = sc.scrub(cp.Hint)
	cp.Where = sc.scrub(cp.Where)
	cp.SchemaName = sc.scrub(cp.SchemaName)
	cp.TableName = sc.scrub(cp.TableName)
	cp.ColumnName = sc.scrub(cp.ColumnName)
	cp.DataTypeName = sc.scrub(cp.DataTypeName)
	cp.ConstraintName = sc.scrub(cp.ConstraintName)
	cp.File = sc.scrub(cp.File)
	cp.Routine = sc.scrub(cp.Routine)
	cp.InternalQuery = sc.scrub(cp.InternalQuery)
	return &cp
}

// InsufficientPrivilege reports whether err is PostgreSQL's
// insufficient_privilege (42501), e.g. a runtime role without DDL rights
// trying to change the schema.
func InsufficientPrivilege(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42501")
}
