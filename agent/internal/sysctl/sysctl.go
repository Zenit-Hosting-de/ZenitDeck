// Package sysctl reads and writes kernel parameters below /proc/sys and
// maintains the managed persistence drop-in /etc/sysctl.d/90-zenitdeck.conf
// (SysctlAction, shared configuration of logical clusters).
//
// Keys (SECURITY.md 4.3):
//   - dotted ("net.ipv4.ip_forward") or slash notation ("net/ipv4/ip_forward");
//     as in sysctl(8) the first separator decides. In dotted notation a "/"
//     stands for a literal "." in a name ("net.ipv4.conf.eth0/100.rp_filter").
//   - only [a-z0-9_.-/], at most MaxKeyLen characters, no empty, "." or ".."
//     path components;
//   - the parameter file /proc/sys/<path> must exist and be a regular file
//     (no symlinks);
//   - keys on the local deny list (Config.Deny, exact key or subtree) are
//     rejected. The defaults cover parameters that make the kernel execute
//     programs (kernel.modprobe, kernel.core_pattern, ...).
//
// Values are at most MaxValueLen bytes of printable characters (tabs
// allowed, no newline), so they cannot inject lines into the drop-in.
//
// Apply writes all values to /proc/sys; if one write fails, the values
// already written are restored and the action fails. With persist the
// values are merged into the managed drop-in, which is written atomically.
package sysctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
)

// Limits.
const (
	MaxKeys     = 500
	MaxKeyLen   = 128
	MaxValueLen = 4096

	// rollbackTimeout bounds rollback writes after a failed apply, using a
	// context detached from caller cancellation so partial writes are restored.
	rollbackTimeout = 30 * time.Second
)

// DefaultDropIn is the managed persistence file.
const DefaultDropIn = "/etc/sysctl.d/90-zenitdeck.conf"

// DefaultDeny lists keys (and their subtrees) that are never read or written
// through the panel: they make the kernel execute a program or register
// interpreters, i.e. would turn a sysctl change into code execution as root.
var DefaultDeny = []string{
	"kernel.modprobe",
	"kernel.core_pattern",
	"kernel.poweroff_cmd",
	"kernel.hotplug",
	"kernel.usermodehelper",
	"fs.binfmt_misc",
}

// Config is the "sysctl" section of agent.json. Whether the action is
// allowed at all is controlled by policy.system.
//
//	"sysctl": {
//	  "deny": ["kernel.modprobe", "kernel.core_pattern", "kernel.poweroff_cmd",
//	           "kernel.hotplug", "kernel.usermodehelper", "fs.binfmt_misc"],
//	  "drop_in_path": "/etc/sysctl.d/90-zenitdeck.conf"
//	}
type Config struct {
	// Deny lists keys in dotted notation; a key also denies its subtree.
	// Setting it replaces the defaults.
	Deny []string `json:"deny"`
	// DropInPath is the managed persistence file.
	DropInPath string `json:"drop_in_path"`
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{Deny: append([]string(nil), DefaultDeny...), DropInPath: DefaultDropIn}
}

// Validate checks the configuration (field names relative to "sysctl").
func (c Config) Validate() error {
	var errs []error
	for i, d := range c.Deny {
		if _, err := Canonical(d); err != nil {
			errs = append(errs, fmt.Errorf("sysctl.deny[%d]: %w", i, err))
		}
	}
	if err := validateDropInPath(c.DropInPath); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func validateDropInPath(p string) error {
	if p == "" || !utf8.ValidString(p) {
		return fmt.Errorf("sysctl.drop_in_path: %q must be an absolute, clean path ending in .conf", p)
	}
	for _, r := range p {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("sysctl.drop_in_path: %q must not contain control characters", p)
		}
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("sysctl.drop_in_path: %q must not contain backslashes", p)
	}
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || !strings.HasSuffix(p, ".conf") {
		return fmt.Errorf("sysctl.drop_in_path: %q must be an absolute, clean path ending in .conf", p)
	}
	base := filepath.Base(p)
	if base == ".conf" || base == "." || base == ".." {
		return fmt.Errorf("sysctl.drop_in_path: %q must have a valid .conf file name", p)
	}
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("sysctl.drop_in_path: %q must not contain path traversal segments", p)
		}
	}
	return nil
}

func isWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

var keyRe = regexp.MustCompile(`\A[a-z0-9_./-]+\z`)

// Canonical validates key syntactically and returns it in dotted notation
// (literal dots in names written as "/").
func Canonical(key string) (string, error) {
	comps, err := components(key)
	if err != nil {
		return "", err
	}
	for i, c := range comps {
		comps[i] = strings.ReplaceAll(c, ".", "/")
	}
	return strings.Join(comps, "."), nil
}

// components splits key into the path components below /proc/sys.
func components(key string) ([]string, error) {
	// A leading '-' is sysctl.d's "ignore failure" prefix: such a key would
	// mean a different parameter once rendered into the drop-in.
	if key == "" || len(key) > MaxKeyLen || !keyRe.MatchString(key) || key[0] == '-' {
		return nil, fmt.Errorf("invalid sysctl key %q", key)
	}
	var comps []string
	if i := strings.IndexAny(key, "./"); i >= 0 && key[i] == '/' {
		comps = strings.Split(key, "/")
	} else {
		comps = strings.Split(key, ".")
		for j, c := range comps {
			comps[j] = strings.ReplaceAll(c, "/", ".")
		}
	}
	for _, c := range comps {
		if c == "" || c == "." || c == ".." || strings.ContainsAny(c, "/\x00") {
			return nil, fmt.Errorf("invalid sysctl key %q", key)
		}
	}
	return comps, nil
}

// ValidateValue checks a value to write.
func ValidateValue(key, v string) error {
	if len(v) > MaxValueLen {
		return fmt.Errorf("value of %q too long (%d > %d bytes)", key, len(v), MaxValueLen)
	}
	if !utf8.ValidString(v) {
		return fmt.Errorf("value of %q is not valid UTF-8", key)
	}
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("value of %q is empty", key)
	}
	for _, r := range v {
		if r == 0 {
			return fmt.Errorf("value of %q contains a NUL control character", key)
		}
		if r != '\t' && !unicode.IsPrint(r) {
			return fmt.Errorf("value of %q contains a control character", key)
		}
	}
	return nil
}

// Normalize returns v the way the values are compared and reported:
// surrounding whitespace removed, whitespace runs collapsed to one space.
func Normalize(v string) string { return strings.Join(strings.Fields(v), " ") }

// Sysctl accesses kernel parameters.
type Sysctl struct {
	mu sync.Mutex

	// Root is the file system root ("/" in production, a temp dir in tests).
	Root string
	Cfg  Config
	deny []string
	// write writes one parameter; tests replace it to inject failures.
	write func(path, value string) error
	// writeCtx writes one parameter with a context; if non-nil it takes
	// precedence over write (used by tests to inspect rollback contexts).
	writeCtx func(ctx context.Context, path, value string) error
}

// New returns a Sysctl for root ("" = "/").
func New(root string, cfg Config) (*Sysctl, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if root == "" {
		root = "/"
	}
	if cfg.Deny != nil {
		cfg.Deny = append([]string(nil), cfg.Deny...)
	}
	s := &Sysctl{Root: root, Cfg: cfg, write: writeParam}
	for _, d := range cfg.Deny {
		c, _ := Canonical(d)
		s.deny = append(s.deny, c)
	}
	return s, nil
}

// denied reports whether the canonical key is on the deny list.
func (s *Sysctl) denied(canon string) bool {
	for _, d := range s.deny {
		if canon == d || strings.HasPrefix(canon, d+".") {
			return true
		}
	}
	return false
}

type resolvedParam struct {
	key   string
	canon string
	path  string
}

// resolve validates key fully and returns its canonical form and the
// parameter file path, rejecting symlinks in any component below /proc/sys.
func (s *Sysctl) resolve(key string) (string, string, error) {
	comps, err := components(key)
	if err != nil {
		return "", "", err
	}
	canon, _ := Canonical(key)
	if s.denied(canon) {
		return "", "", fmt.Errorf("sysctl key %s is denied by the local policy", canon)
	}
	root := s.Root
	if root == "" {
		root = "/"
	}
	base := filepath.Clean(filepath.Join(root, "proc", "sys"))
	cur := base
	for i, c := range comps {
		cur = filepath.Join(cur, c)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", "", fmt.Errorf("unknown sysctl key %s", canon)
			}
			return "", "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("sysctl key %s is not a parameter", canon)
		}
		if i < len(comps)-1 {
			if !fi.IsDir() {
				return "", "", fmt.Errorf("sysctl key %s is not a parameter", canon)
			}
		} else if !fi.Mode().IsRegular() {
			return "", "", fmt.Errorf("sysctl key %s is not a parameter", canon)
		}
	}
	if !isWithin(base, cur) {
		return "", "", fmt.Errorf("invalid sysctl key %q", key)
	}
	return canon, cur, nil
}

