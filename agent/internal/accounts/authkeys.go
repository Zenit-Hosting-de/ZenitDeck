package accounts

import (
	"bytes"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Markers of the managed block in authorized_keys.
const (
	BeginMarker = "# BEGIN ZENITDECK MANAGED KEYS"
	EndMarker   = "# END ZENITDECK MANAGED KEYS"
	blockNote   = "# Managed by ZenitDeck. Changes inside this block are overwritten."
)

// KeyFile is a parsed authorized_keys file: the bytes before and after the
// managed block are kept exactly as read.
type KeyFile struct {
	// Before is everything up to the BEGIN line (the whole file if there is
	// no block).
	Before []byte
	// Managed are the lines inside the block (without line terminators).
	Managed []string
	// After is everything following the END line.
	After []byte
	// HasBlock reports whether the file contained a managed block.
	HasBlock bool
}

// splitLines splits data into lines including their terminators.
func splitLines(data []byte) [][]byte {
	var out [][]byte
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			out = append(out, data)
			break
		}
		out = append(out, data[:i+1])
		data = data[i+1:]
	}
	return out
}

func markerOf(line []byte) string {
	return strings.TrimRight(string(line), "\r\n\t ")
}

// ParseKeyFile splits an authorized_keys file into foreign content and the
// managed block. A file with more than one block or unbalanced markers is
// rejected so that nothing is guessed.
func ParseKeyFile(data []byte) (*KeyFile, error) {
	kf := &KeyFile{}
	begin, end := -1, -1
	offset := 0
	var managed []string
	for _, l := range splitLines(data) {
		switch markerOf(l) {
		case BeginMarker:
			if begin >= 0 {
				return nil, errors.New("authorized_keys contains more than one ZenitDeck block")
			}
			begin = offset
		case EndMarker:
			if begin < 0 || end >= 0 {
				return nil, errors.New("authorized_keys contains an unbalanced ZenitDeck END marker")
			}
			end = offset + len(l)
		default:
			if begin >= 0 && end < 0 {
				managed = append(managed, strings.TrimRight(string(l), "\r\n"))
			}
		}
		offset += len(l)
	}
	switch {
	case begin < 0:
		kf.Before = data
	case end < 0:
		return nil, errors.New("authorized_keys contains a ZenitDeck BEGIN marker without END marker")
	default:
		kf.Before = data[:begin]
		kf.After = data[end:]
		kf.Managed = managed
		kf.HasBlock = true
	}
	return kf, nil
}

// Render returns the file content with the managed block replaced by lines.
// Without lines the block is removed. Foreign content is kept byte for byte;
// a new block is appended at the end of the file. Render is idempotent:
// parsing its output and rendering the same lines again yields the same bytes.
func (kf *KeyFile) Render(lines []string) []byte {
	var b bytes.Buffer
	b.Write(kf.Before)
	if len(lines) > 0 {
		if !kf.HasBlock && b.Len() > 0 && !bytes.HasSuffix(b.Bytes(), []byte("\n")) {
			b.WriteByte('\n')
		}
		b.WriteString(BeginMarker + "\n" + blockNote + "\n")
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
		b.WriteString(EndMarker + "\n")
	}
	b.Write(kf.After)
	return b.Bytes()
}

// ForeignLines returns the lines outside the managed block.
func (kf *KeyFile) ForeignLines() []string {
	var out []string
	for _, part := range [][]byte{kf.Before, kf.After} {
		for _, l := range splitLines(part) {
			out = append(out, strings.TrimRight(string(l), "\r\n"))
		}
	}
	return out
}

// parseKeyLine parses one authorized_keys line; ok is false for blank,
// comment and unparsable lines.
func parseKeyLine(line string) (pk ssh.PublicKey, comment string, options []string, ok bool) {
	t := strings.TrimSpace(line)
	if t == "" || t[0] == '#' {
		return nil, "", nil, false
	}
	pk, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(t))
	if err != nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, "", nil, false
	}
	return pk, comment, options, true
}

