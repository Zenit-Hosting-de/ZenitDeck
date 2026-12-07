// Package identity holds the cluster agent's cryptographic identity: the
// Ed25519 private key (generated in the pod, never sent anywhere), the client
// certificate, the pinned CA bundle and the panel's signing keys. Persistence
// is done by package state (the agent's own Secret).
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Identity is everything the agent needs after registration.
type Identity struct {
	AgentID   string `json:"agent_id"`
	ClusterID string `json:"cluster_id"`
	// GatewayEndpoint (host:port) from the registration response.
	GatewayEndpoint string       `json:"gateway_endpoint"`
	SigningKeys     []SigningKey `json:"signing_keys"`
	// SigningKeysIssuedAt is the issued_at of the newest accepted key set
	// (rollback protection).
	SigningKeysIssuedAt time.Time `json:"signing_keys_issued_at,omitzero"`
}

// SigningKey is a panel signing public key (JSON: base64).
type SigningKey struct {
	KeyID     string `json:"key_id"`
	PublicKey []byte `json:"public_key"`
}

// Validate checks the identity for completeness.
func (id Identity) Validate() error {
	if id.AgentID == "" {
		return errors.New("identity without agent id")
	}
	if id.ClusterID == "" {
		return errors.New("identity without cluster id")
	}
	if id.GatewayEndpoint == "" {
		return errors.New("identity without gateway endpoint")
	}
	if len(id.SigningKeys) == 0 {
		return errors.New("identity without signing keys")
	}
	for _, k := range id.SigningKeys {
		if k.KeyID == "" || len(k.PublicKey) != ed25519.PublicKeySize {
			return fmt.Errorf("invalid signing key %q", k.KeyID)
		}
	}
	return nil
}

// SigningKeysFromProto converts protocol signing keys.
func SigningKeysFromProto(keys []*agentv1.SigningKey) []SigningKey {
	out := make([]SigningKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, SigningKey{KeyID: k.GetKeyId(), PublicKey: append([]byte(nil), k.GetPublicKey()...)})
	}
	return out
}

// Proto converts the signing keys to the protocol representation.
func (id Identity) Proto() []*agentv1.SigningKey {
	out := make([]*agentv1.SigningKey, 0, len(id.SigningKeys))
	for _, k := range id.SigningKeys {
		out = append(out, &agentv1.SigningKey{KeyId: k.KeyID, PublicKey: k.PublicKey})
	}
	return out
}

// NewKey generates a fresh Ed25519 private key.
func NewKey() (ed25519.PrivateKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	return priv, err
}

// EncodeKey returns key as PKCS#8 PEM.
func EncodeKey(key ed25519.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// DecodeKey parses a PKCS#8 PEM Ed25519 private key.
func DecodeKey(data []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New(`private key: no PEM "PRIVATE KEY" block`)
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

// CreateCSR returns a PEM PKCS#10 request for key. The panel sets the subject.
func CreateCSR(key ed25519.PrivateKey, commonName string) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: commonName},
	}, key)
	if err != nil {
		return nil, fmt.Errorf("create CSR: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// ParseClientCertificate parses the first certificate of certPEM and checks
// that it belongs to key.
func ParseClientCertificate(certPEM []byte, key ed25519.PrivateKey) (*x509.Certificate, error) {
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

// PinnedPool returns a pool of the certificates that match fingerprint.
func PinnedPool(certs []*x509.Certificate, fingerprint string) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	n := 0
	for _, c := range certs {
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

// Material is the complete persisted state: key, certificate, CA bundle and identity.
type Material struct {
	Key      ed25519.PrivateKey
	CertPEM  []byte
	CAPEM    []byte
	Identity Identity
}

// TLSCertificate returns the client certificate for mTLS.
func (m *Material) TLSCertificate() (tls.Certificate, error) {
	cert, err := ParseClientCertificate(m.CertPEM, m.Key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certs, err := security.ParseCertificatesPEM(m.CertPEM)
	if err != nil {
		return tls.Certificate{}, err
	}
	chain := make([][]byte, 0, len(certs))
	for _, c := range certs {
		chain = append(chain, c.Raw)
	}
	return tls.Certificate{Certificate: chain, PrivateKey: m.Key, Leaf: cert}, nil
}

// PinnedPool returns the pool of CA certificates matching fingerprint.
func (m *Material) PinnedPool(fingerprint string) (*x509.CertPool, error) {
	certs, err := security.ParseCertificatesPEM(m.CAPEM)
	if err != nil {
		return nil, fmt.Errorf("CA bundle: %w", err)
	}
	return PinnedPool(certs, fingerprint)
}

// RenewalDue reports whether a certificate should be renewed at now (2/3 of its lifetime).
func RenewalDue(notBefore, notAfter, now time.Time) bool {
	return !now.Before(notBefore.Add(notAfter.Sub(notBefore) * 2 / 3))
}