func (s *Sysctl) resolveKeysLocked(keys []string) ([]resolvedParam, error) {
	if len(keys) == 0 {
		return nil, errors.New("no sysctl keys given")
	}
	if len(keys) > MaxKeys {
		return nil, fmt.Errorf("too many sysctl keys (%d > %d)", len(keys), MaxKeys)
	}
	seen := make(map[string]bool, len(keys))
	out := make([]resolvedParam, 0, len(keys))
	for _, k := range keys {
		canon, p, err := s.resolve(k)
		if err != nil {
			return nil, err
		}
		if seen[canon] {
			return nil, fmt.Errorf("duplicate sysctl key %s", canon)
		}
		seen[canon] = true
		out = append(out, resolvedParam{key: k, canon: canon, path: p})
	}
	return out, nil
}

// ValidateKeys checks a key list (1..MaxKeys valid, existing, allowed keys
// without duplicates after canonicalization).
func (s *Sysctl) ValidateKeys(keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.resolveKeysLocked(keys)
	return err
}

func (s *Sysctl) validateValuesLocked(values map[string]string) ([]resolvedParam, error) {
	if len(values) == 0 {
		return nil, errors.New("no sysctl keys given")
	}
	if len(values) > MaxKeys {
		return nil, fmt.Errorf("too many sysctl keys (%d > %d)", len(values), MaxKeys)
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, err := Canonical(k); err != nil {
			return nil, err
		}
		if err := ValidateValue(k, values[k]); err != nil {
			return nil, err
		}
	}
	return s.resolveKeysLocked(keys)
}

// ValidateValues checks an Apply request.
func (s *Sysctl) ValidateValues(values map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.validateValuesLocked(values)
	return err
}

// Get reads the normalized values; the result is keyed by the keys as
// given.
func (s *Sysctl) Get(keys []string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getLocked(keys)
}

func (s *Sysctl) getLocked(keys []string) (map[string]string, error) {
	resolved, err := s.resolveKeysLocked(keys)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(resolved))
	for _, rp := range resolved {
		b, err := readRegularFile(rp.path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rp.key, err)
		}
		out[rp.key] = Normalize(string(b))
	}
	return out, nil
}

// Apply writes the values (rolling back on failure) and, with persist,
// updates the drop-in. It returns the values read back, keyed as given.
func (s *Sysctl) Apply(values map[string]string, persist bool) (map[string]string, error) {
	return s.ApplyContext(context.Background(), values, persist)
}

// ApplyContext writes the values (rolling back on failure using a context
// detached from caller cancellation with a bounded timeout) and, with persist,
// updates the drop-in. It returns the values read back, keyed as given.
func (s *Sysctl) ApplyContext(ctx context.Context, values map[string]string, persist bool) (map[string]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, err := s.validateValuesLocked(values)
	if err != nil {
		return nil, err
	}
	if persist {
		if _, err := s.dropInPathLocked(); err != nil {
			return nil, err
		}
	}

	keys := make([]string, len(resolved))
	var done []written
	for i, rp := range resolved {
		keys[i] = rp.key
		old, err := readRegularFile(rp.path)
		if err != nil {
			return nil, s.rollback(ctx, fmt.Errorf("read %s: %w", rp.key, err), done)
		}
		if err := s.writeOne(ctx, rp.path, Normalize(values[rp.key])); err != nil {
			return nil, s.rollback(ctx, fmt.Errorf("write %s: %w", rp.key, err), done)
		}
		done = append(done, written{rp.path, Normalize(string(old))})
	}
	if persist {
		if err := s.persistLocked(values); err != nil {
			return nil, fmt.Errorf("values applied, but persisting failed: %w", err)
		}
	}
	return s.getLocked(keys)
}

