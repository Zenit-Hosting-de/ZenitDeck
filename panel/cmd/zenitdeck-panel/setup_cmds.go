package main

// Operator subcommands for installation and operation (docs/INSTALL.md):
// init, healthcheck and check (releases import|status: releases.go). The logic lives in
// panel/internal/setup; this file only parses flags and prints results.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/dbconn"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/server"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/setup"
)

// setupUsage documents the operator subcommands (part of usage()).
const setupUsage = `  init --public-url URL [--behind-proxy | --tls-cert FILE --tls-key FILE]
       [--group zenitdeck] [--user zenitdeck] [--releases-dir DIR] [--env-file FILE]
       [--master-key-file FILE] [--http-listen ADDR] [--agent-listen ADDR]
       [--agent-endpoint HOST:PORT] [--trusted-proxy CIDR]...
                                 write panel.json, panel.env and a new master key and
                                 create the releases directory; existing files are kept
                                 (the database URL is taken from ZENITDECK_DATABASE_URL; an
                                 optional ZENITDECK_MIGRATION_DATABASE_URL of the schema
                                 owner goes to migrate.env, mode 0600)
  healthcheck [--url URL] [--timeout 5s]
                                 probe GET /healthz of the local panel (container health)
  check [--env-file FILE] [--migration-env-file FILE] [--skip-db] [--run-as USER]
                                 installation preflight: permissions, master key, TLS,
                                 releases, PostgreSQL/TimescaleDB, schema version and the
                                 migration/runtime database roles
  --run-as USER (migrate, check; root only): read the schema owner's URL from the
                                 root-only --migration-env-file (default
                                 /etc/zenitdeck/migrate.env if present), then switch to
                                 USER before doing anything else, so processes of USER
                                 (the panel) never see that password (zenitdeck-panelctl)
`

// defaultEnvPath is the EnvironmentFile of the systemd installation.
const defaultEnvPath = "/etc/zenitdeck/panel.env"

// defaultMigrationEnvPath holds ZENITDECK_MIGRATION_DATABASE_URL of the
// systemd installation (root only, loaded by zenitdeck-panelctl).
const defaultMigrationEnvPath = "/etc/zenitdeck/migrate.env"

// placeholderDatabaseURL lets commands that do not touch the database load
// the configuration without ZENITDECK_DATABASE_URL.
const placeholderDatabaseURL = "postgres://unused.invalid/zenitdeck"

