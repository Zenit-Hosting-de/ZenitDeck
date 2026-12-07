package containers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestValidators(t *testing.T) {
	tests := []struct {
		name string
		fn   func(string) error
		in   string
		ok   bool
	}{
		{"id hex", ValidateContainerID, "4f1c2a9e0b7d", true},
		{"id name", ValidateContainerID, "web_app-1.prod", true},
		{"id empty", ValidateContainerID, "", false},
		{"id slash", ValidateContainerID, "a/b", false},
		{"id dotdot", ValidateContainerID, "../x", false},
		{"id query", ValidateContainerID, "a?b", false},
		{"id leading dash", ValidateContainerID, "-a", false},
		{"id too long", ValidateContainerID, strings.Repeat("a", 129), false},

		{"ref simple", ValidateImageRef, "nginx", true},
		{"ref tag", ValidateImageRef, "nginx:1.27-alpine", true},
		{"ref registry port", ValidateImageRef, "registry.example.com:5000/team/app:v1", true},
		{"ref digest", ValidateImageRef, "ghcr.io/a/b@sha256:" + strings.Repeat("a", 64), true},
		{"ref image id", ValidateImageRef, "sha256:" + strings.Repeat("b", 64), true},
		{"ref short id", ValidateImageRef, "0123456789ab", true},
		{"ref uppercase path", ValidateImageRef, "Nginx", false},
		{"ref space", ValidateImageRef, "nginx latest", false},
		{"ref query", ValidateImageRef, "nginx?x=1", false},
		{"ref dotdot", ValidateImageRef, "../nginx", false},
		{"ref bad digest", ValidateImageRef, "nginx@sha256:xyz", false},
		{"ref too long", ValidateImageRef, strings.Repeat("a", 256), false},
		{"pull id refused", ValidatePullRef, strings.Repeat("b", 64), false},
		{"pull ok", ValidatePullRef, "docker.io/library/redis:7", true},

		{"platform empty", ValidatePlatform, "", true},
		{"platform", ValidatePlatform, "linux/arm64/v8", true},
		{"platform bad", ValidatePlatform, "linux arm64", false},

		{"project", ValidateProject, "web-shop_2", true},
		{"project upper", ValidateProject, "Web", false},
		{"project dot", ValidateProject, "a.b", false},
		{"project traversal", ValidateProject, "..", false},
		{"project empty", ValidateProject, "", false},
		{"project long", ValidateProject, strings.Repeat("a", 64), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.fn(tt.in); (err == nil) != tt.ok {
				t.Fatalf("%q: err = %v, want ok=%v", tt.in, err, tt.ok)
			}
		})
	}
}

