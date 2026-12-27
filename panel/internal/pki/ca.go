// Package pki implements the internal ZenitDeck certificate authority that issues
// client certificates to agents and server certificates to the agent gateway.
package pki

import (
	"bytes"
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

const (
	ouPrefix    = "zenitdeck-agent-"
	maxCSRBytes = 64 << 10
	maxDNSLen   = 253
	maxLabelLen = 63
	maxCNLen    = 64
)

var (
	serialOne         = big.NewInt(1)
	maxSerialMinusOne = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 127), serialOne)
)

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
	defer clear(priv)
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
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
		return nil, errors.New("marshal CA private key failed")
	}
	defer clear(keyDER)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	defer clear(keyPEM)
	return json.Marshal(stored{
		CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		KeyPEM:  string(keyPEM),
	})
}

// Load parses a CA produced by Generate.
func Load(data []byte) (*CA, error) {
	var s stored
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, errors.New("decode CA: invalid JSON")
	}
	certs, err := security.ParseCertificatesPEM([]byte(s.CertPEM))
	if err != nil {
		return nil, err
	}
	if len(certs) != 1 {
		return nil, fmt.Errorf("expected exactly 1 CA certificate, got %d", len(certs))
	}
	cert := certs[0]
	if err := checkEd25519PublicKey(cert.PublicKey, "CA"); err != nil {
		return nil, err
	}
	if !cert.BasicConstraintsValid || !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, errors.New("loaded certificate is not a valid CA certificate")
	}
	if cert.SerialNumber == nil || cert.SerialNumber.Sign() <= 0 {
		return nil, errors.New("CA certificate serial number must be positive")
	}
	if !cert.NotBefore.Before(cert.NotAfter) {
		return nil, errors.New("CA certificate validity bounds are invalid")
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return nil, errors.New("CA certificate self-signature is invalid")
	}
	pemBytes := []byte(s.KeyPEM)
	block, rest := pem.Decode(pemBytes)
	clear(pemBytes)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) > 0 {
		if block != nil {
			clear(block.Bytes)
		}
		return nil, errors.New("CA key missing or invalid PEM")
	}
	defer clear(block.Bytes)
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("parse CA private key: invalid PKCS#8 key")
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("CA key is not ed25519")
	}
	if len(priv) != ed25519.PrivateKeySize {
		clear(priv)
		return nil, errors.New("CA key has invalid ed25519 length")
	}
	if !SamePublicKey(cert.PublicKey, priv.Public()) {
		clear(priv)
		return nil, errors.New("CA private key does not match certificate public key")
	}
	return &CA{cert: cert, key: priv, now: time.Now}, nil
}

func (c *CA) ready() error {
	if c == nil || c.cert == nil || len(c.key) != ed25519.PrivateKeySize {
		return errors.New("CA is not initialized")
	}
	return nil
}

