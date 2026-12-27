package gamecatalog

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrInvalid marks validation errors (map to InvalidArgument).
var ErrInvalid = errors.New("invalid")

var (
	instanceIDRe = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,24}[a-z0-9])?$`)
	versionRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	intRe        = regexp.MustCompile(`^-?[0-9]{1,18}$`)
)

// forbiddenChars may never appear in a string or secret value: quotes,
// backslash, shell and systemd specifiers, braces, parentheses and
// separators that could break out of a config value or an argument.
const forbiddenChars = "\"'`\\$%{}()[];<>|&="

// MaxInstanceIDLength keeps "zd-gs-<instance>" within the 32 character
// limit of Linux user names.
const MaxInstanceIDLength = 26

// UserPrefix and UnitPrefix name the per-instance user and unit.
const (
	UserPrefix = "zd-gs-"
	UnitPrefix = "zd-gs-"
)

// UserName returns the system user of an instance.
func UserName(instanceID string) string { return UserPrefix + instanceID }

// UnitName returns the systemd service of an instance.
func UnitName(instanceID string) string { return UnitPrefix + instanceID + ".service" }

// SocketUnitName returns the console socket unit (stdin consoles).
func SocketUnitName(instanceID string) string { return UnitPrefix + instanceID + "-console.socket" }

func invalidf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// ValidateInstanceID checks an instance id.
func ValidateInstanceID(id string) error {
	if !instanceIDRe.MatchString(id) || strings.Contains(id, "--") {
		return invalidf("instance id must be 1-%d characters [a-z0-9-], start with a letter and not end with '-'", MaxInstanceIDLength)
	}
	return nil
}

// ValidateTemplateID checks a template id.
func ValidateTemplateID(id string) error {
	if !idRe.MatchString(id) {
		return invalidf("invalid template id")
	}
	return nil
}

// ValidateVersion checks a game version / Steam branch ("" allowed).
func ValidateVersion(v string) error {
	if v != "" && !versionRe.MatchString(v) {
		return invalidf("version must match %s", versionRe)
	}
	return nil
}

// ValidateConsoleCommand checks a console command: one line of printable
// characters, at most maxBytes bytes.
func ValidateConsoleCommand(cmd string, maxBytes int) error {
	switch {
	case strings.TrimSpace(cmd) == "":
		return invalidf("console command is empty")
	case len(cmd) > maxBytes:
		return invalidf("console command exceeds %d bytes", maxBytes)
	case !utf8.ValidString(cmd) || !printable(cmd):
		return invalidf("console command must be a single line of printable characters")
	}
	return nil
}

// CheckDownloadURL checks that u is an https URL on one of the allowed hosts
// (no user info, no explicit port other than 443).
func CheckDownloadURL(raw string, allowed []string) error {
	if !printable(raw) || strings.ContainsRune(raw, '\\') {
		return invalidf("invalid URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return invalidf("invalid URL")
	}
	if u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return invalidf("URL must be https without credentials")
	}
	if p := u.Port(); p != "" && p != "443" {
		return invalidf("URL must use port 443")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return invalidf("URL host is empty")
	}
	for _, h := range allowed {
		if host == h {
			return nil
		}
	}
	return invalidf("host %q is not allowed by the template", host)
}