// loadConfigWithoutDB loads the configuration for commands that never
// connect to the database (healthcheck, check --skip-db).
func (e *env) loadConfigWithoutDB() (config.Config, error) {
	saved := e.getenv
	defer func() { e.getenv = saved }()
	e.getenv = func(k string) string {
		if v := saved(k); v != "" || k != "ZENITDECK_DATABASE_URL" {
			return v
		}
		return placeholderDatabaseURL
	}
	return e.loadConfig()
}

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func (e *env) initCmd(args []string) error {
	fs := e.newFlagSet("init")
	o := setup.InitOptions{ConfigOwner: setup.NoOwner, ReleasesOwner: setup.NoOwner}
	fs.StringVar(&o.PublicURL, "public-url", "", "public https URL of the panel (required)")
	fs.StringVar(&o.EnvPath, "env-file", "", "environment file with the database URL (default: panel.env next to the config)")
	fs.StringVar(&o.MasterKeyPath, "master-key-file", "", "master key file (default: master.key next to the config)")
	fs.StringVar(&o.ReleasesDir, "releases-dir", setup.DefaultReleasesDir, "directory of the mirrored agent releases")
	fs.StringVar(&o.HTTPListen, "http-listen", "", "UI/API listen address (default :8080, with --behind-proxy 127.0.0.1:8080)")
	fs.StringVar(&o.AgentListen, "agent-listen", "", "agent gateway listen address (default :8443)")
	fs.StringVar(&o.AgentEndpoint, "agent-endpoint", "", "host:port agents connect to (default: public URL host, agent port)")
	fs.BoolVar(&o.BehindProxy, "behind-proxy", false, "serve plain HTTP on loopback for a TLS terminating reverse proxy")
	var proxies stringList
	fs.Var(&proxies, "trusted-proxy", "address (CIDR) of the reverse proxy; repeatable (default loopback)")
	fs.StringVar(&o.TLSCertFile, "tls-cert", "", "own public certificate chain (PEM)")
	fs.StringVar(&o.TLSKeyFile, "tls-key", "", "private key of --tls-cert (PEM)")
	group := fs.String("group", "", "group that may read the configuration and secrets (e.g. zenitdeck; needs root)")
	owner := fs.String("user", "", "owner of the releases directory (default: --group, needs root)")
	if err := e.parse(fs, args); err != nil {
		return err
	}
	if o.PublicURL == "" {
		return usageError{"--public-url is required"}
	}
	o.TrustedProxies = proxies
	o.ConfigPath = e.configPath
	o.DatabaseURL = e.getenv("ZENITDECK_DATABASE_URL")
	o.MigrationDatabaseURL = e.getenv(dbconn.MigrationEnv)
	if *owner == "" {
		*owner = *group
	}
	if *group != "" {
		g, err := user.LookupGroup(*group)
		if err != nil {
			return err
		}
		gid, err := strconv.Atoi(g.Gid)
		if err != nil {
			return err
		}
		o.ConfigOwner = setup.Owner{UID: -1, GID: gid}
		o.ReleasesOwner = setup.Owner{UID: -1, GID: gid}
	}
	if *owner != "" {
		u, err := user.Lookup(*owner)
		if err != nil {
			return err
		}
		uid, err := strconv.Atoi(u.Uid)
		if err != nil {
			return err
		}
		o.ReleasesOwner.UID = uid
	}
	steps, err := setup.Init(o)
	for _, s := range steps {
		state := "kept   "
		if s.Created {
			state = "created"
		}
		fmt.Fprintf(e.stdout, "%s %s (%s)\n", state, s.Path, s.What)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(e.stdout)
	if o.DatabaseURL == "" {
		fmt.Fprintln(e.stdout, "Next: set ZENITDECK_DATABASE_URL in the environment file (it is empty).")
	}
	fmt.Fprintln(e.stdout, "Next: back up the master key separately from database backups, import a signed agent")
	fmt.Fprintln(e.stdout, "release (zenitdeck-panel releases import), run \"zenitdeck-panel check\", start the panel")
	fmt.Fprintln(e.stdout, "and create the first administrator (zenitdeck-panel admin create). See docs/INSTALL.md.")
	return nil
}

func (e *env) healthcheck(ctx context.Context, args []string) error {
	fs := e.newFlagSet("healthcheck")
	u := fs.String("url", "", "URL to probe (default: /healthz of the local listener from http.listen)")
	timeout := fs.Duration("timeout", 5*time.Second, "request timeout")
	if err := e.parse(fs, args); err != nil {
		return err
	}
	opts := setup.ProbeOptions{Timeout: *timeout}
	if *u == "" {
		cfg, err := e.loadConfigWithoutDB()
		if err != nil {
			return err
		}
		if *u, err = setup.HealthURL(cfg); err != nil {
			return err
		}
		// Own listener: its certificate names the public host, not the
		// listen address.
		opts.SkipVerify = true
	}
	if err := setup.Probe(ctx, *u, opts); err != nil {
		return err
	}
	fmt.Fprintln(e.stdout, "ok")
	return nil
}

func (e *env) check(ctx context.Context, args []string) error {
	fs := e.newFlagSet("check")
	envPath := fs.String("env-file", "", "environment file whose permissions are checked (default "+defaultEnvPath+" if present)")
	migEnvPath := fs.String("migration-env-file", "", "file with "+dbconn.MigrationEnv+" whose permissions are checked (default "+defaultMigrationEnvPath+" if present)")
	skipDB := fs.Bool("skip-db", false, "do not connect to the database")
	runAs := fs.String("run-as", "", "root only: read "+dbconn.MigrationEnv+" from --migration-env-file, then switch to this user")
	if err := e.parse(fs, args); err != nil {
		return err
	}
	if err := e.switchUser(*runAs, *migEnvPath); err != nil {
		return err
	}
	var (
		cfg config.Config
		err error
	)
	if *skipDB {
		cfg, err = e.loadConfigWithoutDB()
	} else {
		cfg, err = e.loadConfig()
	}
	if err != nil {
		return err
	}
	o := setup.CheckOptions{EnvPath: *envPath, MigrationEnvPath: *migEnvPath}
	if _, err := os.Stat(e.configPath); err == nil {
		o.ConfigPath = e.configPath
	}
	if o.EnvPath == "" {
		if _, err := os.Stat(defaultEnvPath); err == nil {
			o.EnvPath = defaultEnvPath
		}
	}
	if o.MigrationEnvPath == "" {
		if _, err := os.Stat(defaultMigrationEnvPath); err == nil {
			o.MigrationEnvPath = defaultMigrationEnvPath
		}
	}
	findings := setup.CheckFiles(cfg, o)
	if !*skipDB {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		pool, err := openPool(cctx, cfg.DB)
		if err != nil {
			findings = append(findings, setup.Finding{Level: setup.LevelError, Check: "database", Message: scrubDBError(err, cfg.DB.URL, cfg.DB.MigrationURL)})
		} else {
			findings = append(findings, setup.CheckDatabase(cctx, pool)...)
			findings = append(findings, checkRoles(cctx, cfg, pool)...)
			pool.Close()
		}
	}
	for _, f := range findings {
		fmt.Fprintf(e.stdout, "[%-5s] %-17s %s\n", f.Level, f.Check, f.Message)
	}
	if setup.Failed(findings) {
		return errors.New("preflight found errors")
	}
	return nil
}

// switchUser implements --run-as of migrate and check: as root, read the
// schema owner's URL from the root-only migration env file (unless the
// environment already has it), then drop to the given user. The URL never
// enters the process environment, and the process stays non-dumpable, so
// the panel's own user cannot read it from /proc either (docs/INSTALL.md 3.3).
// Without runAs it does nothing.
func (e *env) switchUser(runAs, migEnvPath string) error {
	if runAs == "" {
		return nil
	}
	if os.Geteuid() != 0 {
		return usageError{"--run-as needs root (sudo zenitdeck-panelctl ...)"}
	}
	path := migEnvPath
	if path == "" {
		if _, err := os.Stat(defaultMigrationEnvPath); err == nil {
			path = defaultMigrationEnvPath
		}
	}
	if path != "" && e.getenv(dbconn.MigrationEnv) == "" {
		url, err := setup.ReadRootOnlyEnv(path, dbconn.MigrationEnv)
		if err != nil {
			return err
		}
		saved := e.getenv
		e.getenv = func(k string) string {
			if k == dbconn.MigrationEnv {
				return url
			}
			return saved(k)
		}
	}
	return dropPrivileges(runAs)
}

// openPool and openMigrationDB are package-level seams for tests.
var (
	openPool        = server.OpenPool
	openMigrationDB = dbconn.Open
)

// Mirrors panel/internal/setup/scrub.go (whose helpers are unexported).
var (
	postgresURLRe    = regexp.MustCompile(`(?i)\b(postgres(?:ql)?://)[^\s'"\)]+`)
	urlUserinfoRe    = regexp.MustCompile(`\b([a-zA-Z][a-zA-Z0-9+.-]*://)([^\s/?#'"]+)@`)
	urlQuerySecretRe = regexp.MustCompile(`(?i)([?&;])(password|pass|pwd|sslpassword|secret|token|key|master_key|access_token|api_key|auth_token)=([^&\s#'")]*)`)
	kvSecretRe       = regexp.MustCompile(`(?i)\b(ZENITDECK_(?:MIGRATION_)?DATABASE_URL|ZENITDECK_MASTER_KEY|PGPASSWORD|sslpassword|password|passwd|pwd|client_secret|api_key|access_token|auth_token|master_key|secret)[ \t]*([=:][ \t]*)('(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*"|[^\s,;)]+)`)
)

const minBareSecretLen = 4

// scrubDBError redacts DSNs, credentials, and any exact configured URLs or
// passwords (length >= 4) from a database error before exposing it in output.
func scrubDBError(err error, urls ...string) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	for _, raw := range urls {
		if raw == "" {
			continue
		}
		s = strings.ReplaceAll(s, raw, "[redacted]")
		u, perr := url.Parse(raw)
		if perr != nil || u.User == nil {
			continue
		}
		if pw, ok := u.User.Password(); ok && len(pw) >= minBareSecretLen {
			if esc := url.QueryEscape(pw); esc != pw {
				s = strings.ReplaceAll(s, esc, "[redacted]")
			}
			if esc := url.PathEscape(pw); esc != pw {
				s = strings.ReplaceAll(s, esc, "[redacted]")
			}
			s = strings.ReplaceAll(s, pw, "[redacted]")
		}
	}
	s = postgresURLRe.ReplaceAllString(s, "${1}[redacted]")
	s = urlUserinfoRe.ReplaceAllString(s, "${1}[redacted]@")
	s = urlQuerySecretRe.ReplaceAllString(s, "${1}${2}=[redacted]")
	s = kvSecretRe.ReplaceAllString(s, "${1}${2}[redacted]")
	return s
}

// checkRoles checks the migration/runtime role separation; the migration
// role is only connected when ZENITDECK_MIGRATION_DATABASE_URL is set.
func checkRoles(ctx context.Context, cfg config.Config, runtime setup.Row) []setup.Finding {
	if !dbconn.Separate(cfg.DB) {
		return setup.CheckRoles(ctx, runtime, nil)
	}
	mig, err := openMigrationDB(ctx, cfg.DB.MigrationURL, 1)
	if err != nil {
		return []setup.Finding{{Level: setup.LevelError, Check: "database roles", Message: "migration role (" + dbconn.MigrationEnv + "): " + scrubDBError(err, cfg.DB.MigrationURL)}}
	}
	defer mig.Close()
	return setup.CheckRoles(ctx, runtime, mig)
}
