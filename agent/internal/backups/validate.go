package backups

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ErrInvalid wraps every validation error.
var ErrInvalid = errors.New("invalid backup parameter")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

var (
	commandNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,63}$`)
	uuidRe        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	resticIDRe    = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
	labelRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@-]{0,127}$`)
	dbNameRe      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)
	// Plain identifiers for CREATE/DROP DATABASE (temporary and created
	// databases); no quoting needed.
	dbIdentRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	dbUserRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@-]{0,62}$`)
	hostnameRe  = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	bucketRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixRe    = regexp.MustCompile(`^[A-Za-z0-9!_.*'()-]+(/[A-Za-z0-9!_.*'()-]+)*$`)
	regionRe    = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	accessKeyRe = regexp.MustCompile(`^[A-Za-z0-9+/=_.-]{3,128}$`)
)

const (
	maxPatternLen = 256
	maxPathLen    = 4096
	maxSecretLen  = 1024
	maxRetention  = 10000
)

// ValidSnapshotID reports whether id is a UUID (builtin engine and panel
// snapshot ids) or a restic snapshot id.
func ValidSnapshotID(id string) bool {
	return uuidRe.MatchString(id) || resticIDRe.MatchString(id)
}

// ValidateAction checks every parameter of a BackupAction without side
// effects (no file system access).
func (s *Service) ValidateAction(a *agentv1.BackupAction) error {
	if a == nil {
		return invalidf("missing backup action")
	}
	switch op := a.GetOp().(type) {
	case *agentv1.BackupAction_Detect:
		return nil
	case *agentv1.BackupAction_Run:
		r := op.Run
		if err := s.validateRepo(r.GetRepository()); err != nil {
			return err
		}
		if !uuidRe.MatchString(r.GetSnapshotId()) {
			return invalidf("snapshot_id must be a lowercase UUID")
		}
		return s.validateSources(r.GetSources())
	case *agentv1.BackupAction_ListSnapshots:
		if err := s.validateRepo(op.ListSnapshots.GetRepository()); err != nil {
			return err
		}
		if l := op.ListSnapshots.GetLimit(); l > uint32(s.cfg.MaxSnapshotsList) {
			return invalidf("limit must be at most %d", s.cfg.MaxSnapshotsList)
		}
		return nil
	case *agentv1.BackupAction_Restore:
		r := op.Restore
		if err := s.validateRepo(r.GetRepository()); err != nil {
			return err
		}
		if !ValidSnapshotID(r.GetSnapshotId()) {
			return invalidf("invalid snapshot id")
		}
		if r.GetTargetPath() == "" && len(r.GetDatabases()) == 0 {
			return invalidf("nothing to restore: set target_path or databases")
		}
		if r.GetTargetPath() != "" {
			if err := s.validateTargetSyntax(r.GetTargetPath()); err != nil {
				return err
			}
		} else if len(r.GetSourceLabels()) > 0 {
			return invalidf("source_labels need a target_path")
		}
		for _, l := range r.GetSourceLabels() {
			if !labelRe.MatchString(l) {
				return invalidf("invalid source label %q", l)
			}
		}
		return s.validateDBRestores(r.GetDatabases(), true)
	case *agentv1.BackupAction_RestoreTest:
		r := op.RestoreTest
		if err := s.validateRepo(r.GetRepository()); err != nil {
			return err
		}
		if !ValidSnapshotID(r.GetSnapshotId()) {
			return invalidf("invalid snapshot id")
		}
		for _, d := range r.GetDatabases() {
			if d.GetCreate() {
				return invalidf("restore test databases are always temporary; create must not be set")
			}
		}
		return s.validateDBRestores(r.GetDatabases(), false)
	case *agentv1.BackupAction_Prune:
		p := op.Prune
		if err := s.validateRepo(p.GetRepository()); err != nil {
			return err
		}
		return validateRetention(p.GetRetention())
	}
	return invalidf("unknown backup operation")
}

func validateRetention(r *agentv1.BackupRetention) error {
	if r == nil {
		return invalidf("missing retention")
	}
	vals := []uint32{r.GetKeepLast(), r.GetKeepDaily(), r.GetKeepWeekly(), r.GetKeepMonthly(), r.GetKeepYearly()}
	sum := uint32(0)
	for _, v := range vals {
		if v > maxRetention {
			return invalidf("retention values must be at most %d", maxRetention)
		}
		sum += v
	}
	if sum == 0 {
		return invalidf("retention keeps nothing; set at least one keep_* value")
	}
	return nil
}

func (s *Service) validateRepo(r *agentv1.BackupRepository) error {
	if r == nil {
		return invalidf("missing repository")
	}
	if !uuidRe.MatchString(r.GetJobId()) {
		return invalidf("job_id must be a lowercase UUID")
	}
	switch r.GetEngine() {
	case agentv1.BackupEngine_BACKUP_ENGINE_UNSPECIFIED, agentv1.BackupEngine_BACKUP_ENGINE_AUTO,
		agentv1.BackupEngine_BACKUP_ENGINE_RESTIC, agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN:
	default:
		return invalidf("unknown engine")
	}
	if len(r.GetEncryption().GetKey()) != KeySize {
		return invalidf("encryption key must be %d bytes", KeySize)
	}
	return s.validateS3(r.GetS3())
}

func (s *Service) validateS3(t *agentv1.BackupS3Target) error {
	if t == nil {
		return invalidf("missing S3 target")
	}
	if _, err := ParseEndpoint(t.GetEndpoint(), s.cfg.AllowHTTPEndpoints); err != nil {
		return err
	}
	if !bucketRe.MatchString(t.GetBucket()) || strings.Contains(t.GetBucket(), "..") {
		return invalidf("invalid bucket name")
	}
	if p := t.GetPrefix(); p != "" && (len(p) > 512 || !prefixRe.MatchString(p) || hasDotSegment(p)) {
		return invalidf("invalid prefix (segments of [A-Za-z0-9!_.*'()-], separated by /)")
	}
	if r := t.GetRegion(); r != "" && !regionRe.MatchString(r) {
		return invalidf("invalid region")
	}
	if !accessKeyRe.MatchString(t.GetAccessKeyId()) {
		return invalidf("invalid access key id")
	}
	if sk := t.GetSecretAccessKey(); sk == "" || len(sk) > maxSecretLen || hasControl(sk) {
		return invalidf("invalid secret access key")
	}
	return nil
}

func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// ParseEndpoint checks an S3 endpoint "https://host[:port]" (no path, query,
// user info) and returns it as URL.
func ParseEndpoint(raw string, allowHTTP bool) (*url.URL, error) {
	if raw == "" || len(raw) > 512 {
		return nil, invalidf("invalid S3 endpoint")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, invalidf("invalid S3 endpoint")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowHTTP {
			return nil, invalidf("http S3 endpoints are not allowed (agent.json backups.allow_http_endpoints)")
		}
	default:
		return nil, invalidf("S3 endpoint must use https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Opaque != "" {
		return nil, invalidf("S3 endpoint must be scheme://host[:port] only")
	}
	host := u.Hostname()
	if host == "" || (net.ParseIP(host) == nil && !hostnameRe.MatchString(host)) {
		return nil, invalidf("invalid S3 endpoint host")
	}
	u.Path = ""
	return u, nil
}

func (s *Service) validateSources(src []*agentv1.BackupSource) error {
	if len(src) == 0 {
		return invalidf("no sources")
	}
	if len(src) > s.cfg.MaxSources {
		return invalidf("at most %d sources", s.cfg.MaxSources)
	}
	seen := map[string]bool{}
	for _, x := range src {
		if !labelRe.MatchString(x.GetLabel()) {
			return invalidf("invalid source label %q", x.GetLabel())
		}
		if seen[x.GetLabel()] {
			return invalidf("duplicate source label %q", x.GetLabel())
		}
		seen[x.GetLabel()] = true
		switch v := x.GetSource().(type) {
		case *agentv1.BackupSource_Directory:
			if err := s.validateDirectory(v.Directory); err != nil {
				return fmt.Errorf("source %s: %w", x.GetLabel(), err)
			}
		case *agentv1.BackupSource_Database:
			if !s.cfg.databasesAllowed() {
				return invalidf("database backups are disabled by the local policy (backups.allow_databases)")
			}
			if err := validateDatabase(v.Database, false); err != nil {
				return fmt.Errorf("source %s: %w", x.GetLabel(), err)
			}
		default:
			return invalidf("source %s has no directory or database", x.GetLabel())
		}
	}
	return nil
}

func (s *Service) validateDirectory(d *agentv1.BackupDirectorySource) error {
	p := d.GetPath()
	if err := cleanAbs(p); err != nil {
		return err
	}
	if strings.ContainsRune(p, ',') {
		return invalidf("path %q must not contain a comma", p)
	}
	if !underAny(p, s.cfg.AllowedRoots) {
		return invalidf("path %q is outside the allowed roots", p)
	}
	if isDeniedPath(p, s.cfg.deniedPaths()) {
		return invalidf("path %q is denied by security policy", p)
	}
	n := len(d.GetInclude()) + len(d.GetExclude())
	if n > s.cfg.MaxPatterns {
		return invalidf("at most %d include/exclude patterns", s.cfg.MaxPatterns)
	}
	for _, pat := range append(append([]string{}, d.GetInclude()...), d.GetExclude()...) {
		if err := ValidatePattern(pat); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePattern checks an include/exclude glob: relative, path.Match
// syntax, no "..", no control characters.
func ValidatePattern(p string) error {
	if p == "" || len(p) > maxPatternLen || hasControl(p) {
		return invalidf("invalid pattern %q", p)
	}
	if strings.HasPrefix(p, "/") || hasDotSegment(p) || strings.Contains(p, "**") {
		return invalidf("pattern %q must be relative, without \"..\" or \"**\"", p)
	}
	if _, err := path.Match(p, ""); err != nil {
		return invalidf("pattern %q: %v", p, err)
	}
	return nil
}

func validateDatabase(d *agentv1.BackupDatabaseSource, identifier bool) error {
	if d == nil {
		return invalidf("missing database")
	}
	switch d.GetKind() {
	case agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_POSTGRES,
		agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MYSQL,
		agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB:
	default:
		return invalidf("unknown database kind")
	}
	re := dbNameRe
	if identifier {
		re = dbIdentRe
	}
	if !re.MatchString(d.GetName()) {
		return invalidf("invalid database name %q", d.GetName())
	}
	if h := d.GetHost(); h != "" && net.ParseIP(h) == nil && !hostnameRe.MatchString(h) {
		return invalidf("invalid database host")
	}
	if d.GetPort() > 65535 {
		return invalidf("invalid database port")
	}
	if u := d.GetUsername(); u != "" && !dbUserRe.MatchString(u) {
		return invalidf("invalid database user")
	}
	if pw := d.GetPassword(); len(pw) > maxSecretLen || hasControl(pw) {
		return invalidf("invalid database password (control characters or too long)")
	}
	return nil
}

func (s *Service) validateDBRestores(list []*agentv1.BackupDatabaseRestore, named bool) error {
	if len(list) > 0 && !s.cfg.databasesAllowed() {
		return invalidf("database restores are disabled by the local policy (backups.allow_databases)")
	}
	if len(list) > s.cfg.MaxSources {
		return invalidf("at most %d databases", s.cfg.MaxSources)
	}
	seen := map[string]bool{}
	for _, d := range list {
		if !labelRe.MatchString(d.GetSourceLabel()) {
			return invalidf("invalid source label %q", d.GetSourceLabel())
		}
		if seen[d.GetSourceLabel()] {
			return invalidf("duplicate source label %q", d.GetSourceLabel())
		}
		seen[d.GetSourceLabel()] = true
		t := d.GetTarget()
		if !named && t != nil && t.GetName() == "" {
			// Restore tests name the temporary database themselves; validate
			// the connection with a placeholder name.
			c := cloneDB(t)
			c.Name = "zd_placeholder"
			t = c
		}
		if err := validateDatabase(t, named && d.GetCreate()); err != nil {
			return fmt.Errorf("database %s: %w", d.GetSourceLabel(), err)
		}
	}
	return nil
}

func (s *Service) validateTargetSyntax(p string) error {
	if err := cleanAbs(p); err != nil {
		return err
	}
	if !underAny(p, s.cfg.RestoreRoots) {
		return invalidf("restore target %q is outside the restore roots", p)
	}
	if isDeniedPath(p, s.cfg.deniedPaths()) {
		return invalidf("restore target %q is denied by security policy", p)
	}
	for _, r := range s.cfg.RestoreRoots {
		if p == r {
			return invalidf("restore target must be a directory below %q, not the root itself", r)
		}
	}
	return nil
}

func cleanAbs(p string) error {
	if p == "" || len(p) > maxPathLen || hasControl(p) || !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return invalidf("path %q must be a clean absolute path", p)
	}
	return nil
}

// underAny reports whether p equals or is below one of roots (lexically).
func underAny(p string, roots []string) bool {
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, strings.TrimSuffix(r, "/")+"/") {
			return true
		}
	}
	return false
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasGlob(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

// resolveAncestor resolves symlinks of the deepest existing ancestor of p and
// re-appends the missing trailing components.
func resolveAncestor(p string) (string, error) {
	existing := p
	var rest []string
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		rest = append([]string{filepath.Base(existing)}, rest...)
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{resolved}, rest...)...), nil
}

// expandDeniedPaths returns deduplicated lexical and symlink-resolved forms of
// denied entries so per-file checks during directory walks avoid filesystem calls.
func expandDeniedPaths(denied []string) []string {
	seen := make(map[string]bool, len(denied)*2)
	out := make([]string, 0, len(denied)*2)
	add := func(s string) {
		s = filepath.ToSlash(filepath.Clean(s))
		if s == "" || s == "." || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, pat := range denied {
		if pat == "" {
			continue
		}
		add(pat)
		if hasGlob(pat) {
			dir := filepath.Dir(pat)
			if !hasGlob(dir) {
				if rdir, err := resolveAncestor(dir); err == nil {
					add(filepath.Join(rdir, filepath.Base(pat)))
				}
			}
			continue
		}
		if rpat, err := resolveAncestor(pat); err == nil {
			add(rpat)
		}
	}
	return out
}

func deniedExcludePatterns(denied []string) []string {
	return expandDeniedPaths(denied)
}

// isDeniedPath reports whether p matches or lies below any entry in denied.
// It performs no filesystem access; callers walking real paths should pass the
// result of expandDeniedPaths.
func isDeniedPath(p string, denied []string) bool {
	if len(denied) == 0 {
		return false
	}
	cp := filepath.ToSlash(filepath.Clean(p))
	for _, pat := range denied {
		if pat == "" {
			continue
		}
		cpat := filepath.ToSlash(filepath.Clean(pat))
		if hasGlob(cpat) {
			if matchesGlobOrParent(cp, cpat) {
				return true
			}
			continue
		}
		if cp == cpat || strings.HasPrefix(cp, strings.TrimSuffix(cpat, "/")+"/") {
			return true
		}
	}
	return false
}

func matchesGlobOrParent(cp, pat string) bool {
	cur := cp
	for {
		if ok, err := path.Match(pat, cur); err == nil && ok {
			return true
		}
		parent := path.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// resolveUnder resolves symlinks of p (the deepest existing ancestor for
// paths that do not exist yet) and checks that the result is still below one
// of roots and not in DefaultDeniedPaths, so a symlink cannot redirect a
// source or restore target.
func resolveUnder(p string, roots []string) (string, error) {
	full, _, err := resolveUnderEx(p, roots, DefaultDeniedPaths, false)
	return full, err
}

func resolveUnderDenied(p string, roots, denied []string) (string, error) {
	full, _, err := resolveUnderEx(p, roots, denied, false)
	return full, err
}

// resolveUnderEx resolves p and returns both the resolved path and the
// resolved root containing it. When strict is true, p must resolve strictly
// below the resolved roots (never equal to any root itself).
func resolveUnderEx(p string, roots, denied []string, strict bool) (string, string, error) {
	full, err := resolveAncestor(p)
	if err != nil {
		return "", "", err
	}
	var realRoots []string
	for _, r := range roots {
		rr, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue
		}
		realRoots = append(realRoots, rr)
	}
	matched := ""
	for _, rr := range realRoots {
		if strict && full == rr {
			return "", "", invalidf("path %q resolves to restore root %q itself", p, rr)
		}
		if matched == "" && (full == rr || strings.HasPrefix(full, strings.TrimSuffix(rr, "/")+"/")) {
			matched = rr
		}
	}
	if matched == "" {
		return "", "", invalidf("path %q resolves to %q outside the permitted roots", p, full)
	}
	if isDeniedPath(full, expandDeniedPaths(denied)) {
		return "", "", invalidf("path %q resolves to denied path %q", p, full)
	}
	return full, matched, nil
}

func cloneDB(d *agentv1.BackupDatabaseSource) *agentv1.BackupDatabaseSource {
	return &agentv1.BackupDatabaseSource{
		Kind: d.GetKind(), Name: d.GetName(), Host: d.GetHost(), Port: d.GetPort(),
		Username: d.GetUsername(), Password: d.GetPassword(),
	}
}
