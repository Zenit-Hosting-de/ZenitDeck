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
	"sync"
	"syscall"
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

func TestRenewalTimeOverflowAndBounds(t *testing.T) {
	nb := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// 200-year lifetime overflows time.Duration*2.
	na200 := nb.AddDate(200, 0, 0)
	rt200 := RenewalTime(nb, na200)
	if !rt200.After(nb) || !rt200.Before(na200) {
		t.Fatalf("200y RenewalTime = %v, want between %v and %v", rt200, nb, na200)
	}
	if RenewalDue(nb, na200, nb.Add(time.Hour)) {
		t.Fatal("fresh 200y cert must not be due immediately")
	}
	if !RenewalDue(nb, na200, na200) {
		t.Fatal("expired 200y cert must be due")
	}

	// 1000-year lifetime saturates Sub to math.MaxInt64.
	na1000 := nb.AddDate(1000, 0, 0)
	rt1000 := RenewalTime(nb, na1000)
	if !rt1000.After(nb) || !rt1000.Before(na1000) {
		t.Fatalf("1000y RenewalTime = %v, want between %v and %v", rt1000, nb, na1000)
	}
	if RenewalDue(nb, na1000, nb.Add(50*365*24*time.Hour)) {
		t.Fatal("50y into 1000y cert must not be due")
	}

	// Exact nanosecond rounding matches 2*d/3.
	if got, want := RenewalTime(nb, nb.Add(5*time.Nanosecond)), nb.Add(3*time.Nanosecond); !got.Equal(want) {
		t.Fatalf("5ns RenewalTime = %v, want %v", got, want)
	}

	// Zero and inverted windows return notBefore.
	if got := RenewalTime(nb, nb); !got.Equal(nb) {
		t.Fatalf("zero window = %v, want %v", got, nb)
	}
	if got := RenewalTime(nb, nb.Add(-time.Hour)); !got.Equal(nb) {
		t.Fatalf("inverted window = %v, want %v", got, nb)
	}
	if !RenewalDue(nb, nb.Add(-time.Hour), nb) {
		t.Fatal("inverted window should be due at notBefore")
	}
}

