package backups

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors of the package (mapped to Connect codes by backupsapi).
var (
	ErrInvalid      = errors.New("invalid")
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrInUse        = errors.New("in use")
	ErrNotConnected = errors.New("agent not connected")
	ErrRejected     = errors.New("rejected by agent")
	ErrBusy         = errors.New("a run of this kind is already queued or running")
	ErrForbidden    = errors.New("permission denied")
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Engines.
const (
	EngineAuto    = "auto"
	EngineRestic  = "restic"
	EngineBuiltin = "builtin"
)

// Database kinds (sources JSON).
const (
	DBPostgres = "postgres"
	DBMySQL    = "mysql"
	DBMariaDB  = "mariadb"
)

// Source is one entry of backup_jobs.sources (passwords are not part of
// it; they are sealed separately in db_secrets_enc by label).
type Source struct {
	Label     string           `json:"label"`
	Directory *DirectorySource `json:"directory,omitempty"`
	Database  *DatabaseSource  `json:"database,omitempty"`
}

// DirectorySource is a directory with include/exclude globs.
type DirectorySource struct {
	Path    string   `json:"path"`
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// DatabaseSource is a database connection (password separate).
type DatabaseSource struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Host     string `json:"host,omitempty"`
	Port     uint32 `json:"port,omitempty"`
	Username string `json:"username,omitempty"`
	// Password is only set on input and when building actions; it is never
	// stored in sources.
	Password string `json:"-"`
}

// Retention is backup_jobs.retention.
type Retention struct {
	KeepLast    uint32 `json:"keep_last,omitempty"`
	KeepDaily   uint32 `json:"keep_daily,omitempty"`
	KeepWeekly  uint32 `json:"keep_weekly,omitempty"`
	KeepMonthly uint32 `json:"keep_monthly,omitempty"`
	KeepYearly  uint32 `json:"keep_yearly,omitempty"`
}

// Empty reports whether no retention is configured (no pruning).
func (r Retention) Empty() bool {
	return r.KeepLast+r.KeepDaily+r.KeepWeekly+r.KeepMonthly+r.KeepYearly == 0
}

// Proto converts to the agent message.
func (r Retention) Proto() *agentv1.BackupRetention {
	return &agentv1.BackupRetention{KeepLast: r.KeepLast, KeepDaily: r.KeepDaily, KeepWeekly: r.KeepWeekly, KeepMonthly: r.KeepMonthly, KeepYearly: r.KeepYearly}
}

// Validation patterns (identical to the agent, which validates again).
var (
	nameRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	labelRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@-]{0,127}$`)
	dbNameRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)
	dbIdentRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	dbUserRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@-]{0,62}$`)
	hostnameRe  = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	bucketRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixRe    = regexp.MustCompile(`^[A-Za-z0-9!_.*'()-]+(/[A-Za-z0-9!_.*'()-]+)*$`)
	regionRe    = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	accessKeyRe = regexp.MustCompile(`^[A-Za-z0-9+/=_.-]{3,128}$`)
	roleRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	snapshotRe  = regexp.MustCompile(`^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9a-f]{8,64})$`)
)

