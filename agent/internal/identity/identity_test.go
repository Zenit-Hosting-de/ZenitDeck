package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

func selfSigned(t *testing.T, key ed25519.PrivateKey, isCA bool) (*x509.Certificate, []byte) {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: isCA, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return c, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestStoreLifecycle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Enrolled() {
		t.Fatal("fresh store must not be enrolled")
	}
	if _, err := s.LoadIdentity(); !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("err = %v", err)
	}
	key, err := s.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v, want 0600", st.Mode().Perm())
	}
	loaded, err := s.LoadKey()
	if err != nil || !loaded.Equal(key) {
		t.Fatalf("load key: %v", err)
	}

	csrPEM, err := CreateCSR(key, "host")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(csrPEM)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		t.Fatalf("unexpected CSR PEM %q", csrPEM)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		t.Fatalf("invalid CSR: %v", err)
	}

	_, certPEM := selfSigned(t, key, false)
	if err := s.SaveCertificate(certPEM); err != nil {
		t.Fatal(err)
	}
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	_, foreignPEM := selfSigned(t, otherKey, false)
	if err := s.SaveCertificate(foreignPEM); err == nil {
		t.Fatal("certificate for a different key must be rejected")
	}
	if _, err := s.TLSCertificate(); err != nil {
		t.Fatal(err)
	}

	ca, caPEM := selfSigned(t, otherKey, true)
	if err := s.SaveCABundle(caPEM); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PinnedPool(security.Fingerprint(ca.Raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PinnedPool(security.Fingerprint([]byte("x"))); err == nil {
		t.Fatal("mismatching pin must fail")
	}

	pub := key.Public().(ed25519.PublicKey)
	id := Identity{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k1", PublicKey: pub}}}
	if err := s.SaveIdentity(id); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadIdentity()
	if err != nil || got.AgentID != "a1" || len(got.Proto()) != 1 {
		t.Fatalf("identity %+v err %v", got, err)
	}
	if !s.Enrolled() {
		t.Fatal("store should be enrolled")
	}
	if err := s.SaveIdentity(Identity{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k", PublicKey: []byte{1}}}}); err == nil {
		t.Fatal("invalid key length must be rejected")
	}
}

func TestRenewalDue(t *testing.T) {
	nb := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	na := nb.Add(90 * 24 * time.Hour)
	tests := []struct {
		name string
		now  time.Time
		want bool
	}{
		{"fresh", nb.Add(time.Hour), false},
		{"just before", nb.Add(60*24*time.Hour - time.Second), false},
		{"at two thirds", nb.Add(60 * 24 * time.Hour), true},
		{"expired", na.Add(time.Hour), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RenewalDue(nb, na, tt.now); got != tt.want {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}
