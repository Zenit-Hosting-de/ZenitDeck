package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunArgs(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"panel_url":"http://x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{"version", []string{"version"}, 0, "zenitdeck-cluster-agent dev (commit unknown", ""},
		{"unknown flag", []string{"--nope"}, 2, "", "flag provided but not defined"},
		{"extra argument", []string{"run", "x"}, 2, "", "unexpected arguments"},
		{"missing config", []string{"--config", filepath.Join(dir, "missing.json")}, 1, "", "config:"},
		{"invalid config", []string{"run", "--config", bad}, 1, "", "panel_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tt.args, &stdout, &stderr); code != tt.wantCode {
				t.Fatalf("code %d, stdout %s, stderr %s", code, stdout.String(), stderr.String())
			}
			if tt.wantStdout == "" {
				if stdout.Len() != 0 {
					t.Fatalf("unexpected stdout %q", stdout.String())
				}
			} else if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Fatalf("stdout %q, want %q", stdout.String(), tt.wantStdout)
			}
			if tt.wantStderr == "" {
				if stderr.Len() != 0 {
					t.Fatalf("unexpected stderr %q", stderr.String())
				}
			} else if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Fatalf("stderr %q, want %q", stderr.String(), tt.wantStderr)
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

func TestJitter(t *testing.T) {
	for _, d := range []time.Duration{2 * time.Second, 5 * time.Minute} {
		seen := map[time.Duration]bool{}
		for range 100 {
			j := jitter(d)
			if j < d/2 || j > d {
				t.Fatalf("jitter(%s) = %s", d, j)
			}
			seen[j] = true
		}
		if len(seen) < 2 {
			t.Fatalf("jitter(%s) is constant", d)
		}
	}
}

func TestSleepCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("sleep = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("sleep ignored cancellation")
	}
	if err := sleep(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
}
