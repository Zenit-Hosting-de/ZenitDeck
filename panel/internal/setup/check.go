package setup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
)

// Level is the severity of a preflight finding.
type Level string

// Finding levels.
const (
	LevelOK    Level = "ok"
	LevelWarn  Level = "warn"
	LevelError Level = "error"
)

// Finding is one result of the installation preflight ("zenitdeck-panel check").
type Finding struct {
	Level   Level
	Check   string
	Message string
}

// CheckOptions are the inputs of CheckFiles.
type CheckOptions struct {
	// ConfigPath is the loaded panel.json ("" if none).
	ConfigPath string
	// EnvPath is the EnvironmentFile to check ("" skips the check).
	EnvPath string
	// MigrationEnvPath is the root-only file with
	// ZENITDECK_MIGRATION_DATABASE_URL ("" skips the check).
	MigrationEnvPath string
	// Now is the clock for certificate expiry (nil: time.Now).
	Now func() time.Time
}

// CheckFiles checks configuration, key material, TLS files and the
// releases directory without touching the database.
func CheckFiles(cfg config.Config, o CheckOptions) []Finding {
	if o.Now == nil {
		o.Now = time.Now
	}
	var out []Finding
	add := func(l Level, check, format string, args ...any) {
		out = append(out, Finding{Level: l, Check: check, Message: fmt.Sprintf(format, args...)})
	}

	if o.ConfigPath != "" {
		if fi, err := os.Stat(o.ConfigPath); err == nil {
			switch perm := fi.Mode().Perm(); {
			case perm&0o002 != 0:
				add(LevelError, "config", "%s is writable by all users (mode %04o)", o.ConfigPath, perm)
			case perm&0o004 != 0:
				add(LevelWarn, "config", "%s is readable by all users (mode %04o, recommended 0640 root:zenitdeck)", o.ConfigPath, perm)
			default:
				add(LevelOK, "config", "%s", o.ConfigPath)
			}
		}
	}
	if o.EnvPath != "" && checkSecretFile(add, "environment file", o.EnvPath) {
		// The service's EnvironmentFile is readable by the panel user: the schema
		// owner's URL does not belong there (docs/INSTALL.md 3.3).
		if b, err := os.ReadFile(o.EnvPath); err == nil { // #nosec G304 -- configured path
			if _, ok := parseEnvValue(b, migrationEnvKey); ok {
				add(LevelWarn, "environment file", "%s sets %s: the schema owner's password is readable by the panel user; move it to migrate.env (0600 root:root, read by zenitdeck-panelctl migrate|check)", o.EnvPath, migrationEnvKey)
			}
		}
	}
	if o.MigrationEnvPath != "" {
		// The owner's password: not for the panel's group (docs/INSTALL.md 3.3).
		// zenitdeck-panelctl refuses such a file (ReadRootOnlyEnv).
		if fi, err := os.Stat(o.MigrationEnvPath); err != nil {
			add(LevelError, "migration env", "%v", err)
		} else if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			add(LevelError, "migration env", "%s has mode %04o; expected 0600 root:root (it holds the password of the schema owner)", o.MigrationEnvPath, perm)
		} else {
			add(LevelOK, "migration env", "%s", o.MigrationEnvPath)
		}
	}

	// Master key.
	switch {
	case cfg.Secrets.MasterKey != "":
		if _, err := crypto.ParseKEK(cfg.Secrets.MasterKey); err != nil {
			add(LevelError, "master key", "ZENITDECK_MASTER_KEY: %v", err)
		} else {
			add(LevelWarn, "master key", "taken from ZENITDECK_MASTER_KEY; prefer secrets.master_key_file (mode 0640 root:zenitdeck) so the key is not part of the process environment")
		}
	case cfg.Secrets.MasterKeyFile != "":
		if checkSecretFile(add, "master key", cfg.Secrets.MasterKeyFile) {
			if _, err := crypto.LoadKEK("", cfg.Secrets.MasterKeyFile); err != nil {
				add(LevelError, "master key", "%v", err)
			}
		}
	default:
		add(LevelError, "master key", "no master key configured (secrets.master_key_file or ZENITDECK_MASTER_KEY); the panel does not start without it")
	}

	// Public TLS.
	switch {
	case cfg.HTTP.Insecure:
		if host, _, err := net.SplitHostPort(cfg.HTTP.Listen); err == nil && !isLoopbackListen(cfg.HTTP.Listen) {
			add(LevelWarn, "tls", "http.insecure serves plain HTTP on %q (host %q); only use it behind a TLS terminating proxy and restrict the port to the proxy", cfg.HTTP.Listen, host)
		} else {
			add(LevelOK, "tls", "plain HTTP on %s for a local TLS terminating reverse proxy", cfg.HTTP.Listen)
		}
		if len(cfg.HTTP.TrustedProxies) == 0 {
			add(LevelWarn, "tls", "http.trusted_proxies is empty: client IPs in the audit log and rate limits will be the proxy's address")
		}
	case cfg.HTTP.TLSCertFile != "":
		checkCert(add, cfg.HTTP.TLSCertFile, cfg.HTTP.TLSKeyFile, cfg.PublicURL, o.Now())
	default:
		add(LevelWarn, "tls", "no http.tls_cert_file: the panel serves a certificate of its internal CA, which browsers and curl do not trust (the install.sh one-liner fails); use an own certificate or a reverse proxy (docs/INSTALL.md)")
	}
	if strings.HasPrefix(cfg.PublicURL, "http://") {
		add(LevelWarn, "public url", "%s is not https: enrollment tokens and sessions travel unencrypted", cfg.PublicURL)
	}

	// Releases.
	if d, err := web.LoadInstallScriptData(web.InstallScriptOptions{PanelURL: cfg.PublicURL, ReleasesDir: cfg.ReleasesDir, AgentVersion: cfg.AgentVersion}); err != nil {
		add(LevelError, "releases", "%v: /install.sh answers 503 until a signed agent release is imported (zenitdeck-panel releases import)", err)
	} else if fp, err := web.ReleaseKeyFingerprint(cfg.ReleasesDir); err != nil {
		add(LevelError, "releases", "%v", err)
	} else if _, err := os.Stat(filepath.Join(cfg.ReleasesDir, "agent", d.Version, "SHA256SUMS")); err != nil {
		add(LevelError, "releases", "agent version %s is not present in %s", d.Version, cfg.ReleasesDir)
	} else {
		add(LevelOK, "releases", "agent %s, release key %s", d.Version, fp)
	}
	return out
}

