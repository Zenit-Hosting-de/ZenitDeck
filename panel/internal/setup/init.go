package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
)

// Default paths of a systemd installation (docs/INSTALL.md).
const (
	DefaultConfigDir   = "/etc/zenitdeck"
	DefaultReleasesDir = "/var/lib/zenitdeck/releases"
)

// File modes of the generated files: the configuration and the secrets are
// readable by the panel group only, the master key additionally never
// writable by the panel itself.
const (
	ConfigDirMode   = 0o750
	ConfigFileMode  = 0o640
	SecretFileMode  = 0o640
	ReleasesDirMode = 0o750
)

// InitOptions describe the initial configuration of a panel installation.
type InitOptions struct {
	// ConfigPath is the panel.json to write.
	ConfigPath string
	// EnvPath is the EnvironmentFile with ZENITDECK_DATABASE_URL.
	EnvPath string
	// MasterKeyPath receives the generated key encryption key; panel.json
	// references it as secrets.master_key_file.
	MasterKeyPath string
	// ReleasesDir is created for the mirrored agent releases.
	ReleasesDir string

	// PublicURL is the https URL browsers and install.sh use. Required.
	PublicURL string
	// HTTPListen is the UI/API listen address (default ":8080", with
	// BehindProxy "127.0.0.1:8080").
	HTTPListen string
	// AgentListen is the mTLS agent gateway (default ":8443").
	AgentListen string
	// AgentEndpoint is the host:port agents dial (default: host of
	// PublicURL with the port of AgentListen).
	AgentEndpoint string
	// BehindProxy makes the panel serve plain HTTP for a TLS terminating
	// reverse proxy on the same host (http.insecure, trusted_proxies).
	BehindProxy bool
	// TrustedProxies overrides the proxy addresses (default loopback).
	TrustedProxies []string
	// TLSCertFile and TLSKeyFile configure an own public certificate.
	TLSCertFile string
	TLSKeyFile  string

	// DatabaseURL is written to EnvPath. Empty leaves a placeholder that
	// the operator fills in (the panel refuses to start without it).
	DatabaseURL string
	// MigrationDatabaseURL optionally names the role that owns the schema
	// and applies the migrations (docs/INSTALL.md 3.3). It is written to
	// MigrationEnvPath (mode 0600, owned by the creating user, i.e. root),
	// never to EnvPath: the panel service does not need it.
	MigrationDatabaseURL string
	// MigrationEnvPath defaults to migrate.env next to the config.
	MigrationEnvPath string

	// ConfigOwner owns ConfigPath, EnvPath and MasterKeyPath and the
	// configuration directory (typically root:zenitdeck).
	ConfigOwner Owner
	// ReleasesOwner owns ReleasesDir (typically zenitdeck:zenitdeck).
	ReleasesOwner Owner

	// Now is the clock for the generated file header (nil: time.Now).
	Now func() time.Time
}

// Step is one action of Init.
type Step struct {
	Path string
	// Created is false when the file or directory existed and was kept.
	Created bool
	What    string
}

// minimalConfig is the generated panel.json: only deployment specific
// values, everything else uses the panel defaults (deploy/config/
// panel.example.json lists every key).
type minimalConfig struct {
	PublicURL    string        `json:"public_url"`
	HTTP         minimalHTTP   `json:"http"`
	Agent        minimalAgent  `json:"agent"`
	Secrets      minimalSecret `json:"secrets"`
	ReleasesDir  string        `json:"releases_dir"`
	AgentVersion string        `json:"agent_version"`
	Log          minimalLog    `json:"log"`
}

type minimalHTTP struct {
	Listen         string   `json:"listen"`
	Insecure       bool     `json:"insecure,omitempty"`
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
	TLSCertFile    string   `json:"tls_cert_file,omitempty"`
	TLSKeyFile     string   `json:"tls_key_file,omitempty"`
}

