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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
)

// Limits.
const (
	MaxKeys     = 500
	MaxKeyLen   = 128
	MaxValueLen = 4096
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
	p := c.DropInPath
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || !strings.HasSuffix(p, ".conf") {
		errs = append(errs, fmt.Errorf("sysctl.drop_in_path: %q must be an absolute, clean path ending in .conf", p))
	}
	return errors.Join(errs...)
}

var keyRe = regexp.MustCompile(`^[a-z0-9_./-]+$`)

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
		if c == "" || c == "." || c == ".." {
			return nil, fmt.Errorf("invalid sysctl key %q", key)
		}
	}
	return comps, nil
}

// ValidateValue checks a value to write.
func ValidateValue(key, v string) error {
	if len(v) > MaxValueLen {
		return fmt.Errorf("value of %s too long (%d > %d bytes)", key, len(v), MaxValueLen)
	}
	if !utf8.ValidString(v) {
		return fmt.Errorf("value of %s is not valid UTF-8", key)
	}
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("value of %s is empty", key)
	}
	for _, r := range v {
		if r != '\t' && !unicode.IsPrint(r) {
			return fmt.Errorf("value of %s contains a control character", key)
		}
	}
	return nil
}

// Normalize returns v the way the values are compared and reported:
// surrounding whitespace removed, whitespace runs collapsed to one space.
func Normalize(v string) string { return strings.Join(strings.Fields(v), " ") }

// Sysctl accesses kernel parameters.
type Sysctl struct {
	// Root is the file system root ("/" in production, a temp dir in tests).
	Root string
	Cfg  Config
	deny []string
	// write writes one parameter; tests replace it to inject failures.
	write func(path, value string) error
}

// New returns a Sysctl for root ("" = "/").
func New(root string, cfg Config) (*Sysctl, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if root == "" {
		root = "/"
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

// resolve validates key fully and returns its canonical form and the
// parameter file path.
func (s *Sysctl) resolve(key string) (string, string, error) {
	comps, err := components(key)
	if err != nil {
		return "", "", err
	}
	canon, _ := Canonical(key)
	if s.denied(canon) {
		return "", "", fmt.Errorf("sysctl key %s is denied by the local policy", canon)
	}
	p := filepath.Join(append([]string{s.Root, "proc", "sys"}, comps...)...)
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("unknown sysctl key %s", canon)
		}
		return "", "", err
	}
	if !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("sysctl key %s is not a parameter", canon)
	}
	return canon, p, nil
}

// ValidateKeys checks a key list (1..MaxKeys valid, existing, allowed keys
// without duplicates after canonicalization).
func (s *Sysctl) ValidateKeys(keys []string) error {
	if len(keys) == 0 {
		return errors.New("no sysctl keys given")
	}
	if len(keys) > MaxKeys {
		return fmt.Errorf("too many sysctl keys (%d > %d)", len(keys), MaxKeys)
	}
	seen := map[string]bool{}
	for _, k := range keys {
		canon, _, err := s.resolve(k)
		if err != nil {
			return err
		}
		if seen[canon] {
			return fmt.Errorf("duplicate sysctl key %s", canon)
		}
		seen[canon] = true
	}
	return nil
}

// ValidateValues checks an Apply request.
func (s *Sysctl) ValidateValues(values map[string]string) error {
	keys := make([]string, 0, len(values))
	for k, v := range values {
		if err := ValidateValue(k, v); err != nil {
			return err
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return s.ValidateKeys(keys)
}

// Get reads the normalized values; the result is keyed by the keys as
// given.
func (s *Sysctl) Get(keys []string) (map[string]string, error) {
	if err := s.ValidateKeys(keys); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		_, p, _ := s.resolve(k)
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", k, err)
		}
		out[k] = Normalize(string(b))
	}
	return out, nil
}

// Apply writes the values (rolling back on failure) and, with persist,
// updates the drop-in. It returns the values read back, keyed as given.
func (s *Sysctl) Apply(values map[string]string, persist bool) (map[string]string, error) {
	if err := s.ValidateValues(values); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var done []written
	for _, k := range keys {
		_, p, _ := s.resolve(k)
		old, err := os.ReadFile(p)
		if err != nil {
			return nil, s.rollback(fmt.Errorf("read %s: %w", k, err), done)
		}
		if err := s.write(p, Normalize(values[k])); err != nil {
			return nil, s.rollback(fmt.Errorf("write %s: %w", k, err), done)
		}
		done = append(done, written{p, Normalize(string(old))})
	}
	if persist {
		if err := s.persist(values); err != nil {
			return nil, fmt.Errorf("values applied, but persisting failed: %w", err)
		}
	}
	return s.Get(keys)
}

// written records a parameter changed by Apply and its previous value.
type written struct{ path, old string }

func (s *Sysctl) rollback(err error, done []written) error {
	var errs []error
	for i := len(done) - 1; i >= 0; i-- {
		if werr := s.write(done[i].path, done[i].old); werr != nil {
			errs = append(errs, werr)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w (rollback failed: %w)", err, errors.Join(errs...))
	}
	return err
}

func writeParam(p, v string) error {
	// O_TRUNC like "echo v > /proc/sys/...": procfs ignores it, regular files
	// (tests) need it.
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(v); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

const dropInHeader = "# Managed by ZenitDeck (SysctlAction persist). Manual changes are overwritten.\n"

// DropInValues returns the values currently in the managed drop-in
// (canonical key -> value).
func (s *Sysctl) DropInValues() (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(s.Root, s.Cfg.DropInPath))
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
// with invalid keys are skipped.
func ParseConf(s string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' || l[0] == ';' {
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
		out[canon] = Normalize(v)
	}
	return out
}

// FormatConf renders the managed drop-in.
func FormatConf(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for k := range values {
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

func (s *Sysctl) persist(values map[string]string) error {
	cur, err := s.DropInValues()
	if err != nil {
		return err
	}
	for k, v := range values {
		canon, _ := Canonical(k)
		cur[canon] = Normalize(v)
	}
	p := filepath.Join(s.Root, s.Cfg.DropInPath)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // /etc/sysctl.d is world-readable by convention
		return err
	}
	return fsutil.WriteFileAtomic(p, []byte(FormatConf(cur)), 0o644)
}