// checkSecretFile reports the mode of a secret file and returns whether it
// exists and is readable.
func checkSecretFile(add func(Level, string, string, ...any), check, p string) bool {
	fi, err := os.Stat(p)
	if err != nil {
		add(LevelError, check, "%v", err)
		return false
	}
	if problem := SecretModeProblem(fi.Mode()); problem != "" {
		add(LevelError, check, "%s: %s", p, problem)
	} else {
		add(LevelOK, check, "%s (mode %04o)", p, fi.Mode().Perm())
	}
	f, err := os.Open(p) // #nosec G304 -- configured path
	if err != nil {
		add(LevelError, check, "%v", err)
		return false
	}
	_ = f.Close()
	return true
}

func checkCert(add func(Level, string, string, ...any), certFile, keyFile, publicURL string, now time.Time) {
	if keyFile != "" {
		if fi, err := os.Stat(keyFile); err == nil {
			if p := SecretModeProblem(fi.Mode()); p != "" {
				add(LevelError, "tls", "%s: %s", keyFile, p)
			}
		}
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		add(LevelError, "tls", "load certificate: %v", err)
		return
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		add(LevelError, "tls", "parse certificate: %v", err)
		return
	}
	host := strings.TrimPrefix(strings.TrimPrefix(publicURL, "https://"), "http://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if err := leaf.VerifyHostname(host); err != nil {
		add(LevelError, "tls", "certificate does not cover %s: %v", host, err)
	}
	switch left := leaf.NotAfter.Sub(now); {
	case left <= 0:
		add(LevelError, "tls", "certificate expired on %s", leaf.NotAfter.Format(time.RFC3339))
	case left < 14*24*time.Hour:
		add(LevelWarn, "tls", "certificate expires on %s; is the renewal (e.g. certbot) running?", leaf.NotAfter.Format(time.RFC3339))
	default:
		add(LevelOK, "tls", "%s valid until %s", certFile, leaf.NotAfter.Format("2006-01-02"))
	}
}

