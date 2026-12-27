package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/setup"
)

// newTestEnv returns an env with an explicit configuration path.
func newTestEnv(configPath string, vars map[string]string) (*env, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return &env{stdin: os.Stdin, stdout: &stdout, stderr: &stderr, getenv: func(k string) string { return vars[k] },
		configPath: configPath, configSet: true}, &stdout, &stderr
}

func TestInitCmd(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "etc", "panel.json")
	releases := filepath.Join(dir, "releases")
	dbURL := "postgres://zenitdeck_app:secret@127.0.0.1/zenitdeck?sslmode=verify-full"
	migURL := "postgres://zenitdeck:owner@127.0.0.1/zenitdeck?sslmode=verify-full"
	tests := []struct {
		name     string
		args     []string
		vars     map[string]string
		wantErr  string
		usage    bool
		wantOut  []string
		notInOut string
	}{
		{name: "public url required", args: nil, wantErr: "--public-url", usage: true},
		{name: "unknown flag", args: []string{"--bogus"}, wantErr: "bogus", usage: true},
		{name: "plain http refused", args: []string{"--public-url", "http://deck.example.org", "--releases-dir", releases}, wantErr: "https URL"},
		{name: "unknown group", args: []string{"--public-url", "https://deck.example.org", "--group", "zenitdeck-test-no-such-group"}, wantErr: "zenitdeck-test-no-such-group"},
		{name: "first run", args: []string{"--public-url", "https://deck.example.org", "--behind-proxy", "--releases-dir", releases},
			vars: map[string]string{"ZENITDECK_DATABASE_URL": dbURL, "ZENITDECK_MIGRATION_DATABASE_URL": migURL},
			wantOut: []string{"created " + cfgPath, "created " + filepath.Join(dir, "etc", "master.key"), "created " + filepath.Join(dir, "etc", "migrate.env"),
				"created " + releases, "admin create"}, notInOut: "set ZENITDECK_DATABASE_URL"},
		{name: "second run keeps everything", args: []string{"--public-url", "https://deck.example.org", "--releases-dir", releases},
			wantOut: []string{"kept    " + cfgPath, "kept    " + filepath.Join(dir, "etc", "panel.env"), "set ZENITDECK_DATABASE_URL"}, notInOut: "created"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, stdout, _ := newTestEnv(cfgPath, tt.vars)
			err := e.initCmd(tt.args)
			if tt.wantErr != "" {
				var ue usageError
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || errors.As(err, &ue) != tt.usage {
					t.Fatalf("err = %v (usage %v), want %q", err, errors.As(err, &ue), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.wantOut {
				if !strings.Contains(stdout.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, stdout)
				}
			}
			if tt.notInOut != "" && strings.Contains(stdout.String(), tt.notInOut) {
				t.Errorf("output contains %q:\n%s", tt.notInOut, stdout)
			}
		})
	}
	env, err := os.ReadFile(filepath.Join(dir, "etc", "panel.env"))
	if err != nil || !strings.Contains(string(env), "ZENITDECK_DATABASE_URL="+dbURL+"\n") {
		t.Fatalf("panel.env: %v\n%s", err, env)
	}
	if mig, err := os.ReadFile(filepath.Join(dir, "etc", "migrate.env")); err != nil || !strings.Contains(string(mig), "ZENITDECK_MIGRATION_DATABASE_URL="+migURL+"\n") ||
		strings.Contains(string(env), migURL) {
		t.Fatalf("migrate.env: %v\n%s", err, mig)
	}
	cfg, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(cfg), `"insecure": true`) || !strings.Contains(string(cfg), `"127.0.0.1:8080"`) {
		t.Fatalf("panel.json: %v\n%s", err, cfg)
	}

	// The preflight on the fresh installation reports the missing release.
	e, stdout, _ := newTestEnv(cfgPath, nil)
	err = e.check(context.Background(), []string{"--skip-db", "--env-file", filepath.Join(dir, "etc", "panel.env"),
		"--migration-env-file", filepath.Join(dir, "etc", "migrate.env")})
	if err == nil || !strings.Contains(stdout.String(), "[error] releases") || !strings.Contains(stdout.String(), "[ok   ] master key") ||
		!strings.Contains(stdout.String(), "[ok   ] environment file") || !strings.Contains(stdout.String(), "[ok   ] migration env") {
		t.Fatalf("check: %v\n%s", err, stdout)
	}
}

