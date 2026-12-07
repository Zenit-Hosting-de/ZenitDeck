package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
)

func TestRun(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{"no command", nil, nil, 2, "", "usage:"},
		{"help", []string{"help"}, nil, 0, "usage:", ""},
		{"version", []string{"version"}, nil, 0, "zenitdeck-panel dev", ""},
		{"unknown command", []string{"bogus"}, nil, 2, "", "unknown command"},
		{"admin without subcommand", []string{"admin"}, nil, 2, "", "admin create"},
		{"admin missing flags", []string{"admin", "create", "--username", "x"}, nil, 2, "", "--role are required"},
		{"admin bad role", []string{"admin", "create", "--username", "x", "--role", "root"}, nil, 2, "", "unknown role"},
		{"admin weak password", []string{"admin", "create", "--username", "x", "--role", "admin"},
			map[string]string{adminPasswordEnv: "short"}, 1, "", "at least"},
		{"audit without verify", []string{"audit"}, nil, 2, "", "audit verify"},
		{"explicit config missing", []string{"--config", missing, "migrate"}, nil, 1, "", "read config"},
		{"migrate without database", []string{"--config", missing + "x", "migrate"}, nil, 1, "", "error:"},
		{"extra args", []string{"gen-master-key", "extra"}, nil, 2, "", "unexpected arguments"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tt.args, os.Stdin, &stdout, &stderr, func(k string) string { return tt.env[k] })
			if code != tt.wantCode {
				t.Fatalf("code = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) || !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Fatalf("stdout %q stderr %q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestGenMasterKey(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"gen-master-key"}, os.Stdin, &stdout, &stderr, func(string) string { return "" }); code != 0 {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	if _, err := crypto.ParseKEK(stdout.String()); err != nil {
		t.Fatalf("generated key invalid: %v", err)
	}
}
