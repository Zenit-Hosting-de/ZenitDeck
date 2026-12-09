package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

var update = flag.Bool("update", false, "update golden files")

type testEnv struct {
	env    *Env
	stdout *bytes.Buffer
	stderr *bytes.Buffer
	vars   map[string]string
	dir    string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	te := &testEnv{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, vars: map[string]string{}, dir: dir}
	te.env = &Env{
		Stdin: strings.NewReader(""), Stdout: te.stdout, Stderr: te.stderr,
		Getenv:     func(k string) string { return te.vars[k] },
		ConfigDir:  func() (string, error) { return filepath.Join(dir, "config"), nil },
		CacheDir:   func() (string, error) { return filepath.Join(dir, "cache"), nil },
		Now:        func() time.Time { return t0 },
		Executable: func() (string, error) { return "/usr/local/bin/zenitdeck", nil },
	}
	return te
}

func (te *testEnv) run(args ...string) int {
	te.stdout.Reset()
	te.stderr.Reset()
	return Run(context.Background(), args, te.env)
}

func (te *testEnv) writeConfig(t *testing.T, c Config) string {
	t.Helper()
	p := filepath.Join(te.dir, "config", "zenitdeck", "config.json")
	if err := SaveConfig(p, c); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCommands(t *testing.T) {
	srv, rec := newFakePanel(t)
	tests := []cmdCase{
		{name: "whoami", args: []string{"whoami"}, wantOut: []string{"alice", "operator"}},
		{name: "token from env", args: []string{"whoami"}, tokenInEnv: true, wantOut: []string{"alice"}},
		{name: "servers list", args: []string{"servers", "list", "--label", "env=prod"}, wantOut: []string{"web1", "online", "Debian", "env=prod"},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["ListServers"].(*apiv1.ListServersRequest).Labels["env"] != "prod" {
					t.Error("label selector not sent")
				}
			}},
		{name: "servers list json", args: []string{"-o", "json", "servers", "list"}, wantOut: []string{`"name": "web1"`, `"status": "SERVER_STATUS_ONLINE"`}},
		{name: "servers list json after command", args: []string{"servers", "list", "-o", "json"}, wantOut: []string{`"agent_version": "1.2.3"`}},
		{name: "servers get by name", args: []string{"servers", "get", "web1"}, wantOut: []string{"web1.example.org", "6.1"}},
		{name: "servers get unknown", args: []string{"servers", "get", "nope"}, wantCode: exitError, wantErr: []string{`server "nope" not found`}},
		{name: "servers get bad ref", args: []string{"servers", "get", "../x"}, wantCode: exitUsage, wantErr: []string{"invalid server"}},
		{name: "servers ping", args: []string{"servers", "ping", serverID}, wantOut: []string{"7 ms"}},
		{name: "services list", args: []string{"services", "list", "web1", "--pattern", "nginx*", "--state", "active"}, wantOut: []string{"nginx.service", "running"},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["ListUnits"].(*apiv1.ListUnitsRequest)
				if m.ServerId != serverID || m.Patterns[0] != "nginx*" || m.States[0] != "active" {
					t.Errorf("request %v", m)
				}
			}},
		{name: "services restart", args: []string{"services", "restart", "web1", "nginx.service"}, wantOut: []string{"nginx.service restarted: active"},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["ControlUnit"].(*apiv1.ControlUnitRequest).Op.String() != "UNIT_OPERATION_RESTART" {
					t.Error("wrong op")
				}
			}},
		{name: "services restart bad unit", args: []string{"services", "restart", "web1", "nginx;rm -rf"}, wantCode: exitUsage, wantErr: []string{"invalid unit name"}},
		{name: "updates plan", args: []string{"updates", "plan"}, wantOut: []string{"web1", "3", "yes"},
			check: func(t *testing.T, r *recorder) {
				if !r.reqs["ListUpdates"].(*apiv1.ListUpdatesRequest).SummaryOnly {
					t.Error("summary_only not set")
				}
			}},
		{name: "updates plan packages", args: []string{"updates", "plan", "--packages", "--server", "web1"}, wantOut: []string{"openssl", "3.0.2"}},
		{name: "updates apply", args: []string{"updates", "apply", "web1", "--mode", "security", "--reboot", "if-required"}, wantOut: []string{"Job " + jobIDValid},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["InstallUpdates"].(*apiv1.InstallUpdatesRequest)
				if m.Mode != apiv1.InstallMode_INSTALL_MODE_SECURITY || m.RebootPolicy != apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED || m.ServerId != serverID {
					t.Errorf("request %v", m)
				}
			}},
		{name: "updates apply wait", args: []string{"updates", "apply", "web1", "--wait"}, wantOut: []string{"downloading", "state: succeeded"},
			check: func(t *testing.T, r *recorder) {
				if r.count("WatchJob") != 2 {
					t.Errorf("watch calls = %d, want 2 (reconnect)", r.count("WatchJob"))
				}
			}},
		{name: "updates apply names without package", args: []string{"updates", "apply", "web1", "--mode", "names"}, wantCode: exitUsage},
		{name: "updates apply bad package", args: []string{"updates", "apply", "web1", "--mode", "names", "--package", "-rf"}, wantCode: exitUsage},
		{name: "servers agent-update", args: []string{"servers", "agent-update", "web1", "--version", "v1.3.0"},
			wantOut: []string{"Target version v1.3.0", jobIDValid, "already at version"},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["UpdateAgents"].(*apiv1.UpdateAgentsRequest)
				if len(m.ServerIds) != 1 || m.ServerIds[0] != serverID || m.Version != "v1.3.0" || m.AllowDowngrade {
					t.Errorf("request %v", m)
				}
			}},
		{name: "servers agent-update by label wait", args: []string{"servers", "agent-update", "--label", "env=prod", "--allow-downgrade", "--wait"},
			wantOut: []string{"following job " + jobIDValid, "state: succeeded"},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["UpdateAgents"].(*apiv1.UpdateAgentsRequest)
				if len(m.ServerIds) != 1 || !m.AllowDowngrade || m.Version != "" {
					t.Errorf("request %v", m)
				}
			}},
		{name: "servers agent-update no target", args: []string{"servers", "agent-update"}, wantCode: exitUsage},
		{name: "servers agent-update bad version", args: []string{"servers", "agent-update", "web1", "--version", "../x"}, wantCode: exitUsage},
		{name: "clusters list", args: []string{"clusters", "list"}, wantOut: []string{"prod", "generic", "3"}},
		{name: "rollouts list", args: []string{"rollouts", "status", "--active"}, wantOut: []string{"patch-day", "running", "2/3"},
			check: func(t *testing.T, r *recorder) {
				if len(r.reqs["ListRollouts"].(*apiv1.ListRolloutsRequest).Statuses) != 4 {
					t.Error("active filter not sent")
				}
			}},
		{name: "rollout status", args: []string{"rollouts", "status", rolloutID}, wantOut: []string{"paused_on_failure", "dpkg lock"}},
		{name: "alerts list", args: []string{"alerts", "list"}, wantOut: []string{"disk full", "critical", "firing"},
			check: func(t *testing.T, r *recorder) {
				if len(r.reqs["ListAlerts"].(*apiv1.ListAlertsRequest).States) != 2 {
					t.Error("default states not sent")
				}
			}},
		{name: "alerts list bad state", args: []string{"alerts", "list", "--state", "on-fire"}, wantCode: exitUsage},
		{name: "alerts ack", args: []string{"alerts", "ack", alertValid, "--comment", "looking"}, wantOut: []string{"acknowledged"},
			check: func(t *testing.T, r *recorder) {
				if r.reqs["AcknowledgeAlert"].(*apiv1.AcknowledgeAlertRequest).Comment != "looking" {
					t.Error("comment not sent")
				}
			}},
		{name: "jobs watch", args: []string{"jobs", "watch", jobIDValid}, wantOut: []string{"[ 40%] downloading", "state: succeeded"}},
		{name: "jobs watch json", args: []string{"jobs", "watch", jobIDValid, "-o", "json"}, wantOut: []string{`"message":"downloading"`}},
		{name: "jobs watch failed", args: []string{"jobs", "watch", failedJobID}, wantCode: exitFailed, wantErr: []string{"failed"}},
		{name: "jobs watch bad id", args: []string{"jobs", "watch", "x"}, wantCode: exitUsage},
		{name: "k8s clusters list", args: []string{"k8s", "clusters", "list"}, wantOut: []string{"kube1", "online", "k3s", "3/3"}},
		{name: "kubeconfig get", args: []string{"kubeconfig", "get", "kube1", "--ttl", "2h"}, wantOut: []string{"token: " + kubeToken},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["CreateKubeconfig"].(*apiv1.CreateKubeconfigRequest)
				if m.ClusterId != k8sIDValid || m.TtlSeconds != 7200 {
					t.Errorf("request %v", m)
				}
			}},
		{name: "kubeconfig get exec", args: []string{"kubeconfig", "get", k8sIDValid, "--exec"},
			wantOut: []string{"client.authentication.k8s.io/v1", "/usr/local/bin/zenitdeck", "kube-credential", "/k8s/clusters/" + k8sIDValid, "zenitdeck-kube1-alice"},
			check: func(t *testing.T, r *recorder) {
				if r.count("CreateKubeconfig") != 0 {
					t.Error("exec kubeconfig must not create a token")
				}
			}},
		{name: "tokens list", args: []string{"tokens", "list", "--all"}, wantOut: []string{"ci", "readonly", "zdp_AbCdEf", "active"},
			check: func(t *testing.T, r *recorder) {
				if !r.reqs["ListTokens"].(*apiv1.ListAPITokensRequest).AllUsers {
					t.Error("all not sent")
				}
			}},
		{name: "tokens create", args: []string{"tokens", "create", "--name", "ci", "--role", "readonly", "--expires", "48h"}, wantOut: []string{"zdp_newsecret", "shown only once"},
			check: func(t *testing.T, r *recorder) {
				m := r.reqs["CreateToken"].(*apiv1.CreateAPITokenRequest)
				if m.Role != apiv1.Role_ROLE_READONLY || !m.ExpiresAt.AsTime().Equal(t0.Add(48*time.Hour)) {
					t.Errorf("request %v", m)
				}
			}},
		{name: "tokens create no name", args: []string{"tokens", "create"}, wantCode: exitUsage},
		{name: "tokens create bad role", args: []string{"tokens", "create", "--name", "x", "--role", "root"}, wantCode: exitUsage},
		{name: "tokens revoke", args: []string{"tokens", "revoke", tokenValid}, wantOut: []string{"revoked"}},
		{name: "tokens revoke unknown", args: []string{"tokens", "revoke", serverID}, wantCode: exitError, wantErr: []string{"not_found"}},
		{name: "unknown command", args: []string{"servers", "explode"}, wantCode: exitUsage, wantErr: []string{"unknown command"}},
		{name: "too many args", args: []string{"clusters", "list", "x"}, wantCode: exitUsage},
		{name: "bad output", args: []string{"clusters", "list", "-o", "yaml"}, wantCode: exitUsage},
		{name: "help", args: []string{"help"}, wantOut: []string{"kube-credential", "tokens create"}},
	}
	runCmdCases(t, srv, rec, tests)
}

