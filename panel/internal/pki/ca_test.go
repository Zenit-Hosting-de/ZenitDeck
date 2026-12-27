package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func newCA(t *testing.T) *CA {
	t.Helper()
	data, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := Load(data)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func csrFor(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func TestSignAgentCSR(t *testing.T) {
	ca := newCA(t)
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := uuid.New()

	tests := []struct {
		name    string
		csr     []byte
		kind    string
		wantErr bool
	}{
		{"ed25519 node", csrFor(t, edKey), KindNode, false},
		{"ed25519 cluster", csrFor(t, edKey), KindCluster, false},
		{"ecdsa rejected", csrFor(t, ecKey), KindNode, true},
		{"bad kind", csrFor(t, edKey), "admin", true},
		{"garbage", []byte("nope"), KindNode, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issued, err := ca.SignAgentCSR(tt.csr, id, tt.kind, time.Hour)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			block, _ := pem.Decode(issued.PEM)
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			if cert.IsCA || !cert.BasicConstraintsValid || cert.SerialNumber.Sign() <= 0 {
				t.Fatalf("unexpected cert constraints/serial: isCA=%v valid=%v serial=%v", cert.IsCA, cert.BasicConstraintsValid, cert.SerialNumber)
			}
			if _, err := cert.Verify(x509.VerifyOptions{Roots: ca.Pool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
				t.Fatalf("verify: %v", err)
			}
			gotID, gotKind, err := AgentIdentity(cert)
			if err != nil || gotID != id || gotKind != tt.kind {
				t.Fatalf("identity = %v %v %v", gotID, gotKind, err)
			}
			if issued.Serial != SerialString(cert.SerialNumber) {
				t.Fatal("serial mismatch")
			}
		})
	}
}

func TestIssueServerCert(t *testing.T) {
	ca := newCA(t)
	cert, err := ca.IssueServerCert([]string{"deck.example.org", "10.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"deck.example.org", "10.0.0.1"} {
		if _, err := cert.Leaf.Verify(x509.VerifyOptions{Roots: ca.Pool(), DNSName: host}); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
	}
	if cert.Leaf.IsCA || !cert.Leaf.BasicConstraintsValid || cert.Leaf.SerialNumber.Sign() <= 0 {
		t.Fatalf("unexpected server cert constraints/serial")
	}
}

func TestSerialPositivityAndUniqueness(t *testing.T) {
	seen := make(map[string]bool, 200)
	for range 200 {
		s, err := randomSerial()
		if err != nil {
			t.Fatal(err)
		}
		if s.Sign() <= 0 {
			t.Fatalf("serial must be positive, got %v", s)
		}
		if s.BitLen() > 127 {
			t.Fatalf("serial too wide: %d bits", s.BitLen())
		}
		hex := SerialString(s)
		if seen[hex] {
			t.Fatalf("duplicate serial %s", hex)
		}
		seen[hex] = true
	}
	if SerialString(nil) != "" {
		t.Fatal("expected empty string for nil serial")
	}
}

func TestLoadValidationAndNoKeyLeakage(t *testing.T) {
	data, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	orig := bytes.Clone(data)
	ca, err := Load(data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, orig) {
		t.Fatal("Load mutated caller slice")
	}

	var s stored
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}

	makeSelfSigned := func(tmpl *x509.Certificate) []byte {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
		if err != nil {
			t.Fatal(err)
		}
		kder, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(stored{
			CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
			KeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})),
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	now := time.Now().UTC()
	otherData, _ := Generate()
	var other stored
	_ = json.Unmarshal(otherData, &other)

	badKeyMarker := "SUPERSECRETKEYMATERIAL"
	badJSON := []byte(`{"cert_pem":"x","key_pem":"` + badKeyMarker + `"` + "!!!")
	if _, err := Load(badJSON); err == nil || strings.Contains(err.Error(), badKeyMarker) {
		t.Fatalf("bad JSON error leaked or missing: %v", err)
	}

	badPKCS8, _ := json.Marshal(stored{
		CertPEM: s.CertPEM,
		KeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte(badKeyMarker)})),
	})
	if _, err := Load(badPKCS8); err == nil || strings.Contains(err.Error(), badKeyMarker) {
		t.Fatalf("bad PKCS#8 error leaked or missing: %v", err)
	}

	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecDER, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	ecStored, _ := json.Marshal(stored{
		CertPEM: s.CertPEM,
		KeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER})),
	})

	mismatch, _ := json.Marshal(stored{CertPEM: s.CertPEM, KeyPEM: other.KeyPEM})
	doubleCert, _ := json.Marshal(stored{CertPEM: s.CertPEM + "\n" + other.CertPEM, KeyPEM: s.KeyPEM})
	trailingKey, _ := json.Marshal(stored{CertPEM: s.CertPEM, KeyPEM: s.KeyPEM + "\nextra"})
	wrongType, _ := json.Marshal(stored{CertPEM: s.CertPEM, KeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("abc")}))})

	nonCA := makeSelfSigned(&x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	})
	zeroSerial := makeSelfSigned(&x509.Certificate{
		SerialNumber:          big.NewInt(0),
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	})
	invertedTime := makeSelfSigned(&x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             now.Add(time.Hour),
		NotAfter:              now.Add(-time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	})
	noCertSign := makeSelfSigned(&x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	})

	for name, tc := range map[string][]byte{
		"non-CA cert":       nonCA,
		"zero serial":       zeroSerial,
		"inverted validity": invertedTime,
		"missing certSign":  noCertSign,
		"ecdsa key":         ecStored,
		"mismatched key":    mismatch,
		"multiple certs":    doubleCert,
		"trailing key data": trailingKey,
		"wrong PEM type":    wrongType,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(tc); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
	if ca.cert.SerialNumber.Sign() <= 0 {
		t.Fatal("generated CA serial must be positive")
	}
}