// ManagedKeys converts the managed lines into AuthorizedKey messages
// (unparsable lines are skipped).
func (kf *KeyFile) ManagedKeys() []*agentv1.AuthorizedKey {
	var out []*agentv1.AuthorizedKey
	for _, l := range kf.Managed {
		pk, comment, opts, ok := parseKeyLine(l)
		if !ok {
			continue
		}
		// The block lives in a file the account owner can edit: comment and
		// options are reported as found, but made safe to marshal (proto3
		// strings must be valid UTF-8) and to display.
		options := optionsToProto(opts)
		for i, o := range options {
			options[i] = sanitizeText(o, MaxOptionValueBytes+64)
		}
		out = append(out, &agentv1.AuthorizedKey{
			Type:        pk.Type(),
			Key:         base64.StdEncoding.EncodeToString(pk.Marshal()),
			Comment:     sanitizeText(comment, MaxCommentBytes),
			Options:     options,
			Fingerprint: ssh.FingerprintSHA256(pk),
		})
	}
	return out
}

// sanitizeText makes untrusted text from a key file safe to report: invalid
// UTF-8 and characters printable rejects are replaced by U+FFFD and the
// result is cut to at most limit bytes (on a rune boundary).
func sanitizeText(s string, limit int) string {
	if printable(s) && len(s) <= limit {
		return s
	}
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(s, "\uFFFD") {
		if !printable(string(r)) {
			r = utf8.RuneError
		}
		if b.Len()+utf8.RuneLen(r) > limit {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ForeignKeys returns the keys outside the managed block with only comment
// and fingerprint filled in.
func (kf *KeyFile) ForeignKeys() []*agentv1.AuthorizedKey {
	var out []*agentv1.AuthorizedKey
	for _, l := range kf.ForeignLines() {
		pk, comment, _, ok := parseKeyLine(l)
		if !ok {
			continue
		}
		if !printable(comment) || len(comment) > MaxCommentBytes {
			comment = ""
		}
		out = append(out, &agentv1.AuthorizedKey{Comment: comment, Fingerprint: ssh.FingerprintSHA256(pk)})
	}
	return out
}

// optionsToProto converts options as returned by ssh.ParseAuthorizedKey
// (`from="a,b"`) into the "name=value" form of the proto.
func optionsToProto(opts []string) []string {
	out := make([]string, 0, len(opts))
	for _, o := range opts {
		name, val, hasVal := strings.Cut(o, "=")
		if !hasVal {
			out = append(out, o)
			continue
		}
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = strings.ReplaceAll(val[1:len(val)-1], `\"`, `"`)
		}
		out = append(out, name+"="+val)
	}
	return out
}

// Option names accepted on managed keys.
const (
	OptFrom              = "from"
	OptCommand           = "command"
	OptNoPortForwarding  = "no-port-forwarding"
	OptNoAgentForwarding = "no-agent-forwarding"
	OptNoX11Forwarding   = "no-X11-forwarding"
	OptNoPTY             = "no-pty"
)

var flagOptions = []string{OptNoPortForwarding, OptNoAgentForwarding, OptNoX11Forwarding, OptNoPTY}

// Limits of key options.
const (
	MaxOptions          = 16
	MaxOptionValueBytes = 1024
	MaxFromPatterns     = 64
	MaxKeyBlobBytes     = 16 << 10
)

var fromPatternRe = regexp.MustCompile(`^!?[A-Za-z0-9.:*?/_-]+$`)

func validateFrom(v string) error {
	if v == "" || len(v) > MaxOptionValueBytes {
		return errors.New("from= needs 1 to 1024 bytes")
	}
	pats := strings.Split(v, ",")
	if len(pats) > MaxFromPatterns {
		return fmt.Errorf("from= allows at most %d patterns", MaxFromPatterns)
	}
	for _, p := range pats {
		if !fromPatternRe.MatchString(p) {
			return fmt.Errorf("invalid from= pattern %q", p)
		}
		if strings.Contains(p, "/") {
			if _, _, err := net.ParseCIDR(strings.TrimPrefix(p, "!")); err != nil {
				return fmt.Errorf("invalid from= CIDR %q", p)
			}
		}
	}
	return nil
}

func validateCommandOpt(v string) error {
	if v == "" || len(v) > MaxOptionValueBytes {
		return errors.New("command= needs 1 to 1024 bytes")
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return errors.New(`command= must be printable ASCII without '"' and '\'`)
		}
	}
	return nil
}

// ValidateOptions checks key options ("name" or "name=value") against the
// allowlist and returns them rendered in authorized_keys syntax.
func ValidateOptions(opts []string, allowCommand bool) ([]string, error) {
	if len(opts) > MaxOptions {
		return nil, fmt.Errorf("at most %d options", MaxOptions)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(opts))
	for _, o := range opts {
		name, val, hasVal := strings.Cut(o, "=")
		if seen[name] {
			return nil, fmt.Errorf("duplicate option %q", name)
		}
		seen[name] = true
		switch {
		case slices.Contains(flagOptions, name):
			if hasVal {
				return nil, fmt.Errorf("option %q takes no value", name)
			}
			out = append(out, name)
		case name == OptFrom:
			if !hasVal {
				return nil, errors.New("option from needs a value")
			}
			if err := validateFrom(val); err != nil {
				return nil, err
			}
			out = append(out, `from="`+val+`"`)
		case name == OptCommand:
			if !allowCommand {
				return nil, errors.New("option command= is not allowed by the agent policy (accounts.allow_command_option)")
			}
			if !hasVal {
				return nil, errors.New("option command needs a value")
			}
			if err := validateCommandOpt(val); err != nil {
				return nil, err
			}
			out = append(out, `command="`+val+`"`)
		default:
			return nil, fmt.Errorf("option %q is not allowed", o)
		}
	}
	return out, nil
}

// ValidateKey checks one managed key against the configuration and returns
// its authorized_keys line and fingerprint.
func ValidateKey(k *agentv1.AuthorizedKey, cfg Config) (line, fingerprint string, err error) {
	if k == nil {
		return "", "", errors.New("empty key")
	}
	if !slices.Contains(cfg.AllowedKeyTypes, k.GetType()) {
		return "", "", fmt.Errorf("key type %q is not allowed", k.GetType())
	}
	if len(k.GetKey()) > MaxKeyBlobBytes*2 {
		return "", "", errors.New("key too large")
	}
	blob, err := base64.StdEncoding.DecodeString(k.GetKey())
	if err != nil {
		return "", "", errors.New("key is not valid base64")
	}
	pk, err := ssh.ParsePublicKey(blob)
	if err != nil {
		return "", "", fmt.Errorf("invalid public key: %w", err)
	}
	if pk.Type() != k.GetType() {
		return "", "", fmt.Errorf("key type %q does not match the key (%s)", k.GetType(), pk.Type())
	}
	if pk.Type() == KeyTypeRSA {
		cpk, ok := pk.(ssh.CryptoPublicKey)
		if !ok {
			return "", "", errors.New("cannot read RSA key size")
		}
		rk, ok := cpk.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || rk.N.BitLen() < cfg.MinRSABits {
			return "", "", fmt.Errorf("RSA key shorter than %d bits", cfg.MinRSABits)
		}
	}
	c := k.GetComment()
	if len(c) > MaxCommentBytes || !printable(c) || strings.TrimSpace(c) != c {
		return "", "", errors.New("key comment must be printable, without leading/trailing blanks, at most 256 bytes")
	}
	opts, err := ValidateOptions(k.GetOptions(), cfg.AllowCommandOption)
	if err != nil {
		return "", "", err
	}
	var b strings.Builder
	if len(opts) > 0 {
		b.WriteString(strings.Join(opts, ",") + " ")
	}
	b.WriteString(pk.Type() + " " + base64.StdEncoding.EncodeToString(pk.Marshal()))
	if c != "" {
		b.WriteString(" " + c)
	}
	line = b.String()
	// Round trip through the parser sshd-compatible code uses.
	rpk, rc, ropts, ok := parseKeyLine(line)
	if !ok || !bytes.Equal(rpk.Marshal(), pk.Marshal()) || rc != c || !slices.Equal(ropts, opts) {
		return "", "", errors.New("key line does not round-trip")
	}
	return line, ssh.FingerprintSHA256(pk), nil
}

// BuildManagedLines validates all keys (limits, duplicates) and returns the
// lines of the managed block.
func BuildManagedLines(keys []*agentv1.AuthorizedKey, cfg Config) ([]string, error) {
	if len(keys) > cfg.MaxKeys {
		return nil, fmt.Errorf("at most %d managed keys", cfg.MaxKeys)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(keys))
	for i, k := range keys {
		line, fp, err := ValidateKey(k, cfg)
		if err != nil {
			return nil, fmt.Errorf("key %d: %w", i, err)
		}
		if seen[fp] {
			return nil, fmt.Errorf("key %d: duplicate key %s", i, fp)
		}
		seen[fp] = true
		out = append(out, line)
	}
	return out, nil
}