// cmdCase is one CLI invocation against the fake panel.
type cmdCase struct {
	name       string
	args       []string
	wantCode   int
	wantOut    []string
	wantErr    []string
	notOut     []string
	check      func(t *testing.T, r *recorder)
	tokenInEnv bool
}

func runCmdCases(t *testing.T, srv *httptest.Server, rec *recorder, tests []cmdCase) {
	t.Helper()
	fp := security.Fingerprint(srv.Certificate().Raw)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			*rec = recorder{}
			te := newTestEnv(t)
			cfg := Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken}
			if tt.tokenInEnv {
				cfg.Token = ""
				te.vars[TokenEnv] = testToken
			}
			te.writeConfig(t, cfg)
			code := te.run(tt.args...)
			if code != tt.wantCode {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tt.wantCode, te.stdout, te.stderr)
			}
			for _, w := range tt.wantOut {
				if !strings.Contains(te.stdout.String(), w) {
					t.Errorf("stdout does not contain %q:\n%s", w, te.stdout)
				}
			}
			for _, w := range tt.notOut {
				if strings.Contains(te.stdout.String()+te.stderr.String(), w) {
					t.Errorf("output contains %q:\n%s\n%s", w, te.stdout, te.stderr)
				}
			}
			for _, w := range tt.wantErr {
				if !strings.Contains(te.stderr.String(), w) {
					t.Errorf("stderr does not contain %q:\n%s", w, te.stderr)
				}
			}
			if tt.check != nil {
				tt.check(t, rec)
			}
		})
	}
}

