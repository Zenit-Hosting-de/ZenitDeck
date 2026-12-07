// Package pki implements the internal ZenitDeck certificate authority that issues
// client certificates to agents and server certificates to the agent gateway.
package pki

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

// Agent kinds encoded in the certificate.
const (
	KindNode    = "node"
	KindCluster = "cluster"
)

const ouPrefix = "zenitdeck-agent-"

// CA is the internal certificate authority.
type CA struct {
	cert *x509.Certificate
	key  ed25519.PrivateKey
	now  func() time.Time
}

type stored struct {
	CertPEM string `json:"cert_pem"`
	KeyPEM  string `json:"key_pem"`
}

// Generate creates a new self-signed CA and returns its serialized form.
func Generate() ([]byte, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "ZenitDeck Internal CA", Organization: []string{"ZenitDeck"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return json.Marshal(stored{
		CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		KeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
	})
}

// Load parses a CA produced by Generate.
func Load(data []byte) (*CA, error) {
	var s stored
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("decode CA: %w", err)
	}
	certs, err := security.ParseCertificatesPEM([]byte(s.CertPEM))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode([]byte(s.KeyPEM))
	if block == nil {
		return nil, errors.New("CA key missing")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("CA key is not ed25519")
	}
	return &CA{cert: certs[0], key: priv, now: time.Now}, nil
}

// Certificate returns the CA certificate.
func (c *CA) Certificate() *x509.Certificate { return c.cert }

// CertPEM returns the PEM encoded CA certificate.
func (c *CA) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw})
}

// SignKeySet signs an action signing key set with the CA key. The key id is
// the CA fingerprint, which agents pin at enrollment: they verify the set with
// the public key of the pinned CA certificate (SECURITY.md 4.1/4.2).
func (c *CA) SignKeySet(set *agentv1.SigningKeySet) (*agentv1.SignedKeySet, error) {
	sk, err := security.SignKeySet(c.key, c.Fingerprint(), set)
	if err != nil {
		return nil, fmt.Errorf("sign key set with CA key: %w", err)
	}
	return sk, nil
}

// Fingerprint returns the pinning fingerprint agents are given.
func (c *CA) Fingerprint() string { return security.Fingerprint(c.cert.Raw) }

// Pool returns a cert pool containing only this CA.
func (c *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c.cert)
	return p
}

// IssuedCert describes a certificate issued to an agent.
type IssuedCert struct {
	PEM      []byte
	Serial   string
	NotAfter time.Time
}

// SignAgentCSR verifies the CSR's proof of possession and issues a client certificate
// for agentID. The subject requested in the CSR is ignored.
func (c *CA) SignAgentCSR(csrPEM []byte, agentID uuid.UUID, kind string, validity time.Duration) (IssuedCert, error) {
	if kind != KindNode && kind != KindCluster {
		return IssuedCert{}, fmt.Errorf("invalid agent kind %q", kind)
	}
	csr, err := ParseCSR(csrPEM)
	if err != nil {
		return IssuedCert{}, err
	}
	now := c.now()
	serial := randomSerial()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:         agentID.String(),
			OrganizationalUnit: []string{ouPrefix + kind},
			Organization:       []string{"ZenitDeck"},
		},
		NotBefore:   now.Add(-5 * time.Minute),
		NotAfter:    now.Add(validity),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, csr.PublicKey, c.key)
	if err != nil {
		return IssuedCert{}, err
	}
	return IssuedCert{
		PEM:      pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		Serial:   SerialString(serial),
		NotAfter: tmpl.NotAfter,
	}, nil
}

// ParseCSR decodes a PEM encoded agent CSR, verifies its proof of possession
// and checks that the key type is supported.
func ParseCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csrPEM)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("CSR is not PEM encoded")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("CSR signature: %w", err)
	}
	if err := checkPublicKey(csr.PublicKey); err != nil {
		return nil, err
	}
	return csr, nil
}

// SamePublicKey reports whether two agent public keys are equal.
func SamePublicKey(a, b crypto.PublicKey) bool {
	ak, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && ak.Equal(b)
}

func checkPublicKey(pub crypto.PublicKey) error {
	switch pub.(type) {
	case ed25519.PublicKey:
		return nil
	default:
		return fmt.Errorf("unsupported agent key type %T (only ed25519)", pub)
	}
}

// IssueServerCert issues a TLS server certificate for the given hostnames / IPs.
func (c *CA) IssueServerCert(hostnames []string, validity time.Duration) (tls.Certificate, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := c.now()
	tmpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: firstOr(hostnames, "zenitdeck-panel"), Organization: []string{"ZenitDeck"}},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hostnames {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, pub, c.key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der, c.cert.Raw}, PrivateKey: priv, Leaf: leaf}, nil
}

// AgentIdentity extracts agent id and kind from a verified client certificate.
func AgentIdentity(cert *x509.Certificate) (uuid.UUID, string, error) {
	id, err := uuid.Parse(cert.Subject.CommonName)
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("certificate CN is not an agent id: %w", err)
	}
	for _, ou := range cert.Subject.OrganizationalUnit {
		if kind, ok := strings.CutPrefix(ou, ouPrefix); ok && (kind == KindNode || kind == KindCluster) {
			return id, kind, nil
		}
	}
	return uuid.Nil, "", errors.New("certificate has no agent kind")
}

// SerialString formats a certificate serial number.
func SerialString(n *big.Int) string { return n.Text(16) }

func randomSerial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err)
	}
	return n
}

func firstOr(s []string, def string) string {
	if len(s) > 0 {
		return s[0]
	}
	return def
}
