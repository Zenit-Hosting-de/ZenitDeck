package setup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
)

const maxMasterKeyFileSize = 4096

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
		fi, err := os.Lstat(o.ConfigPath)
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			add(LevelError, "config", "%s", scrubError(err))
		case err == nil && fi.Mode()&fs.ModeSymlink != 0:
			add(LevelError, "config", "%s is a symlink (refusing to follow)", o.ConfigPath)
		case err == nil && !fi.Mode().IsRegular():
			add(LevelError, "config", "%s is not a regular file", o.ConfigPath)
		case err == nil:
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
		if b, err := readNoFollow(o.EnvPath, maxEnvFileSize); err == nil {
			if _, ok := parseEnvValue(b, migrationEnvKey); ok {
				add(LevelWarn, "environment file", "%s sets %s: the schema owner's password is readable by the panel user; move it to migrate.env (0600 root:root, read by zenitdeck-panelctl migrate|check)", o.EnvPath, migrationEnvKey)
			}
			clear(b)
		}
	}
	if o.MigrationEnvPath != "" {
		// The owner's password: not for the panel's group (docs/INSTALL.md 3.3).
		// zenitdeck-panelctl refuses such a file (ReadRootOnlyEnv).
		fi, err := os.Lstat(o.MigrationEnvPath)
		switch {
		case err != nil:
			add(LevelError, "migration env", "%s", scrubError(err))
		case fi.Mode()&fs.ModeSymlink != 0:
			add(LevelError, "migration env", "%s is a symlink (refusing to follow)", o.MigrationEnvPath)
		case !fi.Mode().IsRegular():
			add(LevelError, "migration env", "%s is not a regular file", o.MigrationEnvPath)
		case fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0:
			add(LevelError, "migration env", "%s sets setuid/setgid bit; expected 0600 root:root (it holds the password of the schema owner)", o.MigrationEnvPath)
		case fi.Mode().Perm()&0o077 != 0:
			add(LevelError, "migration env", "%s has mode %04o; expected 0600 root:root (it holds the password of the schema owner)", o.MigrationEnvPath, fi.Mode().Perm())
		default:
			add(LevelOK, "migration env", "%s", o.MigrationEnvPath)
		}
	}

	// Master key.
	switch {
	case cfg.Secrets.MasterKey != "":
		if _, err := crypto.ParseKEK(cfg.Secrets.MasterKey); err != nil {
			add(LevelError, "master key", "ZENITDECK_MASTER_KEY: %s", scrubError(err))
		} else {
			add(LevelWarn, "master key", "taken from ZENITDECK_MASTER_KEY; prefer secrets.master_key_file (mode 0640 root:zenitdeck) so the key is not part of the process environment")
		}
	case cfg.Secrets.MasterKeyFile != "":
		if checkSecretFile(add, "master key", cfg.Secrets.MasterKeyFile) {
			data, err := readNoFollow(cfg.Secrets.MasterKeyFile, maxMasterKeyFileSize)
			if err != nil {
				add(LevelError, "master key", "read master key file: %s", scrubError(err))
			} else {
				_, perr := crypto.ParseKEK(string(data))
				clear(data)
				if perr != nil {
					add(LevelError, "master key", "%s", scrubError(perr))
				}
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
	if strings.HasPrefix(strings.ToLower(cfg.PublicURL), "http://") {
		add(LevelWarn, "public url", "%s is not https: enrollment tokens and sessions travel unencrypted", scrubURL(cfg.PublicURL))
	}

	// Releases.
	if d, err := web.LoadInstallScriptData(web.InstallScriptOptions{PanelURL: cfg.PublicURL, ReleasesDir: cfg.ReleasesDir, AgentVersion: cfg.AgentVersion}); err != nil {
		add(LevelError, "releases", "%s: /install.sh answers 503 until a signed agent release is imported (zenitdeck-panel releases import)", scrubError(err))
	} else if fp, err := web.ReleaseKeyFingerprint(cfg.ReleasesDir); err != nil {
		add(LevelError, "releases", "%s", scrubError(err))
	} else if fi, err := os.Lstat(filepath.Join(cfg.ReleasesDir, "agent", d.Version, "SHA256SUMS")); err != nil {
		add(LevelError, "releases", "agent version %s is not present in %s", d.Version, cfg.ReleasesDir)
	} else if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		add(LevelError, "releases", "agent version %s SHA256SUMS in %s is not a regular file", d.Version, cfg.ReleasesDir)
	} else {
		add(LevelOK, "releases", "agent %s, release key %s", d.Version, fp)
	}
	return out
}

// checkSecretFile reports the mode of a secret file and returns whether it
// exists, is a regular non-symlink file, and is readable.
func checkSecretFile(add func(Level, string, string, ...any), check, p string) bool {
	fi, err := os.Lstat(p)
	if err != nil {
		add(LevelError, check, "%s", scrubError(err))
		return false
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		add(LevelError, check, "%s is a symlink (refusing to follow)", p)
		return false
	}
	if !fi.Mode().IsRegular() {
		add(LevelError, check, "%s is not a regular file", p)
		return false
	}
	if problem := SecretModeProblem(fi.Mode()); problem != "" {
		add(LevelError, check, "%s: %s", p, problem)
	} else {
		add(LevelOK, check, "%s (mode %04o)", p, fi.Mode().Perm())
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- configured path
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			add(LevelError, check, "%s is a symlink (refusing to follow)", p)
		} else {
			add(LevelError, check, "%s", scrubError(err))
		}
		return false
	}
	defer func() { _ = f.Close() }()
	ffi, err := f.Stat()
	if err != nil {
		add(LevelError, check, "%s", scrubError(err))
		return false
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(fi, ffi) {
		add(LevelError, check, "%s changed while checking (refusing to use)", p)
		return false
	}
	return true
}

func publicURLHost(publicURL string) string {
	if u, err := url.Parse(publicURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	host := strings.TrimPrefix(strings.TrimPrefix(publicURL, "https://"), "http://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host
}

func checkCert(add func(Level, string, string, ...any), certFile, keyFile, publicURL string, now time.Time) {
	if keyFile != "" {
		// Use os.Stat here because ACME clients (e.g. certbot) place symlinks
		// in /etc/letsencrypt/live/ whose symlink mode is 0777 while the target
		// private key carries the actual permissions.
		if fi, err := os.Stat(keyFile); err == nil {
			if p := SecretModeProblem(fi.Mode()); p != "" {
				add(LevelError, "tls", "%s: %s", keyFile, p)
			}
		}
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		add(LevelError, "tls", "load certificate: %s", scrubError(err))
		return
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		add(LevelError, "tls", "parse certificate: %s", scrubError(err))
		return
	}
	host := publicURLHost(publicURL)
	if err := leaf.VerifyHostname(host); err != nil {
		add(LevelError, "tls", "certificate does not cover %s: %s", scrubSecrets(host), scrubError(err))
	}
	switch left := leaf.NotAfter.Sub(now); {
	case now.Before(leaf.NotBefore):
		add(LevelError, "tls", "certificate is not valid until %s", leaf.NotBefore.Format(time.RFC3339))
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
		add(LevelError, "database", "connect: %s", scrubError(err))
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
		add(LevelError, "timescaledb", "%s", scrubError(err))
	case installed != nil:
		add(LevelOK, "timescaledb", "extension %s installed", *installed)
	case available != nil:
		add(LevelWarn, "timescaledb", "extension %s is available but not created: as superuser run CREATE EXTENSION timescaledb; in the panel database BEFORE the first start, otherwise metrics stay on plain tables (no compression, no aggregate retention)", *available)
	default:
		add(LevelWarn, "timescaledb", "extension not available on the server: metrics use plain tables (no compression, no aggregate retention); see docs/INSTALL.md")
	}

	want, err := EmbeddedSchemaVersion()
	if err != nil {
		add(LevelError, "schema", "%s", scrubError(err))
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
		add(LevelError, "schema", "%s", scrubError(err))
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
		add(LevelError, "runtime role: %s", scrubError(err))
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
		add(LevelError, "migration role (ZENITDECK_MIGRATION_DATABASE_URL): %s", scrubError(err))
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
		add(LevelError, "migration role: %s", scrubError(err))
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