func TestTrustAndAuthErrors(t *testing.T) {
	srv, _ := newFakePanel(t)
	fp := security.Fingerprint(srv.Certificate().Raw)
	wrongFP := "sha256:" + strings.Repeat("ab", 32)
	tests := []struct {
		name    string
		cfg     Config
		env     map[string]string
		mode    os.FileMode
		want    int
		wantErr string
	}{
		{name: "pinned", cfg: Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken}, want: exitOK},
		{name: "wrong pin", cfg: Config{PanelURL: srv.URL, CAFingerprint: wrongFP, Token: testToken}, want: exitError, wantErr: "pinned fingerprint"},
		{name: "no pin, untrusted", cfg: Config{PanelURL: srv.URL, Token: testToken}, want: exitError, wantErr: "certificate"},
		{name: "wrong token", cfg: Config{PanelURL: srv.URL, CAFingerprint: fp, Token: "zdp_" + strings.Repeat("B", 43)}, want: exitError, wantErr: "unauthenticated"},
		{name: "env token wins", cfg: Config{PanelURL: srv.URL, CAFingerprint: fp, Token: "zdp_" + strings.Repeat("B", 43)},
			env: map[string]string{TokenEnv: testToken}, want: exitOK},
		{name: "no token", cfg: Config{PanelURL: srv.URL, CAFingerprint: fp}, want: exitError, wantErr: "no API token"},
		{name: "http url", cfg: Config{PanelURL: "http://deck.example.org", Token: testToken}, want: exitError, wantErr: "https"},
		{name: "world readable config", cfg: Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken}, mode: 0o644, want: exitError, wantErr: "chmod 600"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEnv(t)
			for k, v := range tt.env {
				te.vars[k] = v
			}
			// Write without validation to test invalid configurations too.
			p := filepath.Join(te.dir, "config", "zenitdeck", "config.json")
			b, _ := json.Marshal(tt.cfg)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			mode := tt.mode
			if mode == 0 {
				mode = 0o600
			}
			if err := os.WriteFile(p, b, mode); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(p, mode)
			code := te.run("whoami")
			if code != tt.want {
				t.Fatalf("exit %d, want %d: %s", code, tt.want, te.stderr)
			}
			if tt.wantErr != "" && !strings.Contains(te.stderr.String(), tt.wantErr) {
				t.Fatalf("stderr %q does not contain %q", te.stderr, tt.wantErr)
			}
		})
	}
}

