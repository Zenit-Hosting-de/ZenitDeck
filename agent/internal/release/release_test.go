package release

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestEmbeddedPublicKey(t *testing.T) {
	pub, err := PublicKey()
	if err != nil {
		t.Fatalf("embedded release.pub invalid: %v", err)
	}
	if len(pub) != ed25519.PublicKeySize {
		t.Fatalf("len %d", len(pub))
	}
}

func TestKeyEncoding(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"round trip", EncodePrivateKey(priv), false},
		{"with newline", EncodePrivateKey(priv) + "\n", false},
		{"not base64", "!!!", true},
		{"wrong length", "AAAA", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePrivateKey(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err == nil && !got.Equal(priv) {
				t.Fatal("key mismatch")
			}
		})
	}
	pemData, err := MarshalPublicKeyPEM(priv.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKeyPEM(pemData)
	if err != nil || !pub.Equal(priv.Public()) {
		t.Fatalf("public key round trip: %v", err)
	}
	if _, err := ParsePublicKeyPEM([]byte("garbage")); err == nil {
		t.Fatal("expected error")
	}
}

func TestSignVerifyFile(t *testing.T) {
	dir := t.TempDir()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	file := filepath.Join(dir, "zenitdeck-agent-linux-amd64")
	if err := os.WriteFile(file, []byte("binary content\x00\x01"), 0o755); err != nil {
		t.Fatal(err)
	}
	sigPath, err := SignFile(priv, file)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := os.ReadFile(sigPath)
	if len(sig) != ed25519.SignatureSize {
		t.Fatalf("signature has %d bytes", len(sig))
	}

	tampered := filepath.Join(dir, "tampered")
	_ = os.WriteFile(tampered, []byte("binary content\x00\x02"), 0o644)
	shortSig := filepath.Join(dir, "short.sig")
	_ = os.WriteFile(shortSig, sig[:10], 0o644)

	tests := []struct {
		name    string
		file    string
		sig     string
		pub     ed25519.PublicKey
		wantErr error
	}{
		{"valid", file, sigPath, pub, nil},
		{"tampered file", tampered, sigPath, pub, ErrBadSignature},
		{"wrong key", file, sigPath, otherPub, ErrBadSignature},
		{"truncated signature", file, shortSig, pub, ErrBadSignature},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := VerifyFile(tt.file, tt.sig, tt.pub); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
	if err := VerifyFile(filepath.Join(dir, "missing"), sigPath, pub); err == nil {
		t.Fatal("missing file must fail")
	}
}

// TestOpenSSLCompatibility checks that signatures verify with
// "openssl pkeyutl -verify -pubin -inkey release.pub -rawin -in FILE -sigfile FILE.sig".
func TestOpenSSLCompatibility(t *testing.T) {
	opensslPath, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl not installed")
	}
	dir := t.TempDir()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	pubPEM, _ := MarshalPublicKeyPEM(pub)
	pubPath := filepath.Join(dir, "release.pub")
	_ = os.WriteFile(pubPath, pubPEM, 0o644)
	file := filepath.Join(dir, "install.sh")
	_ = os.WriteFile(file, []byte("#!/bin/sh\necho hello\n"), 0o644)
	sigPath, err := SignFile(priv, file)
	if err != nil {
		t.Fatal(err)
	}
	tampered := filepath.Join(dir, "tampered.sh")
	_ = os.WriteFile(tampered, []byte("#!/bin/sh\necho evil\n"), 0o644)

	tests := []struct {
		name   string
		file   string
		wantOK bool
	}{
		{"valid", file, true},
		{"tampered", tampered, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(opensslPath, "pkeyutl", "-verify", "-pubin", "-inkey", pubPath, "-rawin", "-in", tt.file, "-sigfile", sigPath)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tt.wantOK {
				t.Fatalf("openssl ok=%v, want %v: %s", err == nil, tt.wantOK, out)
			}
		})
	}

	// And the reverse: an OpenSSL generated key + signature verifies in Go.
	keyPath := filepath.Join(dir, "openssl.key")
	if out, err := exec.Command(opensslPath, "genpkey", "-algorithm", "ed25519", "-out", keyPath).CombinedOutput(); err != nil {
		t.Skipf("openssl without ed25519 support: %s", out)
	}
	osslPub := filepath.Join(dir, "openssl.pub")
	if out, err := exec.Command(opensslPath, "pkey", "-in", keyPath, "-pubout", "-out", osslPub).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	osslSig := filepath.Join(dir, "openssl.sig")
	if out, err := exec.Command(opensslPath, "pkeyutl", "-sign", "-inkey", keyPath, "-rawin", "-in", file, "-out", osslSig).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	pemData, _ := os.ReadFile(osslPub)
	p, err := ParsePublicKeyPEM(pemData)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyFile(file, osslSig, p); err != nil {
		t.Fatalf("OpenSSL signature does not verify in Go: %v", err)
	}
}