func TestSignAgentCSRAndValidityBounds(t *testing.T) {
	ca := newCA(t)
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	csr := csrFor(t, edKey)
	id := uuid.New()

	// CSR reusing the CA's own key must be rejected.
	caCSR := csrFor(t, ca.key)
	if _, err := ca.SignAgentCSR(caCSR, id, KindNode, time.Hour); err == nil {
		t.Fatal("expected CA key reuse to be rejected")
	}
	// Nil agent ID rejected.
	if _, err := ca.SignAgentCSR(csr, uuid.Nil, KindNode, time.Hour); err == nil {
		t.Fatal("expected nil agent ID to be rejected")
	}
	// Invalid validity bounds rejected.
	for _, d := range []time.Duration{0, -time.Minute, 20 * 365 * 24 * time.Hour} {
		if _, err := ca.SignAgentCSR(csr, id, KindNode, d); err == nil {
			t.Fatalf("expected validity %s to be rejected", d)
		}
	}
	// Trailing junk and private key PEM rejected without leaking content.
	if _, err := ParseCSR(append(bytes.Clone(csr), []byte("junk")...)); err == nil {
		t.Fatal("expected trailing PEM junk to be rejected")
	}
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("TOPSECRET")})
	if _, err := ParseCSR(privPEM); err == nil || strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("private key PEM error: %v", err)
	}
	if _, err := ParseCSR(bytes.Repeat([]byte("A"), maxCSRBytes+1)); err == nil {
		t.Fatal("expected oversized CSR to be rejected")
	}

	// Expired CA and not-yet-valid CA cannot sign.
	expiredCA := &CA{cert: ca.cert, key: ca.key, now: func() time.Time { return ca.cert.NotAfter.Add(time.Minute) }}
	if _, err := expiredCA.SignAgentCSR(csr, id, KindNode, time.Hour); err == nil {
		t.Fatal("expected expired CA to reject signing")
	}
	futureCA := &CA{cert: ca.cert, key: ca.key, now: func() time.Time { return ca.cert.NotBefore.Add(-time.Minute) }}
	if _, err := futureCA.SignAgentCSR(csr, id, KindNode, time.Hour); err == nil {
		t.Fatal("expected not-yet-valid CA to reject signing")
	}
	// Issuing right at CA NotBefore clamps leaf NotBefore to CA NotBefore.
	edgeCA := &CA{cert: ca.cert, key: ca.key, now: func() time.Time { return ca.cert.NotBefore }}
	issued, err := edgeCA.SignAgentCSR(csr, id, KindNode, time.Hour)
	if err != nil {
		t.Fatalf("edge signing failed: %v", err)
	}
	blk, _ := pem.Decode(issued.PEM)
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if leaf.NotBefore.Before(ca.cert.NotBefore) {
		t.Fatalf("leaf NotBefore %s precedes CA NotBefore %s", leaf.NotBefore, ca.cert.NotBefore)
	}

	// Nil CA checks.
	var nilCA *CA
	if _, err := nilCA.SignAgentCSR(csr, id, KindNode, time.Hour); err == nil {
		t.Fatal("expected nil CA error")
	}
	if _, err := nilCA.IssueServerCert([]string{"example.org"}, time.Hour); err == nil {
		t.Fatal("expected nil CA error")
	}
}