func TestLogin(t *testing.T) {
	srv, _ := newFakePanel(t)
	fp := security.Fingerprint(srv.Certificate().Raw)
	tests := []struct {
		name      string
		args      []string
		stdin     string
		env       map[string]string
		want      int
		wantToken string // stored token
	}{
		{name: "token from stdin", args: []string{"--token-stdin"}, stdin: testToken + "\n", want: exitOK, wantToken: testToken},
		{name: "prompt fallback", stdin: testToken + "\n", want: exitOK, wantToken: testToken},
		{name: "no store", args: []string{"--token-stdin", "--no-store-token"}, stdin: testToken, want: exitOK},
		{name: "env token is not stored", env: map[string]string{TokenEnv: testToken}, want: exitOK},
		{name: "not a token", args: []string{"--token-stdin"}, stdin: "hunter2", want: exitError},
		{name: "rejected token", args: []string{"--token-stdin"}, stdin: "zdp_" + strings.Repeat("C", 43), want: exitError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEnv(t)
			te.env.Stdin = strings.NewReader(tt.stdin)
			for k, v := range tt.env {
				te.vars[k] = v
			}
			args := append([]string{"login", "--panel", srv.URL, "--ca-fingerprint", fp}, tt.args...)
			code := te.run(args...)
			if code != tt.want {
				t.Fatalf("exit %d, want %d: %s", code, tt.want, te.stderr)
			}
			p := filepath.Join(te.dir, "config", "zenitdeck", "config.json")
			st, err := os.Stat(p)
			if tt.want != exitOK {
				if err == nil {
					t.Fatal("configuration written after failed login")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("mode %v", st.Mode())
			}
			cfg, err := LoadConfig(p)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Token != tt.wantToken || cfg.PanelURL != srv.URL || cfg.CAFingerprint != fp {
				t.Fatalf("config %+v", cfg)
			}
			if !strings.Contains(te.stdout.String(), "alice") {
				t.Fatalf("stdout %s", te.stdout)
			}
		})
	}
}

