// Package identity manages the agent's cryptographic identity in the state
// directory: the Ed25519 private key (never leaves the host), the client
// certificate issued by the panel, the pinned CA bundle and identity.json with
// the agent ID and the panel's action signing keys.
//
// All files are written atomically. The private key is stored with mode 0600.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// maxIdentityFileBytes bounds files read from or written to the identity store.
const maxIdentityFileBytes = 1 << 20

// File names inside the state directory.
const (
	KeyFile      = "agent.key"
	CertFile     = "agent.crt"
	CAFile       = "ca.pem"
	IdentityFile = "identity.json"
)

// ErrNotEnrolled is returned when the state directory holds no identity.
var ErrNotEnrolled = errors.New("agent is not enrolled")

// Store provides access to the identity files in a state directory.
type Store struct {
	Dir string
}

// NewStore returns a store rooted at dir. The directory is created with mode
// 0700 if it does not exist.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	return &Store{Dir: dir}, nil
}

func (s *Store) path(name string) string { return filepath.Join(s.Dir, name) }

// Identity is the content of identity.json.
type Identity struct {
	AgentID     string       `json:"agent_id"`
	SigningKeys []SigningKey `json:"signing_keys"`
	// SigningKeysIssuedAt is the issued_at of the newest signed key set the
	// agent accepted. Older sets are rejected (rollback protection). Zero for
	// the keys received at enrollment.
	SigningKeysIssuedAt time.Time `json:"signing_keys_issued_at,omitzero"`
}

// SigningKey is a panel action signing public key. JSON encodes PublicKey as base64.
type SigningKey struct {
	KeyID     string `json:"key_id"`
	PublicKey []byte `json:"public_key"`
}

// SigningKeysFromProto converts protocol signing keys.
func SigningKeysFromProto(keys []*agentv1.SigningKey) []SigningKey {
	out := make([]SigningKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, SigningKey{KeyID: k.GetKeyId(), PublicKey: append([]byte(nil), k.GetPublicKey()...)})
	}
	return out
}

// Proto converts the signing keys to their protocol representation.
func (id Identity) Proto() []*agentv1.SigningKey {
	out := make([]*agentv1.SigningKey, 0, len(id.SigningKeys))
	for _, k := range id.SigningKeys {
		out = append(out, &agentv1.SigningKey{KeyId: k.KeyID, PublicKey: append([]byte(nil), k.PublicKey...)})
	}
	return out
}

// Enrolled reports whether an identity exists in the store.
func (s *Store) Enrolled() bool {
	fi, err := os.Lstat(s.path(IdentityFile))
	return err == nil && fi.Mode().IsRegular()
}

// NewKey generates a fresh Ed25519 private key (not yet stored).
func NewKey() (ed25519.PrivateKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	return priv, err
}

// GenerateKey creates a fresh Ed25519 key and stores it, replacing any existing key.
func (s *Store) GenerateKey() (ed25519.PrivateKey, error) {
	priv, err := NewKey()
	if err != nil {
		return nil, err
	}
	if err := s.SaveKey(priv); err != nil {
		return nil, err
	}
	return priv, nil
}

// SaveKey stores key as PKCS#8 PEM with mode 0600.
func (s *Store) SaveKey(key ed25519.PrivateKey) error {
	if len(key) != ed25519.PrivateKeySize {
		return errors.New("private key: invalid ed25519 private key length")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	data := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := fsutil.WriteFileAtomic(s.path(KeyFile), data, 0o600); err != nil {
		return fmt.Errorf("write private key: %w", err)
	}
	return nil
}

// LoadKey reads the private key.
func (s *Store) LoadKey() (ed25519.PrivateKey, error) {
	data, err := readRegularFile(s.path(KeyFile), maxIdentityFileBytes, 0o077)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotEnrolled
	}
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("private key: no PEM \"PRIVATE KEY\" block")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("private key: %w", err)
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key: unexpected type %T", k)
	}
	return priv, nil
}

// CreateCSR returns a PEM encoded PKCS#10 certificate signing request
// ("CERTIFICATE REQUEST") for key. The panel sets the final subject itself;
// commonName is informational.
func CreateCSR(key ed25519.PrivateKey, commonName string) ([]byte, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("create CSR: invalid ed25519 private key length")
	}
	if !utf8.ValidString(commonName) || strings.ContainsRune(commonName, 0) {
		return nil, errors.New("create CSR: invalid common name")
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: commonName},
	}, key)
	if err != nil {
		return nil, fmt.Errorf("create CSR: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// SaveCertificate validates and stores the client certificate. The certificate
// must belong to the stored private key.
func (s *Store) SaveCertificate(certPEM []byte) error {
	if len(certPEM) > maxIdentityFileBytes {
		return fmt.Errorf("certificate exceeds maximum size (%d bytes)", maxIdentityFileBytes)
	}
	key, err := s.LoadKey()
	if err != nil {
		return err
	}
	if _, err := ParseClientCertificate(certPEM, key); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.path(CertFile), certPEM, 0o644)
}

// ParseClientCertificate parses the first certificate in certPEM and checks
// that its public key matches key.
func ParseClientCertificate(certPEM []byte, key ed25519.PrivateKey) (*x509.Certificate, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("certificate: invalid ed25519 private key length")
	}
	certs, err := security.ParseCertificatesPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("certificate: %w", err)
	}
	pub, ok := certs[0].PublicKey.(ed25519.PublicKey)
	if !ok || !pub.Equal(key.Public()) {
		return nil, errors.New("certificate does not match the agent key")
	}
	return certs[0], nil
}