func TestStoreSymlinkAndNonRegular(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ext, err := NewStore(outside)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ext.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, certPEM := selfSigned(t, key, false)
	if err := ext.SaveCertificate(certPEM); err != nil {
		t.Fatal(err)
	}
	if err := ext.SaveCABundle(certPEM); err != nil {
		t.Fatal(err)
	}
	pub := key.Public().(ed25519.PublicKey)
	if err := ext.SaveIdentity(Identity{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k1", PublicKey: pub}}}); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{KeyFile, CertFile, CAFile, IdentityFile} {
		if err := os.Symlink(filepath.Join(outside, name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if s.Enrolled() {
		t.Fatal("symlink identity.json must not count as enrolled")
	}
	if _, err := s.LoadKey(); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("LoadKey symlink err = %v", err)
	}
	if _, err := s.LoadCertificate(); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("LoadCertificate symlink err = %v", err)
	}
	if _, err := s.TLSCertificate(); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("TLSCertificate symlink err = %v", err)
	}
	if _, err := s.LoadCABundle(); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("LoadCABundle symlink err = %v", err)
	}
	if _, err := s.LoadIdentity(); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("LoadIdentity symlink err = %v", err)
	}

	// Replace identity.json with a directory and agent.key with a FIFO.
	_ = os.Remove(filepath.Join(dir, IdentityFile))
	if err := os.Mkdir(filepath.Join(dir, IdentityFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if s.Enrolled() {
		t.Fatal("directory identity.json must not count as enrolled")
	}
	if _, err := s.LoadIdentity(); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("LoadIdentity dir err = %v", err)
	}

	_ = os.Remove(filepath.Join(dir, KeyFile))
	if err := syscall.Mkfifo(filepath.Join(dir, KeyFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadKey(); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("LoadKey fifo err = %v", err)
	}
}

func TestStorePermissionsAndSizeLimits(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	key, err := s.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, certPEM := selfSigned(t, key, false)
	if err := s.SaveCertificate(certPEM); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCABundle(certPEM); err != nil {
		t.Fatal(err)
	}
	pub := key.Public().(ed25519.PublicKey)
	if err := s.SaveIdentity(Identity{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k1", PublicKey: pub}}}); err != nil {
		t.Fatal(err)
	}

	// Private key must reject group/world permissions.
	for _, perm := range []os.FileMode{0o640, 0o644, 0o660} {
		if err := os.Chmod(filepath.Join(dir, KeyFile), perm); err != nil {
			t.Fatal(err)
		}
		if _, err := s.LoadKey(); err == nil {
			t.Fatalf("LoadKey accepted mode %04o", perm)
		}
		if _, err := s.TLSCertificate(); err == nil {
			t.Fatalf("TLSCertificate accepted key mode %04o", perm)
		}
	}
	if err := os.Chmod(filepath.Join(dir, KeyFile), 0o600); err != nil {
		t.Fatal(err)
	}

	// Other store files allow 0644 but must reject group/world write bits.
	for _, tc := range []struct {
		file string
		load func() error
	}{
		{CertFile, func() error { _, err := s.LoadCertificate(); return err }},
		{CAFile, func() error { _, err := s.LoadCABundle(); return err }},
		{IdentityFile, func() error { _, err := s.LoadIdentity(); return err }},
	} {
		p := filepath.Join(dir, tc.file)
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := tc.load(); err != nil {
			t.Fatalf("%s 0644 failed: %v", tc.file, err)
		}
		for _, badPerm := range []os.FileMode{0o660, 0o664, 0o666} {
			if err := os.Chmod(p, badPerm); err != nil {
				t.Fatal(err)
			}
			if err := tc.load(); err == nil {
				t.Fatalf("%s accepted writable mode %04o", tc.file, badPerm)
			}
		}
	}

	// Size limits enforced on both Save and Load.
	oversized := make([]byte, maxIdentityFileBytes+1)
	if err := s.SaveCertificate(oversized); err == nil {
		t.Fatal("oversized certificate accepted")
	}
	if err := s.SaveCABundle(oversized); err == nil {
		t.Fatal("oversized CA bundle accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, KeyFile), oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadKey(); err == nil {
		t.Fatal("oversized key loaded")
	}
	if err := os.WriteFile(filepath.Join(dir, IdentityFile), oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadIdentity(); err == nil {
		t.Fatal("oversized identity loaded")
	}
	// SaveIdentity size limit.
	bigKeys := make([]SigningKey, 0, maxIdentityFileBytes/100)
	for i := 0; i < cap(bigKeys); i++ {
		bigKeys = append(bigKeys, SigningKey{KeyID: "key-" + string(rune('a'+i%26)), PublicKey: pub})
	}
	if err := s.SaveIdentity(Identity{AgentID: "a1", SigningKeys: bigKeys}); err == nil {
		t.Fatal("oversized identity saved")
	}
}

func TestStoreInvalidInputsAndNilSafety(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	_, certPEM := selfSigned(t, key, false)
	for _, badKey := range []ed25519.PrivateKey{nil, make(ed25519.PrivateKey, 32)} {
		if err := s.SaveKey(badKey); err == nil {
			t.Fatalf("SaveKey accepted len %d", len(badKey))
		}
		if _, err := CreateCSR(badKey, "host"); err == nil {
			t.Fatalf("CreateCSR accepted len %d", len(badKey))
		}
		if _, err := ParseClientCertificate(certPEM, badKey); err == nil {
			t.Fatalf("ParseClientCertificate accepted len %d", len(badKey))
		}
	}
	for _, cn := range []string{"bad\x00name", "bad\xffname"} {
		if _, err := CreateCSR(key, cn); err == nil {
			t.Fatalf("CreateCSR accepted commonName %q", cn)
		}
	}

	// Missing key with existing cert returns ErrNotEnrolled.
	if err := s.SaveKey(key); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCertificate(certPEM); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, KeyFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TLSCertificate(); !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("TLSCertificate missing key err = %v, want ErrNotEnrolled", err)
	}

	// PinnedPool skips nil certificates.
	ca, _ := selfSigned(t, key, true)
	if _, err := PinnedPool([]*x509.Certificate{nil, ca}, security.Fingerprint(ca.Raw)); err != nil {
		t.Fatalf("PinnedPool with nil entry failed: %v", err)
	}

	pub := key.Public().(ed25519.PublicKey)
	for _, id := range []Identity{
		{AgentID: ""},
		{AgentID: "bad\x00id"},
		{AgentID: "bad\xffid"},
		{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "", PublicKey: pub}}},
		{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k\x00", PublicKey: pub}}},
		{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k\xff", PublicKey: pub}}},
		{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k1", PublicKey: []byte{1}}}},
	} {
		if err := s.SaveIdentity(id); err == nil {
			t.Fatalf("SaveIdentity accepted %+v", id)
		}
	}
	// LoadIdentity validates signing keys too.
	if err := os.WriteFile(filepath.Join(dir, IdentityFile), []byte(`{"agent_id":"a1","signing_keys":[{"key_id":"k1","public_key":"AQ=="}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadIdentity(); err == nil {
		t.Fatal("LoadIdentity accepted invalid signing key")
	}

	// Proto() clones PublicKey slices.
	orig := Identity{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k1", PublicKey: append([]byte(nil), pub...)}}}
	pb := orig.Proto()
	pb[0].PublicKey[0] ^= 0xff
	if orig.SigningKeys[0].PublicKey[0] != pub[0] {
		t.Fatal("Proto() aliased PublicKey slice")
	}
}

func TestStoreConcurrentAccess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	key, err := s.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := key.Public().(ed25519.PublicKey)
	if err := s.SaveIdentity(Identity{AgentID: "a0", SigningKeys: []SigningKey{{KeyID: "k1", PublicKey: pub}}}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if id%2 == 0 {
					if err := s.SaveIdentity(Identity{AgentID: "a1", SigningKeys: []SigningKey{{KeyID: "k1", PublicKey: pub}}}); err != nil {
						errs <- err
						return
					}
				} else {
					got, err := s.LoadIdentity()
					if err != nil {
						errs <- err
						return
					}
					if got.AgentID != "a0" && got.AgentID != "a1" {
						errs <- errors.New("unexpected agent id: " + got.AgentID)
						return
					}
					if !s.Enrolled() {
						errs <- errors.New("Enrolled returned false during atomic replace")
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
