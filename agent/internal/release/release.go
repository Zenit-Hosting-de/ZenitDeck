// Package release verifies release artifacts (agent binaries, install.sh,
// SHA256SUMS) against the release public key embedded in the agent binary.
//
// Signatures are raw 64 byte Ed25519 signatures (pure Ed25519, RFC 8032) over
// the complete file content. They can be verified with OpenSSL:
//
//	openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in FILE -sigfile FILE.sig
//
// The release private key is never stored in the panel (docs/SECURITY.md
// 4.10), so a compromised panel cannot distribute manipulated agent binaries.
// The key committed in release.pub is a development key; CI replaces it with
// the production public key before building releases (see agent/README.md).
package release

import (
	"crypto/ed25519"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
)

// SignatureSuffix is appended to a file name to form its signature file name.
const SignatureSuffix = ".sig"

//go:embed release.pub
var embeddedPublicKey []byte

// ErrBadSignature is returned when a signature does not verify.
var ErrBadSignature = errors.New("release signature invalid")

// PublicKey returns the embedded release public key.
func PublicKey() (ed25519.PublicKey, error) {
	return ParsePublicKeyPEM(embeddedPublicKey)
}

// ParsePublicKeyPEM parses a PEM "PUBLIC KEY" (PKIX) Ed25519 public key.
func ParsePublicKeyPEM(data []byte) (ed25519.PublicKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New(`no PEM "PUBLIC KEY" block`)
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("release key has type %T, want ed25519", k)
	}
	return pub, nil
}

// MarshalPublicKeyPEM encodes pub as PEM "PUBLIC KEY" (PKIX), the format
// expected by OpenSSL and the embedded release.pub.
func MarshalPublicKeyPEM(pub ed25519.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// EncodePrivateKey encodes the 32 byte seed of priv as standard base64; this
// is the format of the ZENITDECK_RELEASE_KEY secret.
func EncodePrivateKey(priv ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(priv.Seed())
}

// ParsePrivateKey decodes a base64 encoded 32 byte Ed25519 seed. Surrounding
// whitespace is ignored.
func ParsePrivateKey(s string) (ed25519.PrivateKey, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("decode release key: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("release key seed has %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// Verify checks sig over data.
func Verify(pub ed25519.PublicKey, data, sig []byte) error {
	if len(pub) != ed25519.PublicKeySize {
		return errors.New("invalid release public key")
	}
	if len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("%w: signature has %d bytes, want %d", ErrBadSignature, len(sig), ed25519.SignatureSize)
	}
	if !ed25519.Verify(pub, data, sig) {
		return ErrBadSignature
	}
	return nil
}

// VerifyFile checks the raw signature in sigPath over the content of file.
func VerifyFile(file, sigPath string, pub ed25519.PublicKey) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		return err
	}
	if err := Verify(pub, data, sig); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

// SignFile signs the content of file and writes the raw signature to
// file + SignatureSuffix. It returns the signature path.
func SignFile(priv ed25519.PrivateKey, file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	sigPath := file + SignatureSuffix
	if err := fsutil.WriteFileAtomic(sigPath, ed25519.Sign(priv, data), 0o644); err != nil {
		return "", err
	}
	return sigPath, nil
}