// LoadCertificate returns the stored client certificate.
func (s *Store) LoadCertificate() (*x509.Certificate, error) {
	data, err := readRegularFile(s.path(CertFile), maxIdentityFileBytes, 0o022)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotEnrolled
	}
	if err != nil {
		return nil, err
	}
	certs, err := security.ParseCertificatesPEM(data)
	if err != nil {
		return nil, err
	}
	return certs[0], nil
}

// TLSCertificate returns key and certificate as a tls.Certificate for mTLS.
func (s *Store) TLSCertificate() (tls.Certificate, error) {
	certPEM, err := readRegularFile(s.path(CertFile), maxIdentityFileBytes, 0o022)
	if errors.Is(err, os.ErrNotExist) {
		return tls.Certificate{}, ErrNotEnrolled
	}
	if err != nil {
		return tls.Certificate{}, err
	}
	keyPEM, err := readRegularFile(s.path(KeyFile), maxIdentityFileBytes, 0o077)
	if errors.Is(err, os.ErrNotExist) {
		return tls.Certificate{}, ErrNotEnrolled
	}
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

// SaveCABundle stores the CA bundle (PEM). It must contain at least one certificate.
func (s *Store) SaveCABundle(bundlePEM []byte) error {
	if len(bundlePEM) > maxIdentityFileBytes {
		return fmt.Errorf("CA bundle exceeds maximum size (%d bytes)", maxIdentityFileBytes)
	}
	if _, err := security.ParseCertificatesPEM(bundlePEM); err != nil {
		return fmt.Errorf("CA bundle: %w", err)
	}
	return fsutil.WriteFileAtomic(s.path(CAFile), bundlePEM, 0o644)
}

// LoadCABundle returns the certificates of the stored CA bundle.
func (s *Store) LoadCABundle() ([]*x509.Certificate, error) {
	data, err := readRegularFile(s.path(CAFile), maxIdentityFileBytes, 0o022)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotEnrolled
	}
	if err != nil {
		return nil, err
	}
	return security.ParseCertificatesPEM(data)
}

// PinnedPool returns a pool containing only the certificates of the stored CA
// bundle that match the pinned fingerprint. It fails if none matches.
func (s *Store) PinnedPool(fingerprint string) (*x509.CertPool, error) {
	certs, err := s.LoadCABundle()
	if err != nil {
		return nil, err
	}
	return PinnedPool(certs, fingerprint)
}

// PinnedPool returns a pool of the certificates matching fingerprint.
func PinnedPool(certs []*x509.Certificate, fingerprint string) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	n := 0
	for _, c := range certs {
		if c == nil {
			continue
		}
		if security.FingerprintMatches(c.Raw, fingerprint) {
			pool.AddCert(c)
			n++
		}
	}
	if n == 0 {
		return nil, fmt.Errorf("no certificate in CA bundle matches pinned fingerprint %s", fingerprint)
	}
	return pool, nil
}

// SaveIdentity writes identity.json (0600).
func (s *Store) SaveIdentity(id Identity) error {
	if err := validateIdentity(id); err != nil {
		return err
	}
	data, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > maxIdentityFileBytes {
		return fmt.Errorf("identity exceeds maximum size (%d bytes)", maxIdentityFileBytes)
	}
	return fsutil.WriteFileAtomic(s.path(IdentityFile), data, 0o600)
}

// LoadIdentity reads identity.json.
func (s *Store) LoadIdentity() (Identity, error) {
	data, err := readRegularFile(s.path(IdentityFile), maxIdentityFileBytes, 0o022)
	if errors.Is(err, os.ErrNotExist) {
		return Identity{}, ErrNotEnrolled
	}
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	if err := json.Unmarshal(data, &id); err != nil {
		return Identity{}, fmt.Errorf("parse identity: %w", err)
	}
	if err := validateIdentity(id); err != nil {
		return Identity{}, err
	}
	return id, nil
}

func validateIdentity(id Identity) error {
	if id.AgentID == "" {
		return errors.New("identity without agent id")
	}
	if !utf8.ValidString(id.AgentID) || strings.ContainsRune(id.AgentID, 0) {
		return errors.New("identity has invalid agent id")
	}
	for _, k := range id.SigningKeys {
		if k.KeyID == "" || !utf8.ValidString(k.KeyID) || strings.ContainsRune(k.KeyID, 0) || len(k.PublicKey) != ed25519.PublicKeySize {
			return fmt.Errorf("invalid signing key %q", k.KeyID)
		}
	}
	return nil
}

func readRegularFile(path string, maxBytes int64, forbidPerm os.FileMode) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0) //nolint:gosec // G304: path is a fixed file name inside the store directory
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if forbidPerm != 0 && fi.Mode().Perm()&forbidPerm != 0 {
		return nil, fmt.Errorf("%s has overly permissive mode %04o", path, fi.Mode().Perm())
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", path, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", path, maxBytes)
	}
	return data, nil
}

// RenewalDue reports whether a certificate valid from notBefore to notAfter
// should be renewed at time now (after two thirds of its lifetime).
func RenewalDue(notBefore, notAfter, now time.Time) bool {
	return !now.Before(RenewalTime(notBefore, notAfter))
}

// RenewalTime returns the point in time at two thirds of the certificate lifetime.
func RenewalTime(notBefore, notAfter time.Time) time.Time {
	d := notAfter.Sub(notBefore)
	if d <= 0 {
		return notBefore
	}
	q, r := d/3, d%3
	return notBefore.Add(q*2 + (r*2)/3)
}
