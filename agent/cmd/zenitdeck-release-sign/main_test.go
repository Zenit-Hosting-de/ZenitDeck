package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