func hasControl(s string) bool {
	if !textutil.IsClean(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// ValidName checks target and job names.
func ValidName(n string) bool { return nameRe.MatchString(n) }

// TargetInput creates or updates a target.
type TargetInput struct {
	Name            string
	Endpoint        string
	Bucket          string
	Prefix          string
	Region          string
	PathStyle       bool
	AccessKeyID     string
	SecretAccessKey string
}

// Validate checks the input; requireCreds demands credentials (create).
func (t TargetInput) Validate(allowHTTP, requireCreds bool) error {
	if !nameRe.MatchString(t.Name) {
		return invalidf("name must match %s", nameRe)
	}
	if err := validateEndpoint(t.Endpoint, allowHTTP); err != nil {
		return err
	}
	if !bucketRe.MatchString(t.Bucket) || strings.Contains(t.Bucket, "..") {
		return invalidf("invalid bucket name")
	}
	if t.Prefix != "" && (len(t.Prefix) > 512 || !prefixRe.MatchString(t.Prefix) || hasDotSegment(t.Prefix)) {
		return invalidf("invalid prefix (segments of [A-Za-z0-9!_.*'()-] separated by /, no leading or trailing slash)")
	}
	if t.Region != "" && !regionRe.MatchString(t.Region) {
		return invalidf("invalid region")
	}
	creds := t.AccessKeyID != "" || t.SecretAccessKey != ""
	if requireCreds || creds {
		if !accessKeyRe.MatchString(t.AccessKeyID) {
			return invalidf("invalid access key id")
		}
		if t.SecretAccessKey == "" || len(t.SecretAccessKey) > 1024 || hasControl(t.SecretAccessKey) {
			return invalidf("invalid secret access key")
		}
	}
	return nil
}

func hasDotSegment(p string) bool {
	for _, s := range strings.Split(p, "/") {
		if s == "." || s == ".." {
			return true
		}
	}
	return false
}

func validateEndpoint(raw string, allowHTTP bool) error {
	if raw == "" || len(raw) > 512 {
		return invalidf("invalid endpoint")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return invalidf("invalid endpoint")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !allowHTTP) {
		return invalidf("endpoint must be https://host[:port]")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Opaque != "" {
		return invalidf("endpoint must be scheme://host[:port] without path, query or credentials")
	}
	h := u.Hostname()
	if h == "" || (net.ParseIP(h) == nil && !hostnameRe.MatchString(h)) {
		return invalidf("invalid endpoint host")
	}
	return nil
}

// AccessKeyHint shortens an access key id for display.
func AccessKeyHint(id string) string {
	if len(id) <= 8 {
		return strings.Repeat("•", len(id))
	}
	return id[:4] + "…" + id[len(id)-4:]
}

// ValidateSources checks the sources of a job.
func ValidateSources(src []Source, maxSources, maxPatterns int) error {
	if len(src) == 0 {
		return invalidf("at least one source is required")
	}
	if len(src) > maxSources {
		return invalidf("at most %d sources", maxSources)
	}
	seen := map[string]bool{}
	for _, s := range src {
		if !labelRe.MatchString(s.Label) {
			return invalidf("invalid source label %q", s.Label)
		}
		if seen[s.Label] {
			return invalidf("duplicate source label %q", s.Label)
		}
		seen[s.Label] = true
		switch {
		case s.Directory != nil && s.Database == nil:
			if err := validateDirectory(*s.Directory, maxPatterns); err != nil {
				return fmt.Errorf("source %s: %w", s.Label, err)
			}
		case s.Database != nil && s.Directory == nil:
			if err := ValidateDatabase(*s.Database, false); err != nil {
				return fmt.Errorf("source %s: %w", s.Label, err)
			}
		default:
			return invalidf("source %s must be either a directory or a database", s.Label)
		}
	}
	return nil
}

func validateDirectory(d DirectorySource, maxPatterns int) error {
	p := d.Path
	if p == "" || len(p) > 4096 || hasControl(p) || !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" || strings.ContainsRune(p, ',') {
		return invalidf("path %q must be a clean absolute path (not /, no comma)", p)
	}
	if len(d.Include)+len(d.Exclude) > maxPatterns {
		return invalidf("at most %d patterns", maxPatterns)
	}
	for _, pat := range append(append([]string{}, d.Include...), d.Exclude...) {
		if err := ValidatePattern(pat); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePattern checks an include/exclude glob.
func ValidatePattern(p string) error {
	if p == "" || len(p) > 256 || hasControl(p) || strings.HasPrefix(p, "/") || hasDotSegment(p) || strings.Contains(p, "**") {
		return invalidf("invalid pattern %q (relative glob, no \"..\" or \"**\")", p)
	}
	if _, err := path.Match(p, ""); err != nil {
		return invalidf("pattern %q: %v", p, err)
	}
	return nil
}

// ValidateDatabase checks a database source; identifier demands a plain
// identifier name (databases that are created).
func ValidateDatabase(d DatabaseSource, identifier bool) error {
	switch d.Kind {
	case DBPostgres, DBMySQL, DBMariaDB:
	default:
		return invalidf("database kind must be postgres, mysql or mariadb")
	}
	re := dbNameRe
	if identifier {
		re = dbIdentRe
	}
	if !re.MatchString(d.Name) {
		return invalidf("invalid database name %q", d.Name)
	}
	if d.Host != "" && net.ParseIP(d.Host) == nil && !hostnameRe.MatchString(d.Host) {
		return invalidf("invalid database host")
	}
	if d.Port > 65535 {
		return invalidf("invalid database port")
	}
	if d.Username != "" && !dbUserRe.MatchString(d.Username) {
		return invalidf("invalid database user")
	}
	if len(d.Password) > 1024 || hasControl(d.Password) {
		return invalidf("invalid database password")
	}
	return nil
}

// ValidateRetention bounds the retention values.
func ValidateRetention(r Retention) error {
	for _, v := range []uint32{r.KeepLast, r.KeepDaily, r.KeepWeekly, r.KeepMonthly, r.KeepYearly} {
		if v > 10000 {
			return invalidf("retention values must be at most 10000")
		}
	}
	return nil
}

// ValidEngine checks an engine name.
func ValidEngine(e string) bool { return e == EngineAuto || e == EngineRestic || e == EngineBuiltin }

func dbKindProto(k string) agentv1.BackupDatabaseKind {
	switch k {
	case DBPostgres:
		return agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_POSTGRES
	case DBMySQL:
		return agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MYSQL
	case DBMariaDB:
		return agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB
	}
	return agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_UNSPECIFIED
}

func engineProto(e string) agentv1.BackupEngine {
	switch e {
	case EngineRestic:
		return agentv1.BackupEngine_BACKUP_ENGINE_RESTIC
	case EngineBuiltin:
		return agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN
	}
	return agentv1.BackupEngine_BACKUP_ENGINE_AUTO
}

func engineName(e agentv1.BackupEngine) string {
	switch e {
	case agentv1.BackupEngine_BACKUP_ENGINE_RESTIC:
		return EngineRestic
	case agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN:
		return EngineBuiltin
	}
	return ""
}

// Proto builds the agent database message (with password).
func (d DatabaseSource) Proto() *agentv1.BackupDatabaseSource {
	return &agentv1.BackupDatabaseSource{Kind: dbKindProto(d.Kind), Name: d.Name, Host: d.Host, Port: d.Port, Username: d.Username, Password: d.Password}
}

// ValidSnapshotID checks a snapshot id (UUID or restic id).
func ValidSnapshotID(s string) bool { return snapshotRe.MatchString(s) }

// ValidRole checks a logical cluster role filter.
func ValidRole(r string) bool { return r == "" || roleRe.MatchString(r) }
