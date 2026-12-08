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