func TestExecCredentialGolden(t *testing.T) {
	got, err := renderExecCredential(kubeToken, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "execcredential.golden.json")
	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestKubeCredential(t *testing.T) {
	srv, rec := newFakePanel(t)
	fp := security.Fingerprint(srv.Certificate().Raw)
	te := newTestEnv(t)
	te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
	golden, err := os.ReadFile(filepath.Join("testdata", "execcredential.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name        string
		args        []string
		now         time.Time
		wantCreates int
	}{
		{"first call creates a token", []string{"--cluster", k8sIDValid}, t0, 1},
		{"cached", []string{"--cluster", k8sIDValid}, t0.Add(30 * time.Minute), 1},
		{"renewed shortly before expiry", []string{"--cluster", k8sIDValid}, t0.Add(59 * time.Minute), 2},
		{"no cache", []string{"--cluster", k8sIDValid, "--no-cache"}, t0, 3},
	}
	for _, st := range steps {
		te.env.Now = func() time.Time { return st.now }
		if code := te.run(append([]string{"kube-credential"}, st.args...)...); code != exitOK {
			t.Fatalf("%s: exit %d: %s", st.name, code, te.stderr)
		}
		if rec.count("CreateKubeconfig") != st.wantCreates {
			t.Fatalf("%s: creates = %d, want %d", st.name, rec.count("CreateKubeconfig"), st.wantCreates)
		}
		var ec ExecCredential
		if err := json.Unmarshal(te.stdout.Bytes(), &ec); err != nil {
			t.Fatalf("%s: %v: %s", st.name, err, te.stdout)
		}
		if ec.APIVersion != execCredentialAPIVersion || ec.Kind != "ExecCredential" || ec.Status.Token != kubeToken {
			t.Fatalf("%s: %+v", st.name, ec)
		}
		if st.now.Equal(t0) && !bytes.Equal(te.stdout.Bytes(), golden) {
			t.Fatalf("%s: output differs from golden file:\n%s", st.name, te.stdout)
		}
	}
	// The cache is private and bound to the API token.
	p := filepath.Join(te.dir, "cache", "zenitdeck", "kube-credential", k8sIDValid+".json")
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache file: %v %v", fi, err)
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), testToken) {
		t.Fatal("API token stored in the credential cache")
	}
	if code := te.run("kube-credential", "--cluster", k8sIDValid, "--ttl", "1m"); code != exitUsage {
		t.Fatalf("short ttl: exit %d", code)
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"minimal", Config{PanelURL: "https://deck.example.org"}, false},
		{"with port and slash", Config{PanelURL: "https://deck.example.org:8443/"}, false},
		{"missing url", Config{}, true},
		{"http", Config{PanelURL: "http://deck.example.org"}, true},
		{"path", Config{PanelURL: "https://deck.example.org/x"}, true},
		{"userinfo", Config{PanelURL: "https://a:b@deck.example.org"}, true},
		{"bad token", Config{PanelURL: "https://deck.example.org", Token: "zdk_x"}, true},
		{"bad fingerprint", Config{PanelURL: "https://deck.example.org", CAFingerprint: "sha1:abc"}, true},
		{"uppercase fingerprint", Config{PanelURL: "https://deck.example.org", CAFingerprint: "SHA256:" + strings.Repeat("AB", 32)}, false},
		{"relative ca file", Config{PanelURL: "https://deck.example.org", CAFile: "ca.pem"}, true},
		{"bad timeout", Config{PanelURL: "https://deck.example.org", Timeout: "forever"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