func (c *CA) validityBounds(validity time.Duration) (notBefore, notAfter time.Time, err error) {
	if validity <= 0 {
		return time.Time{}, time.Time{}, errors.New("certificate validity must be positive")
	}
	nowFn := c.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	if now.Before(c.cert.NotBefore) {
		return time.Time{}, time.Time{}, errors.New("CA certificate is not yet valid")
	}
	if !now.Before(c.cert.NotAfter) {
		return time.Time{}, time.Time{}, errors.New("CA certificate is expired")
	}
	notBefore = now.Add(-5 * time.Minute)
	if notBefore.Before(c.cert.NotBefore) {
		notBefore = c.cert.NotBefore
	}
	notAfter = now.Add(validity)
	if !notAfter.After(now) || !notAfter.After(notBefore) {
		return time.Time{}, time.Time{}, errors.New("certificate validity bounds are invalid")
	}
	if notAfter.After(c.cert.NotAfter) {
		return time.Time{}, time.Time{}, errors.New("certificate validity exceeds CA certificate expiry")
	}
	return notBefore, notAfter, nil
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
	if err := c.ready(); err != nil {
		return nil, err
	}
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
	if err := c.ready(); err != nil {
		return IssuedCert{}, err
	}
	if agentID == uuid.Nil {
		return IssuedCert{}, errors.New("agent id is required")
	}
	if kind != KindNode && kind != KindCluster {
		return IssuedCert{}, fmt.Errorf("invalid agent kind %q", kind)
	}
	csr, err := ParseCSR(csrPEM)
	if err != nil {
		return IssuedCert{}, err
	}
	if SamePublicKey(csr.PublicKey, c.cert.PublicKey) {
		return IssuedCert{}, errors.New("CSR public key must not match CA key")
	}
	notBefore, notAfter, err := c.validityBounds(validity)
	if err != nil {
		return IssuedCert{}, err
	}
	serial, err := randomSerial()
	if err != nil {
		return IssuedCert{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:         agentID.String(),
			OrganizationalUnit: []string{ouPrefix + kind},
			Organization:       []string{"ZenitDeck"},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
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
	if len(csrPEM) > maxCSRBytes {
		return nil, fmt.Errorf("CSR exceeds %d bytes", maxCSRBytes)
	}
	block, rest := pem.Decode(csrPEM)
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(bytes.TrimSpace(rest)) > 0 {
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
	return checkEd25519PublicKey(pub, "agent")
}

func checkEd25519PublicKey(pub crypto.PublicKey, role string) error {
	k, ok := pub.(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("unsupported %s key type %T (only ed25519)", role, pub)
	}
	if len(k) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid %s ed25519 public key length %d", role, len(k))
	}
	return nil
}

func validateServerHostnames(hostnames []string) (ips []net.IP, dnsNames []string, cn string, err error) {
	if len(hostnames) == 0 {
		return nil, nil, "", errors.New("at least one server hostname or IP is required")
	}
	seenDNS := make(map[string]bool, len(hostnames))
	for _, h := range hostnames {
		if h == "" || strings.TrimSpace(h) != h || len(h) > maxDNSLen {
			return nil, nil, "", fmt.Errorf("invalid server hostname %q", h)
		}
		if ip := net.ParseIP(h); ip != nil {
			dup := false
			for _, existing := range ips {
				if existing.Equal(ip) {
					dup = true
					break
				}
			}
			if !dup {
				ips = append(ips, ip)
			}
			if cn == "" && len(h) <= maxCNLen {
				cn = h
			}
			continue
		}
		if err := validateDNSName(h); err != nil {
			return nil, nil, "", fmt.Errorf("invalid server hostname %q: %w", h, err)
		}
		lower := strings.ToLower(h)
		if !seenDNS[lower] {
			seenDNS[lower] = true
			dnsNames = append(dnsNames, lower)
		}
		if cn == "" && len(lower) <= maxCNLen {
			cn = lower
		}
	}
	return ips, dnsNames, cn, nil
}

func validateDNSName(name string) error {
	if len(name) == 0 || len(name) > maxDNSLen {
		return errors.New("invalid length")
	}
	labels := strings.Split(name, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > maxLabelLen {
			return errors.New("invalid label length")
		}
		for i := 0; i < len(label); i++ {
			b := label[i]
			isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
			if i == 0 || i == len(label)-1 {
				if !isAlphaNum {
					return errors.New("invalid label character")
				}
			} else if !isAlphaNum && b != '-' {
				return errors.New("invalid label character")
			}
		}
	}
	return nil
}

// IssueServerCert issues a TLS server certificate for the given hostnames / IPs.
func (c *CA) IssueServerCert(hostnames []string, validity time.Duration) (tls.Certificate, error) {
	if err := c.ready(); err != nil {
		return tls.Certificate{}, err
	}
	ips, dnsNames, cn, err := validateServerHostnames(hostnames)
	if err != nil {
		return tls.Certificate{}, err
	}
	notBefore, notAfter, err := c.validityBounds(validity)
	if err != nil {
		return tls.Certificate{}, err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	ok := false
	defer func() {
		if !ok {
			clear(priv)
		}
	}()
	serial, err := randomSerial()
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"ZenitDeck"}},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		IPAddresses:           ips,
		DNSNames:              dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, pub, c.key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	ok = true
	return tls.Certificate{Certificate: [][]byte{der, c.cert.Raw}, PrivateKey: priv, Leaf: leaf}, nil
}

// AgentIdentity extracts agent id and kind from a verified client certificate.
func AgentIdentity(cert *x509.Certificate) (uuid.UUID, string, error) {
	if cert == nil {
		return uuid.Nil, "", errors.New("certificate is nil")
	}
	if cert.IsCA {
		return uuid.Nil, "", errors.New("CA certificate cannot be used as agent identity")
	}
	id, err := uuid.Parse(cert.Subject.CommonName)
	if err != nil || id == uuid.Nil || cert.Subject.CommonName != id.String() {
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("certificate CN is not an agent id: %w", err)
		}
		return uuid.Nil, "", errors.New("certificate CN is not a valid canonical agent id")
	}
	var found string
	for _, ou := range cert.Subject.OrganizationalUnit {
		kind, ok := strings.CutPrefix(ou, ouPrefix)
		if !ok {
			continue
		}
		if kind != KindNode && kind != KindCluster {
			return uuid.Nil, "", fmt.Errorf("certificate has invalid agent kind %q", kind)
		}
		if found != "" {
			return uuid.Nil, "", errors.New("certificate has multiple agent kinds")
		}
		found = kind
	}
	if found == "" {
		return uuid.Nil, "", errors.New("certificate has no agent kind")
	}
	return id, found, nil
}

// SerialString formats a certificate serial number.
func SerialString(n *big.Int) string {
	if n == nil {
		return ""
	}
	return n.Text(16)
}

func randomSerial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, maxSerialMinusOne)
	if err != nil {
		return nil, fmt.Errorf("generate certificate serial: %w", err)
	}
	return n.Add(n, serialOne), nil
}