// Row is the subset of pgx used by CheckDatabase.
type Row interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// MinPostgresVersion is the oldest supported server (server_version_num).
const MinPostgresVersion = 160000

// CheckDatabase checks server version, the TimescaleDB extension and the
// schema version. It only reads.
func CheckDatabase(ctx context.Context, db Row) []Finding {
	var out []Finding
	add := func(l Level, check, format string, args ...any) {
		out = append(out, Finding{Level: l, Check: check, Message: fmt.Sprintf(format, args...)})
	}
	var verNum string
	if err := db.QueryRow(ctx, "SHOW server_version_num").Scan(&verNum); err != nil {
		add(LevelError, "database", "connect: %v", err)
		return out
	}
	if n, err := strconv.Atoi(verNum); err != nil || n < MinPostgresVersion {
		add(LevelError, "database", "PostgreSQL %s is too old (>= 16 required)", verNum)
	} else {
		add(LevelOK, "database", "PostgreSQL %d.%d", n/10000, n%10000)
	}

	var installed, available *string
	err := db.QueryRow(ctx, `SELECT (SELECT extversion FROM pg_extension WHERE extname = 'timescaledb'),
		(SELECT default_version FROM pg_available_extensions WHERE name = 'timescaledb')`).Scan(&installed, &available)
	switch {
	case err != nil:
		add(LevelError, "timescaledb", "%v", err)
	case installed != nil:
		add(LevelOK, "timescaledb", "extension %s installed", *installed)
	case available != nil:
		add(LevelWarn, "timescaledb", "extension %s is available but not created: as superuser run CREATE EXTENSION timescaledb; in the panel database BEFORE the first start, otherwise metrics stay on plain tables (no compression, no aggregate retention)", *available)
	default:
		add(LevelWarn, "timescaledb", "extension not available on the server: metrics use plain tables (no compression, no aggregate retention); see docs/INSTALL.md")
	}

	want, err := EmbeddedSchemaVersion()
	if err != nil {
		add(LevelError, "schema", "%v", err)
		return out
	}
	// Two statements: a subquery on a missing table fails at planning time.
	var have *int64
	var table *string
	err = db.QueryRow(ctx, `SELECT to_regclass('goose_db_version')::text`).Scan(&table)
	if err == nil && table != nil {
		err = db.QueryRow(ctx, `SELECT coalesce(max(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&have)
	}
	switch {
	case err != nil:
		add(LevelError, "schema", "%v", err)
	case have == nil || *have == 0:
		add(LevelWarn, "schema", "empty database: \"zenitdeck-panel migrate\" (or the first start) creates schema version %d", want)
	case *have > want:
		add(LevelError, "schema", "database schema version %d is newer than this binary (%d): a downgrade needs the database backup taken before the upgrade", *have, want)
	case *have < want:
		add(LevelWarn, "schema", "schema version %d, this binary applies migrations up to %d on start (take a backup first)", *have, want)
	default:
		add(LevelOK, "schema", "schema version %d", *have)
	}
	return out
}

// CheckRoles checks the separation of the role that owns the schema and
// migrates from the runtime role (docs/INSTALL.md 3.3). migrator is nil
// without ZENITDECK_MIGRATION_DATABASE_URL (one role does both). It only
// reads.
func CheckRoles(ctx context.Context, runtime, migrator Row) []Finding {
	var out []Finding
	add := func(l Level, format string, args ...any) {
		out = append(out, Finding{Level: l, Check: "database roles", Message: fmt.Sprintf(format, args...)})
	}
	var (
		role                    string
		super, ddlSchema, ddlDB bool
		owned                   int
	)
	err := runtime.QueryRow(ctx, `SELECT current_user, (SELECT rolsuper FROM pg_roles WHERE rolname = current_user),
		has_schema_privilege(current_schema(), 'CREATE'), has_database_privilege(current_database(), 'CREATE'),
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p', 'v', 'm') AND pg_has_role(current_user, c.relowner, 'MEMBER'))`).
		Scan(&role, &super, &ddlSchema, &ddlDB, &owned)
	if err != nil {
		add(LevelError, "runtime role: %v", err)
		return out
	}
	if migrator == nil {
		if super {
			add(LevelWarn, "the panel connects as superuser %s: use a role that owns only the panel database (docs/INSTALL.md 3.3)", role)
		} else {
			add(LevelOK, "%s owns the schema and migrates (one role; a separate migration role is optional, docs/INSTALL.md 3.3)", role)
		}
		return out
	}
	var mig string
	if err := migrator.QueryRow(ctx, `SELECT current_user`).Scan(&mig); err != nil {
		add(LevelError, "migration role (ZENITDECK_MIGRATION_DATABASE_URL): %v", err)
		return out
	}
	if mig == role {
		add(LevelWarn, "ZENITDECK_MIGRATION_DATABASE_URL and ZENITDECK_DATABASE_URL use the same role %s: the runtime role keeps DDL privileges", role)
		return out
	}
	var problems []string
	if super {
		problems = append(problems, "is a superuser")
	}
	if owned > 0 {
		// Owner or member of the owner role (SET ROLE, inherited privileges):
		// either way it can alter and drop the tables.
		problems = append(problems, fmt.Sprintf("owns (or is a member of the owner of) %d tables", owned))
	}
	if ddlSchema {
		problems = append(problems, "may CREATE in the schema")
	}
	if ddlDB {
		problems = append(problems, "may CREATE schemas in the database")
	}
	if len(problems) > 0 {
		add(LevelWarn, "runtime role %s %s: it should have DML privileges only (docs/INSTALL.md 3.3)", role, strings.Join(problems, ", "))
	}
	// Tables of the migration role the runtime role cannot use: missing
	// grants (fixed by "zenitdeck-panel migrate").
	var missing int
	err = migrator.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p', 'v', 'm') AND c.relowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
		  AND NOT (has_table_privilege($1, c.oid, 'SELECT') AND (c.relname = 'goose_db_version' OR (has_table_privilege($1, c.oid, 'INSERT')
		       AND (c.relname = 'audit_log' OR (has_table_privilege($1, c.oid, 'UPDATE') AND has_table_privilege($1, c.oid, 'DELETE'))))))`, role).Scan(&missing)
	switch {
	case err != nil:
		add(LevelError, "migration role: %v", err)
	case missing > 0:
		add(LevelWarn, "runtime role %s lacks privileges on %d tables: run \"zenitdeck-panel migrate\" with ZENITDECK_MIGRATION_DATABASE_URL", role, missing)
	case len(problems) == 0:
		add(LevelOK, "runtime role %s has DML privileges only; migrations as %s", role, mig)
	}
	return out
}

// EmbeddedSchemaVersion returns the highest migration version embedded in
// the binary.
func EmbeddedSchemaVersion() (int64, error) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return 0, err
	}
	var highest int64
	for _, e := range entries {
		num, _, ok := strings.Cut(e.Name(), "_")
		if !ok || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		v, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			continue
		}
		if v > highest {
			highest = v
		}
	}
	if highest == 0 {
		return 0, errors.New("no embedded migrations")
	}
	return highest, nil
}

// Failed reports whether a finding has LevelError.
func Failed(findings []Finding) bool {
	for _, f := range findings {
		if f.Level == LevelError {
			return true
		}
	}
	return false
}
