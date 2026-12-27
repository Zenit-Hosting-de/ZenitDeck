package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func mustKEK(t *testing.T) KEK {
	t.Helper()
	s, err := GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParseKEK(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSealOpen(t *testing.T) {
	k1, k2 := mustKEK(t), mustKEK(t)
	plain := []byte("secret")
	aad := []byte("aad")
	plainCopy := bytes.Clone(plain)
	aadCopy := bytes.Clone(aad)
	sealed, err := NewSealer(k1).Seal(plain, aad)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, plainCopy) || !bytes.Equal(aad, aadCopy) {
		t.Fatal("Seal mutated caller slices")
	}
	tampered := bytes.Clone(sealed)
	tampered[len(tampered)-1] ^= 1
	badVer := bytes.Clone(sealed)
	badVer[0] = 99

	tests := []struct {
		name    string
		sealer  *Sealer
		data    []byte
		aad     string
		wantErr bool
	}{
		{"same key", NewSealer(k1), sealed, "aad", false},
		{"rotated, old key still known", NewSealer(k2, k1), sealed, "aad", false},
		{"wrong key", NewSealer(k2), sealed, "aad", true},
		{"wrong aad", NewSealer(k1), sealed, "other", true},
		{"tampered", NewSealer(k1), tampered, "aad", true},
		{"bad version", NewSealer(k1), badVer, "aad", true},
		{"truncated", NewSealer(k1), sealed[:10], "aad", true},
		{"empty", NewSealer(k1), nil, "aad", true},
		{"nil sealer", nil, sealed, "aad", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pt, err := tt.sealer.Open(tt.data, []byte(tt.aad))
			if tt.wantErr {
				if !errors.Is(err, ErrDecrypt) {
					t.Fatalf("expected ErrDecrypt, got %v", err)
				}
				return
			}
			if err != nil || string(pt) != "secret" {
				t.Fatalf("got %q, %v", pt, err)
			}
		})
	}
}