func TestIssueServerCertValidation(t *testing.T) {
	ca := newCA(t)

	badHostLists := [][]string{
		nil,
		{},
		{""},
		{" deck.example.org "},
		{"*.example.org"},
		{"https://deck.example.org"},
		{"deck.example.org:443"},
		{"deck.example.org/path"},
		{"bad..example.org"},
		{"-bad.example.org"},
		{"bad-.example.org"},
		{"deck.example.org."},
		{"[::1]"},
		{"bad\nname"},
		{strings.Repeat("a", 64) + ".example.org"},
		{strings.Repeat("a.", 127) + "org"},
	}
	for _, hosts := range badHostLists {
		if _, err := ca.IssueServerCert(hosts, time.Hour); err == nil {
			t.Fatalf("expected invalid hostnames %q to be rejected", hosts)
		}
	}
	for _, d := range []time.Duration{0, -time.Hour, 20 * 365 * 24 * time.Hour} {
		if _, err := ca.IssueServerCert([]string{"deck.example.org"}, d); err == nil {
			t.Fatalf("expected validity %s to be rejected", d)
		}
	}

	// Normalization and deduplication.
	cert, err := ca.IssueServerCert([]string{"Deck.Example.ORG", "deck.example.org", "10.0.0.1", "10.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(cert.Leaf.DNSNames) != 1 || cert.Leaf.DNSNames[0] != "deck.example.org" {
		t.Fatalf("DNSNames = %v", cert.Leaf.DNSNames)
	}
	if len(cert.Leaf.IPAddresses) != 1 {
		t.Fatalf("IPAddresses = %v", cert.Leaf.IPAddresses)
	}

	// Valid DNS name longer than 64 bytes omits CN while keeping full SAN.
	longHost := strings.Repeat("a", 40) + "." + strings.Repeat("b", 40) + ".example.org"
	longCert, err := ca.IssueServerCert([]string{longHost}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if longCert.Leaf.Subject.CommonName != "" {
		t.Fatalf("expected empty CN for >64 byte host, got %q", longCert.Leaf.Subject.CommonName)
	}
	if err := longCert.Leaf.VerifyHostname(longHost); err != nil {
		t.Fatalf("VerifyHostname: %v", err)
	}
}

func TestAgentIdentityValidation(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name string
		cert *x509.Certificate
		ok   bool
	}{
		{"nil cert", nil, false},
		{"valid node", &x509.Certificate{Subject: pkix.Name{CommonName: id.String(), OrganizationalUnit: []string{ouPrefix + KindNode}}}, true},
		{"CA rejected", &x509.Certificate{IsCA: true, Subject: pkix.Name{CommonName: id.String(), OrganizationalUnit: []string{ouPrefix + KindNode}}}, false},
		{"nil uuid", &x509.Certificate{Subject: pkix.Name{CommonName: uuid.Nil.String(), OrganizationalUnit: []string{ouPrefix + KindNode}}}, false},
		{"uppercase uuid", &x509.Certificate{Subject: pkix.Name{CommonName: strings.ToUpper(id.String()), OrganizationalUnit: []string{ouPrefix + KindNode}}}, false},
		{"unknown kind", &x509.Certificate{Subject: pkix.Name{CommonName: id.String(), OrganizationalUnit: []string{ouPrefix + "admin"}}}, false},
		{"multiple kinds", &x509.Certificate{Subject: pkix.Name{CommonName: id.String(), OrganizationalUnit: []string{ouPrefix + KindNode, ouPrefix + KindCluster}}}, false},
		{"duplicate kind", &x509.Certificate{Subject: pkix.Name{CommonName: id.String(), OrganizationalUnit: []string{ouPrefix + KindNode, ouPrefix + KindNode}}}, false},
		{"valid plus invalid kind", &x509.Certificate{Subject: pkix.Name{CommonName: id.String(), OrganizationalUnit: []string{ouPrefix + KindNode, ouPrefix + "other"}}}, false},
		{"missing kind", &x509.Certificate{Subject: pkix.Name{CommonName: id.String()}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := AgentIdentity(tt.cert)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}
