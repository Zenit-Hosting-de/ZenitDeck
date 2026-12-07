package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/release"
)

func TestKeygenSignVerify(t *testing.T) {
	dir := t.TempDir()
	priv := filepath.Join(dir, "release.key")
	pub := filepath.Join(dir, "release.pub")
	if err := run([]string{"keygen", "--private", priv, "--public", pub}, io.Discard, os.Getenv); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"keygen", "--private", priv, "--public", pub}, io.Discard, os.Getenv); err == nil {
		t.Fatal("keygen must not overwrite without --force")
	}
	st, _ := os.Stat(priv)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("private key mode %v", st.Mode().Perm())
	}
	seed, _ := os.ReadFile(priv)
	file := filepath.Join(dir, "artifact")
	_ = os.WriteFile(file, []byte("payload"), 0o644)

	env := func(v string) func(string) string {
		return func(k string) string {
			if k == EnvKey {
				return v
			}
			return ""
		}
	}
	tests := []struct {
		name    string
		args    []string
		getenv  func(string) string
		wantErr string
	}{
		{name: "sign with key file", args: []string{"sign", "--key-file", priv, file}, getenv: env("")},
		{name: "sign with env", args: []string{"sign", file}, getenv: env(strings.TrimSpace(string(seed)))},
		{name: "verify", args: []string{"verify", "--public", pub, file}, getenv: env("")},
		{name: "sign without key", args: []string{"sign", file}, getenv: env(""), wantErr: "no key"},
		{name: "sign with bad key", args: []string{"sign", file}, getenv: env("bm9wZQ=="), wantErr: "seed"},
		{name: "sign without files", args: []string{"sign", "--key-file", priv}, getenv: env(""), wantErr: "no files"},
		{name: "verify with embedded dev key fails", args: []string{"verify", file}, getenv: env(""), wantErr: "invalid"},
		{name: "unknown command", args: []string{"frobnicate"}, getenv: env(""), wantErr: "unknown command"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := run(tt.args, io.Discard, tt.getenv)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestPubkey(t *testing.T) {
	dir := t.TempDir()
	priv := filepath.Join(dir, "release.key")
	pub := filepath.Join(dir, "release.pub")
	var keygenOut bytes.Buffer
	if err := run([]string{"keygen", "--private", priv, "--public", pub}, &keygenOut, os.Getenv); err != nil {
		t.Fatal(err)
	}
	wantPEM, _ := os.ReadFile(pub)
	seed, _ := os.ReadFile(priv)
	env := func(k string) string {
		if k == EnvKey {
			return strings.TrimSpace(string(seed))
		}
		return ""
	}
	noEnv := func(string) string { return "" }

	// PEM to stdout, key from the environment (as in the release workflow).
	var out bytes.Buffer
	if err := run([]string{"pubkey"}, &out, env); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), wantPEM) {
		t.Fatalf("pubkey PEM = %q, want %q", out.String(), wantPEM)
	}

	// PEM to --out, key from --key-file.
	derived := filepath.Join(dir, "derived.pub")
	out.Reset()
	if err := run([]string{"pubkey", "--key-file", priv, "--out", derived}, &out, noEnv); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(derived); !bytes.Equal(got, wantPEM) {
		t.Fatalf("pubkey --out = %q, want %q", got, wantPEM)
	}
	if out.Len() != 0 {
		t.Fatalf("pubkey --out wrote to stdout: %q", out.String())
	}

	// Fingerprint matches the one keygen printed.
	out.Reset()
	if err := run([]string{"pubkey", "--fingerprint"}, &out, env); err != nil {
		t.Fatal(err)
	}
	fp := strings.TrimSpace(out.String())
	if !strings.HasPrefix(fp, "sha256:") || len(fp) != len("sha256:")+64 {
		t.Fatalf("fingerprint %q", fp)
	}
	if !strings.Contains(keygenOut.String(), "fingerprint: "+fp) {
		t.Fatalf("keygen output %q does not contain fingerprint %s", keygenOut.String(), fp)
	}

	// Same value as the documented openssl command (verify-release.sh).
	if _, err := exec.LookPath("openssl"); err == nil {
		der, err := exec.Command("openssl", "pkey", "-pubin", "-in", pub, "-outform", "DER").Output()
		if err != nil {
			t.Fatal(err)
		}
		pubKey, err := release.ParsePublicKeyPEM(wantPEM)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := Fingerprint(pubKey)
		if sum := sha256.Sum256(der); "sha256:"+hex.EncodeToString(sum[:]) != want || want != fp {
			t.Fatalf("openssl fingerprint mismatch: %x vs %s", sum, fp)
		}
	}

	for _, tt := range []struct {
		name    string
		args    []string
		getenv  func(string) string
		wantErr string
	}{
		{name: "no key", args: []string{"pubkey"}, getenv: noEnv, wantErr: "no key"},
		{name: "bad key", args: []string{"pubkey"}, getenv: func(string) string { return "bm9wZQ==" }, wantErr: "seed"},
		{name: "not base64", args: []string{"pubkey"}, getenv: func(string) string { return "-----BEGIN PUBLIC KEY-----" }, wantErr: "decode"},
		{name: "extra args", args: []string{"pubkey", "x"}, getenv: env, wantErr: "unexpected"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := run(tt.args, io.Discard, tt.getenv)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}