func TestParseKEK(t *testing.T) {
	raw := make([]byte, keySize)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"std base64", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", false},
		{"std encoded with whitespace", "  " + base64.StdEncoding.EncodeToString(raw) + "\n", false},
		{"raw std base64", base64.RawStdEncoding.EncodeToString(raw), false},
		{"url base64", base64.URLEncoding.EncodeToString(raw), false},
		{"raw url base64", base64.RawURLEncoding.EncodeToString(raw), false},
		{"too short", "AAAA", true},
		{"31 bytes", base64.StdEncoding.EncodeToString(raw[:31]), true},
		{"33 bytes", base64.StdEncoding.EncodeToString(append(bytes.Clone(raw), 1)), true},
		{"empty", "", true},
		{"not base64", "!!!", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseKEK(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestNewKEKDoesNotMutateCallerSlice(t *testing.T) {
	raw := bytes.Repeat([]byte{0x42}, keySize)
	orig := bytes.Clone(raw)
	k, err := NewKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, orig) {
		t.Fatal("NewKEK mutated caller slice")
	}
	clear(raw)
	s := NewSealer(k)
	ct, err := s.Seal([]byte("hello"), []byte("ctx"))
	if err != nil {
		t.Fatal(err)
	}
	pt, err := s.Open(ct, []byte("ctx"))
	if err != nil || string(pt) != "hello" {
		t.Fatalf("got %q, %v", pt, err)
	}
}

func TestLoadKEK(t *testing.T) {
	kStr, err := GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "master.key")
	if err := os.WriteFile(keyFile, []byte(kStr+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bigFile := filepath.Join(dir, "big.key")
	if err := os.WriteFile(bigFile, bytes.Repeat([]byte("A"), maxKEKFileSize+1), 0o600); err != nil {
		t.Fatal(err)
	}

	kEnv, err := LoadKEK(kStr, "")
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	kFile, err := LoadKEK("", keyFile)
	if err != nil {
		t.Fatalf("file: %v", err)
	}
	if kEnv.ID() != kFile.ID() {
		t.Fatalf("key id mismatch: %s != %s", kEnv.ID(), kFile.ID())
	}
	if _, err := LoadKEK("invalid", keyFile); err == nil {
		t.Fatal("expected invalid env to fail instead of falling back to file")
	}
	if _, err := LoadKEK("", bigFile); err == nil {
		t.Fatal("expected oversized key file to fail")
	}
	if _, err := LoadKEK("", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("expected missing key file to fail")
	}
	if _, err := LoadKEK("", ""); err == nil {
		t.Fatal("expected missing key config to fail")
	}
}

func TestSealerEdgeCasesAndNonceUniqueness(t *testing.T) {
	k1, k2 := mustKEK(t), mustKEK(t)

	// Nil / zero-value sealer checks.
	var nilSealer *Sealer
	if _, err := nilSealer.Seal([]byte("x"), nil); err == nil {
		t.Fatal("expected nil sealer Seal to fail")
	}
	if _, err := NewSealer(KEK{}).Seal([]byte("x"), nil); err == nil {
		t.Fatal("expected zero KEK Seal to fail")
	}

	// Primary key must win on ID collision, and invalid old KEKs are ignored.
	colliding := KEK{id: k1.id, key: bytes.Clone(k2.key)}
	s := NewSealer(k1, colliding, KEK{})
	ct, err := s.Seal([]byte("msg"), []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := s.Open(ct, []byte("aad")); err != nil || string(pt) != "msg" {
		t.Fatalf("collision Open: %q, %v", pt, err)
	}

	// Unknown key ID with control characters must be quoted safely.
	evilID := "bad\nid\x00"
	evil := []byte{formatVersion, byte(len(evilID))}
	evil = append(evil, evilID...)
	evil = append(evil, make([]byte, 12)...)
	evil = binary.BigEndian.AppendUint16(evil, 0)
	evil = append(evil, make([]byte, 12)...)
	_, err = s.Open(evil, nil)
	if !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt, got %v", err)
	}
	if strings.ContainsAny(err.Error(), "\n\x00") {
		t.Fatalf("error contains raw control characters: %q", err.Error())
	}

	// Empty key ID must not match ignored zero KEK.
	emptyID := []byte{formatVersion, 0}
	emptyID = append(emptyID, make([]byte, 12)...)
	emptyID = binary.BigEndian.AppendUint16(emptyID, 0)
	emptyID = append(emptyID, make([]byte, 12)...)
	if _, err := s.Open(emptyID, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for empty key id, got %v", err)
	}

	// Wrapped DEK with wrong size must fail cleanly.
	wrapNonce, wrappedShort, err := gcmSeal(k1.key, []byte("short"), []byte("dek:"+k1.id))
	if err != nil {
		t.Fatal(err)
	}
	badDEK := make([]byte, 0, 64)
	badDEK = append(badDEK, formatVersion, byte(len(k1.id)))
	badDEK = append(badDEK, k1.id...)
	badDEK = append(badDEK, wrapNonce...)
	badDEK = binary.BigEndian.AppendUint16(badDEK, uint16(len(wrappedShort)))
	badDEK = append(badDEK, wrappedShort...)
	badDEK = append(badDEK, make([]byte, 12)...)
	badDEK = append(badDEK, make([]byte, 16)...)
	if _, err := s.Open(badDEK, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for short wrapped DEK, got %v", err)
	}

	// Nonce uniqueness across repeated Seal calls.
	wrapNonces := make(map[string]bool, 256)
	dataNonces := make(map[string]bool, 256)
	for range 256 {
		out, err := s.Seal([]byte("same"), []byte("same"))
		if err != nil {
			t.Fatal(err)
		}
		r := reader{b: out}
		_ = r.byte()
		_ = r.next(int(r.byte()))
		wn := string(r.next(12))
		_ = r.next(int(r.uint16()))
		dn := string(r.next(12))
		if r.err {
			t.Fatal("malformed ciphertext produced by Seal")
		}
		if wrapNonces[wn] {
			t.Fatal("duplicate wrap nonce detected")
		}
		if dataNonces[dn] {
			t.Fatal("duplicate data nonce detected")
		}
		wrapNonces[wn] = true
		dataNonces[dn] = true
	}

	// Concurrent Seal/Open under -race.
	rotated := NewSealer(k2, k1)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 32 {
				c, err := rotated.Seal([]byte("concurrent"), []byte("aad"))
				if err != nil {
					t.Errorf("Seal: %v", err)
					return
				}
				if pt, err := rotated.Open(c, []byte("aad")); err != nil || string(pt) != "concurrent" {
					t.Errorf("Open: %q, %v", pt, err)
					return
				}
				if pt, err := rotated.Open(ct, []byte("aad")); err != nil || string(pt) != "msg" {
					t.Errorf("Open old: %q, %v", pt, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
