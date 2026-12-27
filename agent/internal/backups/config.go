// Package backups implements backups of directories and databases to S3
// compatible object storage on standalone servers (Phase 3 step 3), the
// agent side of the "backups" action (proto/zenitdeck/agent/v1/backups.proto).
//
// Two engines exist:
//
//   - restic (preferred when installed): every operation runs the restic
//     binary with an argument array; the repository, its password (derived
//     from the per-job key) and the S3 credentials are passed through the
//     environment of the child process only.
//   - builtin: tar + gzip + AES-256-GCM (chunked STREAM construction, see
//     crypto.go) streamed to S3 with multipart uploads by a small SigV4 client
//     (s3.go, standard library only; the agent keeps its dependency set
//     lean). Every snapshot has an encrypted manifest and an encrypted
//     checksum list per directory source, so restore tests verify every file.
//
// Databases are dumped with pg_dump / mysqldump / mariadb-dump and restored
// with psql / mysql / mariadb. Passwords are passed via PGPASSWORD or a
// temporary 0600 option file (--defaults-extra-file), never via argv.
//
// All parameters are validated before anything runs (validate.go,
// docs/SECURITY.md 4.3): sources must be inside allowed_roots and restore
// targets inside restore_roots (both resolved through symlinks); restores
// extract through os.Root, so archive entries cannot leave the target.
package backups

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// Defaults of the "backups" section of agent.json.
const (
	DefaultStagingDir            = "/var/lib/zenitdeck/backups"
	DefaultPartSize              = 16 << 20
	DefaultMaxSources            = 32
	DefaultMaxPatterns           = 64
	DefaultMaxFilesPerSource     = 2_000_000
	DefaultMaxSnapshotsList      = 500
	DefaultMaxManifestBytes      = 4 << 20
	DefaultDatabaseTimeoutSecs   = 6 * 3600
	DefaultResticTimeoutSecs     = 12 * 3600
	DefaultRequestTimeoutSeconds = 300
	DefaultMaxStderrBytes        = 8 << 10

	MinPartSize = 5 << 20 // S3 minimum for all but the last part
	MaxPartSize = 512 << 20
)

// DefaultDeniedPaths are sensitive paths that are always denied for backup
// sources and restore targets even when a parent directory (such as /etc or
// /var/lib) is listed in AllowedRoots. Entries without glob metacharacters
// match the path itself and everything below it; glob entries match via
// path.Match.
var DefaultDeniedPaths = []string{
	"/var/lib/zenitdeck",
	"/etc/shadow",
	"/etc/shadow-",
	"/etc/gshadow",
	"/etc/gshadow-",
	"/etc/ssh/ssh_host_*_key",
}

