package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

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
		{"keys without subcommand", []string{"keys"}, nil, 2, "", "keys rotate --stage"},
		{"keys unknown subcommand", []string{"keys", "list"}, nil, 2, "", "keys rotate --stage"},
		{"keys rotate without mode", []string{"keys", "rotate"}, nil, 2, "", "exactly one of --stage and --activate"},
		{"keys rotate with both modes", []string{"keys", "rotate", "--stage", "--activate"}, nil, 2, "", "exactly one of --stage and --activate"},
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

// TestKeysRotate runs "keys rotate" against a real database: activate needs a
// staged key, a confirmation and the minimum distribution time; both steps
// are audited.
func TestKeysRotate(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "panel.json")
	if err := os.WriteFile(cfgPath, []byte(`{"agent":{"signing_keys_reload_interval":"1m"},"log":{"level":"error"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The rotation steps read the time from rotationClock; the last step
	// moves it past 2 x signing_keys_reload_interval.
	var offset time.Duration
	rotationClock = func() time.Time { return time.Now().Add(offset) }
	t.Cleanup(func() { rotationClock = nil })
	env := map[string]string{"ZENITDECK_DATABASE_URL": dsn, "ZENITDECK_MASTER_KEY": key}
	cli := func(stdin *os.File, args ...string) (int, string, string) {
		t.Helper()
		if stdin == nil {
			stdin = os.Stdin
		}
		var stdout, stderr bytes.Buffer
		code := run(ctx, append([]string{"--config", cfgPath}, args...), stdin, &stdout, &stderr, func(k string) string { return env[k] })
		return code, stdout.String(), stderr.String()
	}
	if code, _, stderr := cli(nil, "migrate"); code != 0 {
		t.Fatalf("migrate: %s", stderr)
	}
	showRe := regexp.MustCompile(`active key: (\S+)\nstaged key: (\S+)`)
	show := func() (string, string) {
		t.Helper()
		code, out, stderr := cli(nil, "keys", "show")
		m := showRe.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("keys show: %d %q %q", code, out, stderr)
		}
		return m[1], m[2]
	}
	active, next := show()
	if next != "-" {
		t.Fatalf("staged key before stage: %s", next)
	}

	steps := []struct {
		name     string
		stdin    string
		args     []string
		wantCode int
		wantOut  string
	}{
		{"activate without stage", "", []string{"keys", "rotate", "--activate", "--confirm", active}, 1, "no staged signing key"},
		{"stage", "", []string{"keys", "rotate", "--stage"}, 0, "staged"},
		{"second stage", "", []string{"keys", "rotate", "--stage"}, 1, "already staged"},
		{"activate with a wrong confirmation", "", []string{"keys", "rotate", "--activate", "--confirm", "nope"}, 1, "confirmation does not match"},
		{"activate too early", "{next}\n", []string{"keys", "rotate", "--activate"}, 1, "not been distributed long enough"},
		{"activate after the distribution time", "{next}\n", []string{"keys", "rotate", "--activate"}, 0, "active"},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			if st.name == "activate after the distribution time" {
				offset = 2*time.Minute + time.Second // 2 x signing_keys_reload_interval
			}
			_, next := show()
			var stdin *os.File
			if st.stdin != "" {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				if _, err := w.WriteString(strings.ReplaceAll(st.stdin, "{next}", next)); err != nil {
					t.Fatal(err)
				}
				w.Close()
				stdin = r
			}
			code, out, stderr := cli(stdin, st.args...)
			if code != st.wantCode || !strings.Contains(out+stderr, st.wantOut) {
				t.Fatalf("code %d (want %d), stdout %q, stderr %q, want %q", code, st.wantCode, out, stderr, st.wantOut)
			}
		})
	}
	newActive, next := show()
	if newActive == active || next != "-" {
		t.Fatalf("after rotation: active %s (was %s), staged %s", newActive, active, next)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	counts := map[string]int{}
	rows, err := conn.Query(ctx, "SELECT action, result FROM audit_log WHERE action LIKE 'signing_key.%'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a, r string
		if err := rows.Scan(&a, &r); err != nil {
			t.Fatal(err)
		}
		counts[a+"/"+r]++
	}
	rows.Close()
	want := map[string]int{"signing_key.stage/ok": 1, "signing_key.stage/error": 1, "signing_key.activate/ok": 1, "signing_key.activate/error": 2}
	for k, n := range want {
		if counts[k] != n {
			t.Errorf("audit %s: %d, want %d (all %v)", k, counts[k], n, counts)
		}
	}
	var legacy int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM panel_secrets WHERE name = 'action-signing-key-v1'").Scan(&legacy); err != nil || legacy != 0 {
		t.Fatalf("old signing key still stored: %d %v", legacy, err)
	}
}