// Check validates one value against the setting schema.
func (s *Setting) Check(v string) error {
	switch s.Type {
	case TypeString, TypeSecret:
		if !utf8.ValidString(v) || !printable(v) || strings.ContainsAny(v, forbiddenChars) {
			return invalidf("%s: contains forbidden characters (control characters or %s)", s.Key, forbiddenChars)
		}
		if strings.TrimSpace(v) != v {
			return invalidf("%s: leading or trailing spaces are not allowed", s.Key)
		}
		n := utf8.RuneCountInString(v)
		if n < s.MinLength || n > s.MaxLength {
			return invalidf("%s: length must be %d-%d", s.Key, s.MinLength, s.MaxLength)
		}
		if s.re != nil && !s.re.MatchString(v) {
			return invalidf("%s: does not match %s", s.Key, s.Pattern)
		}
	case TypeInt, TypePort:
		if !intRe.MatchString(v) {
			return invalidf("%s: must be an integer", s.Key)
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < s.Min || n > s.Max {
			return invalidf("%s: must be between %d and %d", s.Key, s.Min, s.Max)
		}
		if strconv.FormatInt(n, 10) != v {
			return invalidf("%s: must be written without leading zeros or sign", s.Key)
		}
	case TypeBool:
		if v != "true" && v != "false" {
			return invalidf("%s: must be true or false", s.Key)
		}
	case TypeEnum:
		for _, o := range s.Options {
			if v == o {
				return nil
			}
		}
		return invalidf("%s: must be one of %s", s.Key, strings.Join(s.Options, ", "))
	default:
		return invalidf("%s: unknown type", s.Key)
	}
	return nil
}

// ValidateValues checks user supplied values: every key must exist in the
// schema and every value must pass Check. Secret values may be empty
// (meaning "keep" or "generate"); required non-secret values may not.
// It does not apply defaults (see Resolve).
func (t *Template) ValidateValues(values map[string]string) error {
	if len(values) > MaxSettings {
		return invalidf("too many settings")
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var errs []error
	for _, k := range keys {
		s, ok := t.Setting(k)
		if !ok {
			errs = append(errs, invalidf("unknown setting %q", truncateKey(k)))
			continue
		}
		v := values[k]
		if v == "" && (s.Type == TypeSecret || (!s.Required && s.Type == TypeString)) {
			if s.Type == TypeString && s.MinLength > 0 {
				errs = append(errs, invalidf("%s: length must be %d-%d", s.Key, s.MinLength, s.MaxLength))
			}
			continue
		}
		if err := s.Check(v); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func truncateKey(k string) string {
	if len(k) > 64 {
		return k[:64] + "..."
	}
	return k
}

// Resolve returns the complete settings of an instance: current (the stored
// settings, may be nil) overlaid with set, keys in unset reset to their
// default, defaults for missing settings and generated secrets. Immutable
// settings may only be changed when current is nil (installation). It
// validates the result, including distinct port numbers.
func (t *Template) Resolve(current, set map[string]string, unset []string) (map[string]string, error) {
	if err := t.ValidateValues(set); err != nil {
		return nil, err
	}
	install := current == nil
	out := map[string]string{}
	for k, v := range current {
		if _, ok := t.Setting(k); ok {
			out[k] = v
		}
	}
	for _, k := range unset {
		s, ok := t.Setting(k)
		if !ok {
			return nil, invalidf("unknown setting %q", truncateKey(k))
		}
		if s.Immutable && !install {
			return nil, invalidf("%s: cannot be changed after the installation", k)
		}
		if _, dup := set[k]; dup {
			return nil, invalidf("%s: both set and reset", k)
		}
		delete(out, k)
	}
	for k, v := range set {
		s, _ := t.Setting(k)
		if s.Type == TypeSecret && v == "" {
			continue // keep / generate
		}
		if s.Immutable && !install && out[k] != v {
			return nil, invalidf("%s: cannot be changed after the installation", k)
		}
		out[k] = v
	}
	var errs []error
	for i := range t.Settings {
		s := &t.Settings[i]
		v, ok := out[s.Key]
		if !ok || v == "" {
			switch {
			case s.Type == TypeSecret && s.Generate:
				if s.MaxLength > 0 && s.MaxLength < MinGeneratedSecretLength {
					return nil, invalidf("%s: generated secret max_length must be at least %d", s.Key, MinGeneratedSecretLength)
				}
				g, err := GenerateSecret(max(s.MinLength, 24), s.MaxLength)
				if err != nil {
					return nil, err
				}
				if err := s.Check(g); err != nil {
					return nil, err
				}
				out[s.Key] = g
				continue
			case s.Default != "":
				out[s.Key] = s.Default
				continue
			case s.Required:
				errs = append(errs, invalidf("%s: required", s.Key))
				continue
			default:
				out[s.Key] = ""
				if s.MinLength > 0 {
					errs = append(errs, invalidf("%s: required", s.Key))
				}
				continue
			}
		}
		if err := s.Check(v); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if _, err := t.ResolvePorts(out); err != nil {
		return nil, err
	}
	return out, nil
}

// ResolvedPort is a port with its number.
type ResolvedPort struct {
	Name     string
	Protocol string
	Port     uint32
}

func parsePortValue(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != raw {
		return 0, errors.New("invalid port")
	}
	return n, nil
}

// ResolvePorts returns the ports of resolved settings and rejects
// duplicates (same number and protocol).
func (t *Template) ResolvePorts(values map[string]string) ([]ResolvedPort, error) {
	seen := map[string]string{}
	var out []ResolvedPort
	for _, p := range t.Ports {
		base, err := parsePortValue(values[p.Setting])
		if err != nil {
			return nil, invalidf("port %s: setting %s is not set or invalid", p.Name, p.Setting)
		}
		if p.Offset < 0 || p.Offset > 100 {
			return nil, invalidf("port %s: offset %d out of range", p.Name, p.Offset)
		}
		n := base + p.Offset
		if n < 1 || n > 65535 {
			return nil, invalidf("port %s: %d out of range", p.Name, n)
		}
		k := fmt.Sprintf("%s/%d", p.Protocol, n)
		if other, dup := seen[k]; dup {
			return nil, invalidf("ports %s and %s both use %s", other, p.Name, k)
		}
		seen[k] = p.Name
		out = append(out, ResolvedPort{Name: p.Name, Protocol: p.Protocol, Port: uint32(n)})
	}
	// An RCON port must not clash with a game port of the other protocol
	// either when the game binds both (conservative: same number, any
	// protocol, for the console port).
	if t.Console.PortSetting != "" {
		rp, err := parsePortValue(values[t.Console.PortSetting])
		if err != nil {
			return nil, invalidf("console port: setting %s is not set or invalid", t.Console.PortSetting)
		}
		for i, p := range t.Ports {
			if (p.Setting != t.Console.PortSetting || p.Offset != 0) && int(out[i].Port) == rp {
				return nil, invalidf("console port %d equals port %s", rp, p.Name)
			}
		}
	}
	return out, nil
}

// PublicSettings returns the settings without secret values and the keys of
// secrets that have a value.
func (t *Template) PublicSettings(values map[string]string) (public map[string]string, secretKeys []string) {
	public = map[string]string{}
	for k, v := range values {
		s, ok := t.Setting(k)
		if !ok {
			continue
		}
		if s.Type == TypeSecret {
			if v != "" {
				secretKeys = append(secretKeys, k)
			}
			continue
		}
		public[k] = v
	}
	sort.Strings(secretKeys)
	return public, secretKeys
}

const secretAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

// GenerateSecret returns a random alphanumeric secret of n characters
// (bounded by maxLen).
func GenerateSecret(n, maxLen int) (string, error) {
	if n < 0 || maxLen < 0 {
		return "", invalidf("secret length bounds must not be negative")
	}
	if n == 0 {
		n = 24
	}
	if maxLen > 0 && n > maxLen {
		n = maxLen
	}
	if n > MaxStringLength {
		return "", invalidf("secret length exceeds %d", MaxStringLength)
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	// Rejection-free mapping is biased by at most 256 mod 56; acceptable for
	// generated game passwords, but use rejection sampling anyway.
	out := make([]byte, 0, n)
	buf := b
	for len(out) < n {
		for _, c := range buf {
			if int(c) < 256-256%len(secretAlphabet) {
				out = append(out, secretAlphabet[int(c)%len(secretAlphabet)])
				if len(out) == n {
					break
				}
			}
		}
		if len(out) < n {
			buf = make([]byte, n)
			if _, err := rand.Read(buf); err != nil {
				return "", err
			}
		}
	}
	return string(out), nil
}