// Config is the "backups" section of agent.json. Zero values take the
// defaults (ApplyDefaults).
type Config struct {
	// AllowedRoots: directory sources must be inside one of them (after
	// resolving symlinks). Default ["/etc", "/srv", "/home", "/var/www",
	// "/var/lib"]. An empty list after defaults denies every directory.
	AllowedRoots []string `json:"allowed_roots,omitempty"`
	// RestoreRoots: restore targets must be inside one of them. Default
	// ["/srv", "/home", "/var/restore"].
	RestoreRoots []string `json:"restore_roots,omitempty"`
	// StagingDir holds temporary files (restic file lists, option files,
	// restore-test directories); created with mode 0700.
	StagingDir string `json:"staging_dir,omitempty"`
	// ResticPath is the restic binary: an absolute path, a bare name looked
	// up in PATH ("restic", default) or "none" to never use restic.
	ResticPath string `json:"restic_path,omitempty"`
	// ResticCacheDir is restic's cache (default <staging_dir>/restic-cache).
	ResticCacheDir string `json:"restic_cache_dir,omitempty"`
	// Tools maps database tool names (pg_dump, psql, createdb, dropdb,
	// mysqldump, mysql, mariadb-dump, mariadb) to absolute paths; missing
	// entries are looked up in PATH.
	Tools map[string]string `json:"tools,omitempty"`
	// AllowHTTPEndpoints permits plain http:// S3 endpoints (lab setups).
	AllowHTTPEndpoints bool `json:"allow_http_endpoints,omitempty"`
	// AllowDatabases permits database sources and database restores.
	// Default true (nil).
	AllowDatabases *bool `json:"allow_databases,omitempty"`
	// PartSize is the multipart upload part size of the builtin engine.
	PartSize int `json:"part_size,omitempty"`
	// MaxSources / MaxPatterns bound a job.
	MaxSources  int `json:"max_sources,omitempty"`
	MaxPatterns int `json:"max_patterns,omitempty"`
	// MaxFilesPerSource bounds the files (and checksum list) of one
	// directory source.
	MaxFilesPerSource int `json:"max_files_per_source,omitempty"`
	// MaxSnapshotsList bounds ListSnapshots.
	MaxSnapshotsList int `json:"max_snapshots_list,omitempty"`
	// MaxManifestBytes bounds downloaded manifests and checksum lists.
	MaxManifestBytes int `json:"max_manifest_bytes,omitempty"`
	// DatabaseTimeoutSeconds bounds one dump or restore.
	DatabaseTimeoutSeconds int `json:"database_timeout_seconds,omitempty"`
	// ResticTimeoutSeconds bounds one restic invocation.
	ResticTimeoutSeconds int `json:"restic_timeout_seconds,omitempty"`
	// RequestTimeoutSeconds bounds one S3 request (a part upload, a list).
	RequestTimeoutSeconds int `json:"request_timeout_seconds,omitempty"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	c := Config{}
	c.ApplyDefaults()
	return c
}

// ApplyDefaults fills zero values.
func (c *Config) ApplyDefaults() {
	if c.AllowedRoots == nil {
		c.AllowedRoots = []string{"/etc", "/srv", "/home", "/var/www", "/var/lib"}
	}
	if c.RestoreRoots == nil {
		c.RestoreRoots = []string{"/srv", "/home", "/var/restore"}
	}
	if c.StagingDir == "" {
		c.StagingDir = DefaultStagingDir
	}
	if c.ResticPath == "" {
		c.ResticPath = "restic"
	}
	if c.ResticCacheDir == "" {
		c.ResticCacheDir = filepath.Join(c.StagingDir, "restic-cache")
	}
	if c.AllowDatabases == nil {
		t := true
		c.AllowDatabases = &t
	}
	setInt(&c.PartSize, DefaultPartSize)
	setInt(&c.MaxSources, DefaultMaxSources)
	setInt(&c.MaxPatterns, DefaultMaxPatterns)
	setInt(&c.MaxFilesPerSource, DefaultMaxFilesPerSource)
	setInt(&c.MaxSnapshotsList, DefaultMaxSnapshotsList)
	setInt(&c.MaxManifestBytes, DefaultMaxManifestBytes)
	setInt(&c.DatabaseTimeoutSeconds, DefaultDatabaseTimeoutSecs)
	setInt(&c.ResticTimeoutSeconds, DefaultResticTimeoutSecs)
	setInt(&c.RequestTimeoutSeconds, DefaultRequestTimeoutSeconds)
}

func setInt(v *int, d int) {
	if *v == 0 {
		*v = d
	}
}

// knownTools are the database tools that may be configured.
var knownTools = map[string]bool{
	"pg_dump": true, "psql": true, "createdb": true, "dropdb": true,
	"mysqldump": true, "mysql": true, "mariadb-dump": true, "mariadb": true,
}

// Validate checks the configuration (after ApplyDefaults).
func (c Config) Validate() error {
	var errs []error
	abs := func(field, p string) {
		if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p {
			errs = append(errs, fmt.Errorf("backups.%s: %q must be a clean absolute path", field, p))
		}
	}
	for _, r := range c.AllowedRoots {
		abs("allowed_roots", r)
		if r == "/" {
			errs = append(errs, errors.New("backups.allowed_roots: \"/\" is not allowed"))
		}
	}
	for _, r := range c.RestoreRoots {
		abs("restore_roots", r)
		if r == "/" {
			errs = append(errs, errors.New("backups.restore_roots: \"/\" is not allowed"))
		}
	}
	abs("staging_dir", c.StagingDir)
	abs("restic_cache_dir", c.ResticCacheDir)
	if c.ResticPath != "none" && !validCommand(c.ResticPath) {
		errs = append(errs, fmt.Errorf("backups.restic_path: %q must be an absolute path, a bare command name or \"none\"", c.ResticPath))
	}
	for name, p := range c.Tools {
		if !knownTools[name] {
			errs = append(errs, fmt.Errorf("backups.tools: unknown tool %q", name))
		}
		abs("tools."+name, p)
	}
	rng := func(field string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("backups.%s must be between %d and %d", field, lo, hi))
		}
	}
	rng("part_size", c.PartSize, MinPartSize, MaxPartSize)
	rng("max_sources", c.MaxSources, 1, 1000)
	rng("max_patterns", c.MaxPatterns, 1, 10000)
	rng("max_files_per_source", c.MaxFilesPerSource, 1, 100_000_000)
	rng("max_snapshots_list", c.MaxSnapshotsList, 1, 100000)
	rng("max_manifest_bytes", c.MaxManifestBytes, 64<<10, 1<<30)
	rng("database_timeout_seconds", c.DatabaseTimeoutSeconds, 10, 7*86400)
	rng("restic_timeout_seconds", c.ResticTimeoutSeconds, 10, 7*86400)
	rng("request_timeout_seconds", c.RequestTimeoutSeconds, 5, 86400)
	return errors.Join(errs...)
}

func (c Config) databaseTimeout() time.Duration {
	return time.Duration(c.DatabaseTimeoutSeconds) * time.Second
}

func (c Config) resticTimeout() time.Duration {
	return time.Duration(c.ResticTimeoutSeconds) * time.Second
}

func (c Config) requestTimeout() time.Duration {
	return time.Duration(c.RequestTimeoutSeconds) * time.Second
}

func (c Config) databasesAllowed() bool { return c.AllowDatabases == nil || *c.AllowDatabases }

func (c Config) deniedPaths() []string {
	out := make([]string, 0, len(DefaultDeniedPaths)+2)
	out = append(out, DefaultDeniedPaths...)
	if c.StagingDir != "" {
		out = append(out, c.StagingDir)
	}
	if c.ResticCacheDir != "" && !underAny(c.ResticCacheDir, out) {
		out = append(out, c.ResticCacheDir)
	}
	return out
}

func validCommand(p string) bool {
	if filepath.IsAbs(p) {
		return filepath.Clean(p) == p
	}
	return commandNameRe.MatchString(p)
}