func TestValidateEnv(t *testing.T) {
	e := func(n, v string) *agentv1.ComposeEnvEntry { return &agentv1.ComposeEnvEntry{Name: n, Value: v} }
	tests := []struct {
		name string
		env  []*agentv1.ComposeEnvEntry
		ok   bool
	}{
		{"ok", []*agentv1.ComposeEnvEntry{e("DB_PASSWORD", `s3cr3t"$x`), e("_A", "")}, true},
		{"bad name", []*agentv1.ComposeEnvEntry{e("1A", "x")}, false},
		{"name with dash", []*agentv1.ComposeEnvEntry{e("A-B", "x")}, false},
		{"duplicate", []*agentv1.ComposeEnvEntry{e("A", "1"), e("A", "2")}, false},
		{"newline", []*agentv1.ComposeEnvEntry{e("A", "x\nB=y")}, false},
		{"quote", []*agentv1.ComposeEnvEntry{e("A", "it's")}, false},
		{"nul", []*agentv1.ComposeEnvEntry{e("A", "a\x00")}, false},
		{"too long", []*agentv1.ComposeEnvEntry{e("A", strings.Repeat("x", MaxEnvValueBytes+1))}, false},
		{"too many", []*agentv1.ComposeEnvEntry{e("A", ""), e("B", ""), e("C", "")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateEnv(tt.env, 2+boolInt(tt.ok))
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
			if err != nil && strings.Contains(err.Error(), "s3cr3t") {
				t.Fatal("error leaks value")
			}
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestValidateAction(t *testing.T) {
	f := newFakeEngine(t)
	s := newTestService(t, f, nil, func(c *Config) { c.Protected.ComposeProjects = []string{"infra"} })
	ca := func(a *agentv1.ContainerAction) *agentv1.ContainerAction { return a }
	tests := []struct {
		name    string
		a       *agentv1.ContainerAction
		wantErr string
	}{
		{"detect", ca(&agentv1.ContainerAction{Op: &agentv1.ContainerAction_Detect{Detect: &agentv1.ContainerDetect{}}}), ""},
		{"no op", &agentv1.ContainerAction{}, "without operation"},
		{"control ok", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Control{Control: &agentv1.ControlContainer{Id: "web", Op: agentv1.ContainerOperation_CONTAINER_OPERATION_STOP, TimeoutSeconds: 30}}}, ""},
		{"control unspecified", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Control{Control: &agentv1.ControlContainer{Id: "web"}}}, "unspecified"},
		{"control unknown op", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Control{Control: &agentv1.ControlContainer{Id: "web", Op: 99}}}, "unknown"},
		{"control timeout", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Control{Control: &agentv1.ControlContainer{Id: "web", Op: 2, TimeoutSeconds: 601}}}, "timeout"},
		{"control bad id", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Control{Control: &agentv1.ControlContainer{Id: "../x", Op: 1}}}, "invalid container id"},
		{"pull bad platform", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_PullImage{PullImage: &agentv1.PullImage{Ref: "nginx", Platform: "x"}}}, "platform"},
		{"compose up ok", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeUp{ComposeUp: &agentv1.ComposeUp{Project: "web", ComposeYaml: `{"services":{"a":{"image":"nginx"}}}`}}}, ""},
		{"compose up policy", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeUp{ComposeUp: &agentv1.ComposeUp{Project: "web", ComposeYaml: `{"services":{"a":{"image":"nginx","privileged":true}}}`}}}, "privileged"},
		{"compose up too large", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeUp{ComposeUp: &agentv1.ComposeUp{Project: "web", ComposeYaml: strings.Repeat(" ", DefaultMaxComposeBytes+1)}}}, "too large"},
		{"compose up protected", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeUp{ComposeUp: &agentv1.ComposeUp{Project: "infra", ComposeYaml: `{"services":{}}`}}}, "protected"},
		{"compose down protected", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeDown{ComposeDown: &agentv1.ComposeDown{Project: "infra"}}}, "protected"},
		{"compose ps bad", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposePs{ComposePs: &agentv1.ComposePs{Project: "A"}}}, "invalid compose project"},
		{"stats too many", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Stats{Stats: &agentv1.ContainerStatsQuery{Ids: make([]string, MaxStatsIDs+1)}}}, "at most"},
		{"logs tail", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Logs{Logs: &agentv1.ContainerLogs{Id: "a", Tail: MaxLogTail + 1}}}, "tail"},
		{"logs since invalid", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Logs{Logs: &agentv1.ContainerLogs{Id: "a", Since: &timestamppb.Timestamp{Nanos: -1}}}}, "since"},
		{"exec ok", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: "a", Cmd: []string{"/bin/sh", "-c", "echo $HOME; ls"}, Tty: true, User: "1000:1000", Workdir: "/app"}}}, ""},
		{"exec no cmd", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: "a"}}}, "cmd"},
		{"exec nul", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: "a", Cmd: []string{"sh", "a\x00"}}}}, "cmd[1]"},
		{"exec bad user", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: "a", Cmd: []string{"sh"}, User: "root;id"}}}, "user"},
		{"exec relative workdir", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: "a", Cmd: []string{"sh"}, Workdir: "app"}}}, "workdir"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.ValidateAction(tt.a)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr string
	}{
		{"defaults", func(*Config) {}, ""},
		{"podman", func(c *Config) {
			c.Runtime = RuntimePodman
			c.SocketPath = "/run/podman/podman.sock"
			c.ComposeCommand = []string{"/usr/bin/podman", "compose"}
		}, ""},
		{"bad runtime", func(c *Config) { c.Runtime = "lxc" }, "runtime"},
		{"relative socket", func(c *Config) { c.SocketPath = "docker.sock" }, "socket_path"},
		{"compose dir root", func(c *Config) { c.ComposeDir = "/" }, "compose_dir"},
		{"compose cmd shell", func(c *Config) { c.ComposeCommand = []string{"sh", "-c", "docker compose"} }, "compose_command[2]"},
		{"compose cmd bad name", func(c *Config) { c.ComposeCommand = []string{"docker;rm"} }, "compose_command[0]"},
		{"bind root slash", func(c *Config) { c.ComposePolicy.AllowedBindRoots = []string{"/"} }, "allowed_bind_roots"},
		{"bind root relative", func(c *Config) { c.ComposePolicy.AllowedBindRoots = []string{"srv"} }, "allowed_bind_roots"},
		{"bad capability", func(c *Config) { c.ComposePolicy.AllowedCapabilities = []string{"net admin"} }, "allowed_capabilities"},
		{"bad protected label", func(c *Config) { c.Protected.Labels = []string{"=x"} }, "protected.labels"},
		{"bad protected pattern", func(c *Config) { c.Protected.Names = []string{"["} }, "protected.names"},
		{"bad protected project", func(c *Config) { c.Protected.ComposeProjects = []string{"A"} }, "protected.compose_projects"},
		{"compose too small", func(c *Config) { c.MaxComposeBytes = 10 }, "max_compose_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{}
			tt.mod(&c)
			err := c.WithDefaults().Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestCheckComposeHostPathsSymlinks: bind sources and project files are
// checked again after resolving symlinks, so a symlink planted by a
// container cannot redirect a later bind mount to a protected host path.
func TestCheckComposeHostPathsSymlinks(t *testing.T) {
	base := t.TempDir()
	mk := func(p string) string {
		t.Helper()
		full := filepath.Join(base, p)
		if err := os.MkdirAll(full, 0o700); err != nil {
			t.Fatal(err)
		}
		return full
	}
	link := func(target, p string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(base, p)); err != nil {
			t.Fatal(err)
		}
	}
	project := mk("compose/shop")
	mk("compose/other")
	etc := mk("etc")
	mk("outside")
	srv := mk("srv")
	mk("srv/data")
	if err := os.WriteFile(filepath.Join(etc, "shadow"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link(etc, "compose/shop/evil")                           // project dir -> denied dir
	link(filepath.Join(base, "outside"), "srv/escape")       // allowed root -> outside
	link(etc, "srv/linkdir")                                 // symlinked parent dir
	link(filepath.Join(etc, "shadow"), "compose/shop/.env2") // env_file -> denied file
	link(filepath.Join(base, "compose/other"), "srv/neighbor")
	link(filepath.Join(base, "missing"), "srv/dangling")
	link(filepath.Join(srv, "data"), "compose/shop/data") // project -> allowed root

	pol := ComposePolicy{AllowedBindRoots: []string{srv}, DeniedHostPaths: []string{etc}}
	sock := filepath.Join(base, "docker.sock")
	tests := []struct {
		name   string
		volume string
		extra  string // additional service keys (JSON)
		ok     bool
	}{
		{name: "symlink in project dir to denied dir", volume: "./evil:/x"},
		{name: "symlink under allowed root pointing outside", volume: srv + "/escape:/x"},
		{name: "symlinked parent dir", volume: srv + "/linkdir/sub:/x"},
		{name: "symlink to another project", volume: srv + "/neighbor:/x"},
		{name: "dangling symlink", volume: srv + "/dangling:/x"},
		{name: "env_file symlink to denied file", volume: srv + "/data:/x", extra: `,"env_file":".env2"`},
		{name: "plain directory below allowed root", volume: srv + "/data:/x", ok: true},
		{name: "missing path below allowed root", volume: srv + "/data/new/dir:/x", ok: true},
		{name: "project dir itself", volume: ".:/x", ok: true},
		{name: "project symlink into allowed root", volume: "./data:/x", ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := `{"services":{"web":{"image":"nginx","volumes":["` + tt.volume + `"]` + tt.extra + `}}}`
			// The lexical check alone accepts every case.
			if err := CheckComposePolicy([]byte(doc), pol, project, sock); err != nil {
				t.Fatalf("lexical check: %v", err)
			}
			err := CheckComposeHostPaths([]byte(doc), pol, project, sock)
			if tt.ok {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			var pe *PolicyError
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want a policy error", err)
			}
		})
	}
}
