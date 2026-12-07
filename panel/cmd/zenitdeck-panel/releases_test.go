package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSignedRelease writes a release tree (docs/RELEASES.md) signed with priv
// and returns the PEM public key and its fingerprint.
func writeSignedRelease(t *testing.T, dir, version string) (pubPEM []byte, fingerprint string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	sum := sha256.Sum256(der)
	fingerprint = "sha256:" + hex.EncodeToString(sum[:])

	vdir := filepath.Join(dir, "agent", version)
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatal(err)
	}
	var sums bytes.Buffer
	for _, arch := range []string{"amd64", "arm64"} {
		name := "zenitdeck-agent-linux-" + arch
		data := []byte("agent " + arch)
		if err := os.WriteFile(filepath.Join(vdir, name), data, 0o755); err != nil {
			t.Fatal(err)
		}
		s := sha256.Sum256(data)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(s[:]), name)
	}
	files := map[string][]byte{
		filepath.Join(vdir, "SHA256SUMS"):     sums.Bytes(),
		filepath.Join(vdir, "SHA256SUMS.sig"): ed25519.Sign(priv, sums.Bytes()),
		filepath.Join(dir, "release.pub"):     pubPEM,
		filepath.Join(dir, "agent", "latest"): []byte(version + "\n"),
	}
	for p, b := range files {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return pubPEM, fingerprint
}

func TestReleasesCommand(t *testing.T) {
	src := t.TempDir()
	pubPEM, fp := writeSignedRelease(t, src, "v1.4.2")
	pubFile := filepath.Join(t.TempDir(), "release.pub")
	if err := os.WriteFile(pubFile, pubPEM, 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		args       []string // {DEST} is replaced by the destination
		config     string   // panel.json content; "" for none
		env        map[string]string
		wantErr    bool
		wantUsage  bool
		wantOut    []string
		wantLatest string // expected agent/latest in DEST ("" for none)
	}{
		{name: "import with fingerprint", args: []string{"import", "--dir", "{DEST}", "--fingerprint", fp, src},
			wantOut: []string{"release key: " + fp, "imported agent v1.4.2", "agent/latest -> v1.4.2"}, wantLatest: "v1.4.2"},
		{name: "import with public key file", args: []string{"import", "--dir", "{DEST}", "--public-key", pubFile, src},
			wantOut: []string{"imported agent v1.4.2"}, wantLatest: "v1.4.2"},
		{name: "releases_dir from the configuration", args: []string{"import", "--fingerprint", fp, src},
			config: `{"releases_dir": "{DEST}", "public_url": "https://deck.example.org"}`, wantLatest: "v1.4.2"},
		{name: "releases_dir from the environment", args: []string{"import", "--fingerprint", fp, src},
			env: map[string]string{"ZENITDECK_RELEASES_DIR": "{DEST}"}, wantLatest: "v1.4.2"},
		{name: "first import without trust anchor", args: []string{"import", "--dir", "{DEST}", src}, wantErr: true},
		{name: "wrong fingerprint", args: []string{"import", "--dir", "{DEST}", "--fingerprint", "sha256:" + strings.Repeat("0", 64), src}, wantErr: true},
		{name: "rotate without key", args: []string{"import", "--dir", "{DEST}", "--rotate-key", src}, wantUsage: true},
		{name: "missing source", args: []string{"import", "--dir", "{DEST}"}, wantUsage: true},
		{name: "unknown subcommand", args: []string{"mirror"}, wantUsage: true},
		{name: "no subcommand", args: nil, wantUsage: true},
		{name: "status of an empty directory", args: []string{"status", "--dir", "{DEST}"}, wantErr: true,
			wantOut: []string{"release.pub missing"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "releases")
			if err := os.MkdirAll(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			sub := func(s string) string { return strings.ReplaceAll(s, "{DEST}", dest) }
			var args []string
			for _, a := range tt.args {
				args = append(args, sub(a))
			}
			var stdout, stderr bytes.Buffer
			e := &env{stdout: &stdout, stderr: &stderr, configPath: filepath.Join(t.TempDir(), "absent.json"),
				getenv: func(k string) string { return sub(tt.env[k]) }}
			if tt.config != "" {
				e.configPath, e.configSet = filepath.Join(t.TempDir(), "panel.json"), true
				if err := os.WriteFile(e.configPath, []byte(sub(tt.config)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := e.releases(context.Background(), args)
			var ue usageError
			if isUsage := errors.As(err, &ue); isUsage != tt.wantUsage {
				t.Fatalf("usage error = %v (%v), want %v", isUsage, err, tt.wantUsage)
			}
			if tt.wantUsage {
				return
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v\n%s", err, tt.wantErr, stdout.String())
			}
			for _, w := range tt.wantOut {
				if !strings.Contains(stdout.String(), w) {
					t.Fatalf("output lacks %q:\n%s", w, stdout.String())
				}
			}
			latest, _ := os.ReadFile(filepath.Join(dest, "agent", "latest"))
			if got := strings.TrimSpace(string(latest)); got != tt.wantLatest {
				t.Fatalf("agent/latest = %q, want %q", got, tt.wantLatest)
			}
			if tt.wantLatest == "" {
				return
			}
			// The imported directory verifies.
			stdout.Reset()
			if err := e.releases(context.Background(), []string{"status", "--dir", dest}); err != nil {
				t.Fatalf("status: %v\n%s", err, stdout.String())
			}
			if !strings.Contains(stdout.String(), "v1.4.2") || !strings.Contains(stdout.String(), "ok") {
				t.Fatalf("status output:\n%s", stdout.String())
			}
		})
	}
}