// written records a parameter changed by Apply and its previous value.
type written struct{ path, old string }

func (s *Sysctl) writeOne(ctx context.Context, path, value string) error {
	if s.writeCtx != nil {
		return s.writeCtx(ctx, path, value)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.write != nil {
		return s.write(path, value)
	}
	return writeParam(path, value)
}

func (s *Sysctl) rollback(ctx context.Context, err error, done []written) error {
	if len(done) == 0 {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	var errs []error
	for i := len(done) - 1; i >= 0; i-- {
		if werr := s.writeOne(rollbackCtx, done[i].path, done[i].old); werr != nil {
			errs = append(errs, werr)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w (rollback failed: %w)", err, errors.Join(errs...))
	}
	return err
}

func readRegularFile(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return io.ReadAll(f)
}

func writeParam(p, v string) error {
	// O_TRUNC like "echo v > /proc/sys/...": procfs ignores it, regular files
	// (tests) need it. O_NOFOLLOW and O_NONBLOCK guard against symlink swaps
	// or blocking on non-regular files between Lstat and open.
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return errors.New("not a regular file")
	}
	if _, err := f.WriteString(v); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

const dropInHeader = "# Managed by ZenitDeck (SysctlAction persist). Manual changes are overwritten.\n"

func (s *Sysctl) dropInPathLocked() (string, error) {
	p := s.Cfg.DropInPath
	if err := validateDropInPath(p); err != nil {
		return "", err
	}
	root := s.Root
	if root == "" {
		root = "/"
	}
	root = filepath.Clean(root)
	rel := strings.TrimPrefix(p, "/")
	parts := strings.Split(rel, "/")
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("sysctl.drop_in_path: %q must not traverse symlink %q", p, cur)
		}
		if i < len(parts)-1 {
			if !fi.IsDir() {
				return "", fmt.Errorf("sysctl.drop_in_path: parent %q is not a directory", cur)
			}
		} else if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("sysctl.drop_in_path: %q is not a regular file", p)
		}
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	if !isWithin(root, full) {
		return "", fmt.Errorf("sysctl.drop_in_path: %q escapes root", p)
	}
	return full, nil
}

// DropInValues returns the values currently in the managed drop-in
// (canonical key -> value).
func (s *Sysctl) DropInValues() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.dropInPathLocked()
	if err != nil {
		return nil, err
	}
	return s.readDropInValues(p)
}

func (s *Sysctl) readDropInValues(p string) (map[string]string, error) {
	b, err := readRegularFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseConf(string(b)), nil
}

// ParseConf parses sysctl.d syntax ("key = value", comments with # or ;,
// a leading "-" ignores errors). Keys are returned in canonical form; lines
// with invalid keys or values are skipped.
func ParseConf(s string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSuffix(l, "\r")
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || trimmed[0] == '#' || trimmed[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		k = strings.TrimPrefix(strings.TrimSpace(k), "-")
		canon, err := Canonical(k)
		if err != nil {
			continue
		}
		if err := ValidateValue(canon, strings.Trim(v, " \t")); err != nil {
			continue
		}
		out[canon] = Normalize(v)
	}
	return out
}

// FormatConf renders the managed drop-in, skipping any entries with invalid
// keys or values.
func FormatConf(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for k, v := range values {
		if _, err := Canonical(k); err != nil {
			continue
		}
		if err := ValidateValue(k, v); err != nil {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(dropInHeader)
	for _, k := range keys {
		b.WriteString(k + " = " + values[k] + "\n")
	}
	return b.String()
}

func (s *Sysctl) persistLocked(values map[string]string) error {
	p, err := s.dropInPathLocked()
	if err != nil {
		return err
	}
	cur, err := s.readDropInValues(p)
	if err != nil {
		return err
	}
	for k, v := range values {
		canon, err := Canonical(k)
		if err != nil {
			return err
		}
		if err := ValidateValue(canon, v); err != nil {
			return err
		}
		cur[canon] = Normalize(v)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // /etc/sysctl.d is world-readable by convention
		return err
	}
	if _, err := s.dropInPathLocked(); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(p, []byte(FormatConf(cur)), 0o644)
}