type minimalAgent struct {
	Listen    string   `json:"listen"`
	Endpoint  string   `json:"endpoint"`
	Hostnames []string `json:"hostnames"`
}

type minimalSecret struct {
	MasterKeyFile string `json:"master_key_file"`
}

type minimalLog struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

func (o *InitOptions) defaults() {
	if o.ConfigPath == "" {
		o.ConfigPath = filepath.Join(DefaultConfigDir, "panel.json")
	}
	dir := filepath.Dir(o.ConfigPath)
	if o.EnvPath == "" {
		o.EnvPath = filepath.Join(dir, "panel.env")
	}
	if o.MasterKeyPath == "" {
		o.MasterKeyPath = filepath.Join(dir, "master.key")
	}
	if o.MigrationEnvPath == "" {
		o.MigrationEnvPath = filepath.Join(dir, "migrate.env")
	}
	if o.ReleasesDir == "" {
		o.ReleasesDir = DefaultReleasesDir
	}
	if o.HTTPListen == "" {
		o.HTTPListen = ":8080"
		if o.BehindProxy {
			o.HTTPListen = "127.0.0.1:8080"
		}
	}
	if o.AgentListen == "" {
		o.AgentListen = ":8443"
	}
	if o.BehindProxy && len(o.TrustedProxies) == 0 {
		o.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// RenderConfig validates the options and returns the panel.json content.
// The result is checked with the panel's own configuration loader.
func RenderConfig(o InitOptions) ([]byte, error) {
	o.defaults()
	u, err := url.Parse(o.PublicURL)
	if err != nil || u.Host == "" || u.Scheme != "https" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return nil, fmt.Errorf("public URL %q must be an absolute https URL without path, e.g. https://deck.example.org", scrubURL(o.PublicURL))
	}
	if (o.TLSCertFile == "") != (o.TLSKeyFile == "") {
		return nil, errors.New("TLS certificate and key must be given together")
	}
	if o.BehindProxy && o.TLSCertFile != "" {
		return nil, errors.New("an own TLS certificate and a TLS terminating reverse proxy exclude each other")
	}
	if o.BehindProxy && !isLoopbackListen(o.HTTPListen) {
		return nil, fmt.Errorf("with a reverse proxy the panel must listen on loopback only, not %q", o.HTTPListen)
	}
	endpoint := o.AgentEndpoint
	if endpoint == "" {
		_, port, err := net.SplitHostPort(o.AgentListen)
		if err != nil || port == "" {
			return nil, fmt.Errorf("agent listen address %q: expected host:port", o.AgentListen)
		}
		endpoint = net.JoinHostPort(u.Hostname(), port)
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil || host == "" {
		return nil, fmt.Errorf("agent endpoint %q: expected host:port", endpoint)
	}
	c := minimalConfig{
		PublicURL: strings.TrimRight(o.PublicURL, "/"),
		HTTP: minimalHTTP{Listen: o.HTTPListen, Insecure: o.BehindProxy, TrustedProxies: o.TrustedProxies,
			TLSCertFile: o.TLSCertFile, TLSKeyFile: o.TLSKeyFile},
		Agent:        minimalAgent{Listen: o.AgentListen, Endpoint: endpoint, Hostnames: []string{host}},
		Secrets:      minimalSecret{MasterKeyFile: o.MasterKeyPath},
		ReleasesDir:  o.ReleasesDir,
		AgentVersion: "latest",
		Log:          minimalLog{Level: "info", Format: "json"},
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	if err := validateConfig(data); err != nil {
		return nil, err
	}
	return data, nil
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateConfig loads data with the panel's configuration loader (strict
// JSON, finalize checks). The database URL is not part of panel.json.
func validateConfig(data []byte) error {
	dir, err := os.MkdirTemp("", "zenitdeck-init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "panel.json")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return err
	}
	_, err = config.Load(p, func(k string) string {
		if k == "ZENITDECK_DATABASE_URL" {
			return "postgres://validate.invalid/zenitdeck"
		}
		return ""
	})
	if err != nil {
		return fmt.Errorf("generated configuration is invalid: %s", scrubError(err))
	}
	return nil
}

// RenderEnv returns the content of panel.env.
func RenderEnv(databaseURL string, now time.Time) ([]byte, error) {
	if strings.ContainsAny(databaseURL, "\r\n\x00") {
		return nil, errors.New("database URL must be a single line")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# ZenitDeck panel secrets, generated by \"zenitdeck-panel init\" on %s.\n", now.UTC().Format(time.RFC3339))
	b.WriteString("# Mode 0640 root:zenitdeck. Loaded via EnvironmentFile= (systemd); every ZENITDECK_*\n")
	b.WriteString("# variable overrides panel.json (deploy/config/panel.env.example lists them).\n")
	b.WriteString("#\n# PostgreSQL >= 16 with TimescaleDB, e.g.\n")
	b.WriteString("#   postgres://zenitdeck:PASSWORD@db.example.org:5432/zenitdeck?sslmode=verify-full\n")
	b.WriteString("#   postgres:///zenitdeck?host=/run/postgresql   (local socket, peer authentication)\n")
	if databaseURL == "" {
		b.WriteString("# REQUIRED: the panel does not start until this is set.\n")
	}
	b.WriteString("ZENITDECK_DATABASE_URL=" + databaseURL + "\n")
	return []byte(b.String()), nil
}

// MigrationEnvFileMode is the mode of migrate.env: root only.
const MigrationEnvFileMode = 0o600

// RenderMigrationEnv returns the content of migrate.env.
func RenderMigrationEnv(migrationURL string, now time.Time) ([]byte, error) {
	if migrationURL == "" || strings.ContainsAny(migrationURL, "\r\n\x00") {
		return nil, errors.New("migration database URL must be a single, non-empty line")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# ZenitDeck schema owner, generated by \"zenitdeck-panel init\" on %s.\n", now.UTC().Format(time.RFC3339))
	b.WriteString("# Mode 0600 root:root. Only \"zenitdeck-panelctl migrate|check\" load it; the panel\n")
	b.WriteString("# service runs with ZENITDECK_DATABASE_URL (panel.env), a role with DML privileges only.\n")
	b.WriteString("ZENITDECK_MIGRATION_DATABASE_URL=" + migrationURL + "\n")
	return []byte(b.String()), nil
}

// Init creates the configuration directory, panel.json, panel.env, the
// master key and the releases directory. Existing files are kept and
// reported (Step.Created false); nothing is overwritten. The internal CA is
// not created here: the panel generates it on first start and stores it
// sealed with the master key in the database.
func Init(o InitOptions) ([]Step, error) {
	o.defaults()
	if err := checkDistinctPaths(o.ConfigPath, o.EnvPath, o.MasterKeyPath, o.MigrationEnvPath, o.MigrationDatabaseURL != ""); err != nil {
		return nil, err
	}
	cfgData, err := RenderConfig(o)
	if err != nil {
		return nil, err
	}
	envData, err := RenderEnv(o.DatabaseURL, o.Now())
	if err != nil {
		return nil, err
	}
	defer clear(envData)
	var migData []byte
	if o.MigrationDatabaseURL != "" {
		if migData, err = RenderMigrationEnv(o.MigrationDatabaseURL, o.Now()); err != nil {
			return nil, err
		}
		defer clear(migData)
	}
	var steps []Step
	dirs := uniqueDirs(filepath.Dir(o.ConfigPath), filepath.Dir(o.EnvPath), filepath.Dir(o.MasterKeyPath))
	if migData != nil {
		dirs = uniqueDirs(append(dirs, filepath.Dir(o.MigrationEnvPath))...)
	}
	for _, d := range dirs {
		created, err := ensureDir(d, ConfigDirMode, o.ConfigOwner)
		if err != nil {
			return steps, err
		}
		steps = append(steps, Step{Path: d, Created: created, What: "configuration directory"})
	}
	key, err := crypto.GenerateKEKString()
	if err != nil {
		return steps, err
	}
	keyBytes := []byte(key + "\n")
	defer clear(keyBytes)
	files := []struct {
		path string
		data []byte
		mode os.FileMode
		what string
	}{
		{o.MasterKeyPath, keyBytes, SecretFileMode, "master key (back it up separately from database dumps)"},
		{o.ConfigPath, cfgData, ConfigFileMode, "configuration"},
		{o.EnvPath, envData, SecretFileMode, "environment file (database URL)"},
	}
	for _, f := range files {
		err := writeExclusive(f.path, f.data, f.mode, o.ConfigOwner)
		switch {
		case errors.Is(err, ErrExists):
			steps = append(steps, Step{Path: f.path, What: f.what})
		case err != nil:
			return steps, err
		default:
			steps = append(steps, Step{Path: f.path, Created: true, What: f.what})
		}
	}
	if migData != nil {
		// Root only: the panel group must not read the owner's password.
		err := writeExclusive(o.MigrationEnvPath, migData, MigrationEnvFileMode, NoOwner)
		switch {
		case errors.Is(err, ErrExists):
			steps = append(steps, Step{Path: o.MigrationEnvPath, What: "migration role (schema owner) URL"})
		case err != nil:
			return steps, err
		default:
			steps = append(steps, Step{Path: o.MigrationEnvPath, Created: true, What: "migration role (schema owner) URL"})
		}
	}
	if f, err := os.Lstat(o.MasterKeyPath); err == nil {
		if p := SecretModeProblem(f.Mode()); p != "" {
			return steps, fmt.Errorf("existing master key %s: %s", o.MasterKeyPath, p)
		}
	}
	if f, err := os.Lstat(o.EnvPath); err == nil {
		if p := SecretModeProblem(f.Mode()); p != "" {
			return steps, fmt.Errorf("existing environment file %s: %s", o.EnvPath, p)
		}
	}
	if migData != nil {
		if f, err := os.Lstat(o.MigrationEnvPath); err == nil {
			switch {
			case f.Mode()&os.ModeSymlink != 0:
				return steps, fmt.Errorf("existing migration env %s is a symlink (refusing to use)", o.MigrationEnvPath)
			case !f.Mode().IsRegular():
				return steps, fmt.Errorf("existing migration env %s is not a regular file", o.MigrationEnvPath)
			case f.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0:
				return steps, fmt.Errorf("existing migration env %s sets setuid/setgid bit; expected 0600", o.MigrationEnvPath)
			case f.Mode().Perm()&0o077 != 0:
				return steps, fmt.Errorf("existing migration env %s has mode %04o; expected 0600", o.MigrationEnvPath, f.Mode().Perm())
			}
		}
	}
	created, err := ensureDir(o.ReleasesDir, ReleasesDirMode, o.ReleasesOwner)
	if err != nil {
		return steps, err
	}
	steps = append(steps, Step{Path: o.ReleasesDir, Created: created, What: "releases directory"})
	return steps, nil
}

func checkDistinctPaths(cfgPath, envPath, keyPath, migPath string, withMig bool) error {
	norm := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return filepath.Clean(p)
	}
	items := []struct{ name, path string }{
		{"config", cfgPath},
		{"environment file", envPath},
		{"master key", keyPath},
	}
	if withMig {
		items = append(items, struct{ name, path string }{"migration env", migPath})
	}
	seen := make(map[string]string, len(items))
	for _, it := range items {
		k := norm(it.path)
		if prev, ok := seen[k]; ok {
			return fmt.Errorf("%s and %s must not use the same path %s", prev, it.name, it.path)
		}
		seen[k] = it.name
	}
	return nil
}

func uniqueDirs(dirs ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}
