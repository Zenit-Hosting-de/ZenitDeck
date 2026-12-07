package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	dbURL := "postgres://zenitdeck:secret@127.0.0.1/zenitdeck?sslmode=verify-full"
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
			vars:    map[string]string{"ZENITDECK_DATABASE_URL": dbURL},
			wantOut: []string{"created " + cfgPath, "created " + filepath.Join(dir, "etc", "master.key"), "created " + releases, "admin create"}, notInOut: "set ZENITDECK_DATABASE_URL"},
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
	cfg, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(cfg), `"insecure": true`) || !strings.Contains(string(cfg), `"127.0.0.1:8080"`) {
		t.Fatalf("panel.json: %v\n%s", err, cfg)
	}

	// The preflight on the fresh installation reports the missing release.
	e, stdout, _ := newTestEnv(cfgPath, nil)
	err = e.check(context.Background(), []string{"--skip-db", "--env-file", filepath.Join(dir, "etc", "panel.env")})
	if err == nil || !strings.Contains(stdout.String(), "[error] releases") || !strings.Contains(stdout.String(), "[ok   ] master key") ||
		!strings.Contains(stdout.String(), "[ok   ] environment file") {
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
