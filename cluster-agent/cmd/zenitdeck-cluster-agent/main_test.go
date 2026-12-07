package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunArgs(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"panel_url":"http://x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
	}{
		{"version", []string{"version"}, 0, "dev"},
		{"unknown flag", []string{"--nope"}, 2, "flag provided but not defined"},
		{"extra argument", []string{"run", "x"}, 2, "unexpected arguments"},
		{"missing config", []string{"--config", filepath.Join(dir, "missing.json")}, 1, "config:"},
		{"invalid config", []string{"run", "--config", bad}, 1, "panel_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := run(tt.args, &out); code != tt.wantCode {
				t.Fatalf("code %d, output %s", code, out.String())
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Fatalf("output %q, want %q", out.String(), tt.wantOut)
			}
		})
	}
}

func TestRetryDelay(t *testing.T) {
	for i, want := range map[int]string{0: "2s", 1: "4s", 3: "16s", 20: "5m0s"} {
		if got := retryDelay(i).String(); got != want {
			t.Fatalf("retryDelay(%d) = %s, want %s", i, got, want)
		}
	}
}