func TestHealthcheckCmd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	cfgPath := filepath.Join(t.TempDir(), "panel.json")
	if err := os.WriteFile(cfgPath, []byte(`{"http":{"listen":"`+addr+`","insecure":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		config  string
		args    []string
		wantErr string
	}{
		{"from configuration", cfgPath, nil, ""},
		{"explicit url", filepath.Join(t.TempDir(), "missing.json"), []string{"--url", srv.URL + "/healthz"}, ""},
		{"unhealthy url", filepath.Join(t.TempDir(), "missing.json"), []string{"--url", srv.URL + "/nope"}, "HTTP 404"},
		{"extra argument", cfgPath, []string{"x"}, "unexpected arguments"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, stdout, _ := newTestEnv(tt.config, nil)
			err := e.healthcheck(context.Background(), tt.args)
			if tt.wantErr == "" {
				if err != nil || strings.TrimSpace(stdout.String()) != "ok" {
					t.Fatalf("err %v, out %q", err, stdout)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestRuntimeRoleHint(t *testing.T) {
	denied := fmt.Errorf("metrics retention: %w", &pgconn.PgError{Code: "42501", Message: "must be owner of hypertable"})
	single := config.Config{DB: config.DBConfig{URL: "postgres://app@db/zd"}}
	if err := runtimeRoleHint(single, denied); !strings.Contains(err.Error(), "zenitdeck-panelctl migrate") || !errors.Is(err, denied) {
		t.Fatalf("hint missing: %v", err)
	}
	separate := single
	separate.DB.MigrationURL = "postgres://owner@db/zd"
	if err := runtimeRoleHint(separate, denied); err.Error() != denied.Error() {
		t.Fatalf("hint with a migration role: %v", err)
	}
	other := errors.New("connection refused")
	if err := runtimeRoleHint(single, other); !errors.Is(err, other) || err.Error() != other.Error() {
		t.Fatalf("hint on other error: %v", err)
	}
}

func TestCheckAndCheckRolesScrubDBErrors(t *testing.T) {
	const (
		runtimeSecret = "RtPassw0rd!99"
		migSecret     = "MigPassw0rd!88"
		kvSecret      = "KvPassw0rd!77"
	)
	runtimeURL := "postgres://zenitdeck_app:" + runtimeSecret + "@db.internal:5432/zenitdeck?sslmode=verify-full"
	migURL := "postgres://zenitdeck_owner:" + migSecret + "@db.internal:5432/zenitdeck?sslmode=verify-full"

	origOpenPool := openPool
	origOpenMig := openMigrationDB
	t.Cleanup(func() {
		openPool = origOpenPool
		openMigrationDB = origOpenMig
	})

	t.Run("check scrubs openPool error", func(t *testing.T) {
		openPool = func(context.Context, config.DBConfig) (*pgxpool.Pool, error) {
			return nil, fmt.Errorf("connect %s failed (password=%s, raw=%s)", runtimeURL, kvSecret, runtimeSecret)
		}
		cfgPath := filepath.Join(t.TempDir(), "panel.json")
		if err := os.WriteFile(cfgPath, []byte(`{"http":{"listen":"127.0.0.1:8080","insecure":true}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		e, stdout, _ := newTestEnv(cfgPath, map[string]string{
			"ZENITDECK_DATABASE_URL":           runtimeURL,
			"ZENITDECK_MIGRATION_DATABASE_URL": migURL,
		})
		err := e.check(context.Background(), nil)
		if err == nil {
			t.Fatal("expected preflight error")
		}
		out := stdout.String()
		if !strings.Contains(out, "[error] database") {
			t.Fatalf("missing database error finding:\n%s", out)
		}
		for _, secret := range []string{runtimeSecret, migSecret, kvSecret} {
			if strings.Contains(out, secret) {
				t.Errorf("check output leaked secret %q:\n%s", secret, out)
			}
		}
	})

	t.Run("checkRoles scrubs migration DB error", func(t *testing.T) {
		openMigrationDB = func(context.Context, string, int32) (*pgxpool.Pool, error) {
			return nil, fmt.Errorf("dial %s failed: user=zenitdeck_owner password='%s' query=https://h?token=%s bare=%s", migURL, kvSecret, "Tok3nVal", migSecret)
		}
		cfg := config.Config{DB: config.DBConfig{URL: runtimeURL, MigrationURL: migURL}}
		findings := checkRoles(context.Background(), cfg, nil)
		if len(findings) != 1 || findings[0].Level != setup.LevelError || findings[0].Check != "database roles" {
			t.Fatalf("unexpected findings: %+v", findings)
		}
		msg := findings[0].Message
		for _, secret := range []string{migSecret, kvSecret, "Tok3nVal"} {
			if strings.Contains(msg, secret) {
				t.Errorf("checkRoles finding leaked secret %q: %s", secret, msg)
			}
		}
		if !strings.Contains(msg, "[redacted]") {
			t.Errorf("expected [redacted] placeholder in finding: %s", msg)
		}
	})
}

func TestScrubDBErrorSpecialPasswordChars(t *testing.T) {
	cases := []struct {
		name string
		url  string
		err  string
		leak []string
	}{
		{
			name: "whitespace quote and paren in password",
			url:  "postgres://zenitdeck_app:pa%29ss%20%27word%22@db.internal:5432/zd",
			err:  "dial postgres://zenitdeck_app:pa)ss 'word\"@db.internal:5432/zd failed: pa%29ss%20%27word%22 and pa%29ss+%27word%22",
			leak: []string{"pa)ss 'word\"", "pa%29ss%20%27word%22", "pa%29ss+%27word%22", "'word\""},
		},
		{
			name: "path escaped password variant",
			url:  "postgres://zenitdeck_app:my%20secret%29pass@db.internal:5432/zd",
			err:  "auth failed for my%20secret%29pass and my secret)pass",
			leak: []string{"my%20secret%29pass", "my secret)pass"},
		},
		{
			name: "password with paren inside parens",
			url:  "postgres://zenitdeck_app:sec)ret99@db.internal:5432/zd",
			err:  "connect (postgres://zenitdeck_app:sec)ret99@db.internal:5432/zd) password=sec)ret99",
			leak: []string{"sec)ret99", "ret99"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := scrubDBError(errors.New(tc.err), tc.url)
			for _, l := range tc.leak {
				if strings.Contains(got, l) {
					t.Errorf("scrubDBError leaked %q: %q", l, got)
				}
			}
			if !strings.Contains(got, "[redacted]") {
				t.Errorf("expected [redacted] in %q", got)
			}
		})
	}
}
