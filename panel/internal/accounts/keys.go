package accounts

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// Limits of key material.
const (
	// MaxKeyLineBytes bounds one authorized_keys line (an RSA 16384 key is
	// about 2.8 KiB in base64).
	MaxKeyLineBytes = 16384
	// MaxCommentBytes bounds a key comment.
	MaxCommentBytes = 256
)

// PublicKey is a validated, normalized SSH public key.
type PublicKey struct {
	// Type is the key type ("ssh-ed25519").
	Type string
	// Base64 is the base64 wire encoding of the key.
	Base64 string
	// Comment is the sanitized comment (may be empty).
	Comment string
	// Fingerprint is the SHA256 fingerprint ("SHA256:...").
	Fingerprint string
	// Bits is the key size (256 for ed25519 and sk keys).
	Bits int
}

// Key returns "type base64" (stored in ssh_keys.public_key).
func (k PublicKey) Key() string { return k.Type + " " + k.Base64 }

// Line returns the authorized_keys line "type base64 [comment]".
func (k PublicKey) Line() string { return KeyLine(k.Key(), k.Comment) }

// KeyLine joins a "type base64" key and a comment.
func KeyLine(key, comment string) string {
	if comment == "" {
		return key
	}
	return key + " " + comment
}

// KeyPolicy is the part of Config used by ParsePublicKey.
type KeyPolicy struct {
	AllowedTypes []string
	MinRSABits   int
}

// KeyPolicy returns the key policy of the configuration.
func (c Config) KeyPolicy() KeyPolicy {
	return KeyPolicy{AllowedTypes: c.AllowedKeyTypes, MinRSABits: c.MinRSABits}
}

// Errors of ParsePublicKey.
var (
	ErrKeyEmpty       = errors.New("public key is empty")
	ErrKeyTooLong     = errors.New("public key line too long")
	ErrKeyMultiline   = errors.New("public key must be a single line")
	ErrKeyOptions     = errors.New("authorized_keys options are not allowed")
	ErrKeyType        = errors.New("key type not allowed")
	ErrKeyTooWeak     = errors.New("key too small")
	ErrKeyPrivate     = errors.New("this looks like a private key; only public keys are accepted")
	ErrKeyInvalid     = errors.New("not a valid SSH public key")
	ErrCommentInvalid = errors.New("comment must be printable text without control characters")
)

// ParsePublicKey validates one authorized_keys line without options
// ("type base64 [comment]") and returns the normalized key.
func ParsePublicKey(line string, p KeyPolicy) (PublicKey, error) {
	line = strings.TrimSpace(line)
	switch {
	case line == "":
		return PublicKey{}, ErrKeyEmpty
	case len(line) > MaxKeyLineBytes:
		return PublicKey{}, ErrKeyTooLong
	case strings.Contains(line, "PRIVATE KEY"):
		return PublicKey{}, ErrKeyPrivate
	case strings.ContainsAny(line, "\r\n\x00"):
		return PublicKey{}, ErrKeyMultiline
	case !utf8.ValidString(line):
		return PublicKey{}, ErrKeyInvalid
	}
	pub, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return PublicKey{}, ErrKeyInvalid
	}
	if len(options) > 0 {
		return PublicKey{}, ErrKeyOptions
	}
	if len(strings.TrimSpace(string(rest))) > 0 {
		return PublicKey{}, ErrKeyMultiline
	}
	// The declared type must match the encoded key (no "ssh-ed25519 <rsa blob>").
	if declared, _, _ := strings.Cut(line, " "); declared != pub.Type() {
		return PublicKey{}, ErrKeyInvalid
	}
	if !slices.Contains(p.AllowedTypes, pub.Type()) {
		return PublicKey{}, fmt.Errorf("%w: %s", ErrKeyType, truncate(pub.Type(), 64))
	}
	bits, err := keyBits(pub)
	if err != nil {
		return PublicKey{}, err
	}
	if pub.Type() == ssh.KeyAlgoRSA && bits < p.MinRSABits {
		return PublicKey{}, fmt.Errorf("%w: RSA keys need at least %d bits, got %d", ErrKeyTooWeak, p.MinRSABits, bits)
	}
	c, err := NormalizeComment(comment)
	if err != nil {
		return PublicKey{}, err
	}
	return PublicKey{
		Type:        pub.Type(),
		Base64:      base64.StdEncoding.EncodeToString(pub.Marshal()),
		Comment:     c,
		Fingerprint: ssh.FingerprintSHA256(pub),
		Bits:        bits,
	}, nil
}

func keyBits(pub ssh.PublicKey) (int, error) {
	switch pub.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256:
		return 256, nil
	}
	cpk, ok := pub.(ssh.CryptoPublicKey)
	if !ok {
		return 0, ErrKeyInvalid
	}
	switch k := cpk.CryptoPublicKey().(type) {
	case *rsa.PublicKey:
		return k.N.BitLen(), nil
	case *ecdsa.PublicKey:
		return k.Curve.Params().BitSize, nil
	}
	return 0, ErrKeyInvalid
}

// NormalizeComment trims a key comment, collapses whitespace runs and
// rejects control characters and overlong comments.
func NormalizeComment(c string) (string, error) {
	if !utf8.ValidString(c) {
		return "", ErrCommentInvalid
	}
	for _, r := range c {
		if r != ' ' && r != '\t' && !unicode.IsPrint(r) {
			return "", ErrCommentInvalid
		}
	}
	c = strings.Join(strings.Fields(c), " ")
	if len(c) > MaxCommentBytes {
		return "", fmt.Errorf("comment longer than %d bytes", MaxCommentBytes)
	}
	return c, nil
}

// FingerprintOfLine returns type, fingerprint and comment of an
// authorized_keys line as reported by an agent (options allowed, no policy
// applied). It is meant for displaying observed entries.
func FingerprintOfLine(line string) (typ, fingerprint, comment string, err error) {
	if len(line) > MaxKeyLineBytes {
		return "", "", "", ErrKeyTooLong
	}
	pub, c, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return "", "", "", ErrKeyInvalid
	}
	nc, cerr := NormalizeComment(c)
	if cerr != nil {
		nc = ""
	}
	return pub.Type(), ssh.FingerprintSHA256(pub), nc, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Do not cut a UTF-8 sequence.
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
