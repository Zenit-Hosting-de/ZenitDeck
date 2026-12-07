package terminal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr string
	}{
		{"defaults", func(*Config) {}, ""},
		{"idle too small", func(c *Config) { c.IdleTimeoutSeconds = 5 }, "idle_timeout_seconds"},
		{"max duration too large", func(c *Config) { c.MaxDurationSeconds = 8 * 86400 }, "max_duration_seconds"},
		{"grace", func(c *Config) { c.KillGraceSeconds = 61 }, "kill_grace_seconds"},
		{"chunk", func(c *Config) { c.OutputChunkBytes = 100 }, "output_chunk_bytes"},
		{"flush", func(c *Config) { c.FlushMillis = 5000 }, "flush_millis"},
		{"path relative", func(c *Config) { c.Path = "/usr/bin:bin" }, "path"},
		{"path injection", func(c *Config) { c.Path = "/usr/bin;rm" }, "path"},
		{"term", func(c *Config) { c.DefaultTerm = "xterm 256" }, "default_term"},
		{"passwd relative", func(c *Config) { c.PasswdFile = "etc/passwd" }, "passwd_file"},
		{"shells unclean", func(c *Config) { c.ShellsFile = "/etc/../etc/shells" }, "shells_file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{}.WithDefaults()
			tt.mod(&c)
			err := c.Validate()
			checkErr(t, err, tt.wantErr)
		})
	}
}

func TestConfigDefaults(t *testing.T) {
	c := Config{}.WithDefaults()
	if c.OutputChunkBytes != 32*1024 || c.FlushMillis != 20 || c.PasswdFile != "/etc/passwd" || c.ShellsFile != "/etc/shells" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if !slices.Equal(DefaultAllowedUsers(), []string{"root"}) {
		t.Fatalf("default allowed users: %v", DefaultAllowedUsers())
	}
}

func TestValidateAllowedUsers(t *testing.T) {
	tests := []struct {
		name    string
		users   []string
		wantErr string
	}{
		{"default", []string{"root"}, ""},
		{"empty denies all", nil, ""},
		{"several", []string{"root", "deploy", "web-admin", "_svc"}, ""},
		{"uppercase", []string{"Root"}, "terminal_users[0]"},
		{"space", []string{"root", "a b"}, "terminal_users[1]"},
		{"too long", []string{strings.Repeat("a", 33)}, "terminal_users[0]"},
		{"empty name", []string{""}, "terminal_users[0]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkErr(t, ValidateAllowedUsers(tt.users), tt.wantErr)
		})
	}
}

func TestValidateOpen(t *testing.T) {
	allowed := []string{"root", "deploy"}
	tests := []struct {
		name    string
		open    *agentv1.TerminalOpen
		wantErr string
	}{
		{"nil", nil, "missing terminal_open"},
		{"defaults", &agentv1.TerminalOpen{}, ""},
		{"full", &agentv1.TerminalOpen{Cols: 200, Rows: 50, LoginUser: "deploy", Shell: "/bin/bash",
			Env: map[string]string{"TERM": "xterm-256color", "LANG": "de_DE.UTF-8", "LC_ALL": "C.UTF-8"}}, ""},
		{"cols too large", &agentv1.TerminalOpen{Cols: 1001}, "cols/rows"},
		{"rows too large", &agentv1.TerminalOpen{Rows: 5000}, "cols/rows"},
		{"user not allowed", &agentv1.TerminalOpen{LoginUser: "nobody"}, "not allowed by the local policy"},
		{"user invalid", &agentv1.TerminalOpen{LoginUser: "../root"}, "not a valid user name"},
		{"user injection", &agentv1.TerminalOpen{LoginUser: "root;id"}, "not a valid user name"},
		{"shell relative", &agentv1.TerminalOpen{Shell: "bash"}, "shell"},
		{"shell with args", &agentv1.TerminalOpen{Shell: "/bin/sh -c id"}, "shell"},
		{"env not allowed", &agentv1.TerminalOpen{Env: map[string]string{"LD_PRELOAD": "/tmp/x.so"}}, "LD_PRELOAD"},
		{"env path not allowed", &agentv1.TerminalOpen{Env: map[string]string{"PATH": "/tmp"}}, "PATH"},
		{"env lowercase lc", &agentv1.TerminalOpen{Env: map[string]string{"lc_all": "C"}}, "lc_all"},
		{"env value space", &agentv1.TerminalOpen{Env: map[string]string{"TERM": "xterm 256"}}, "env TERM"},
		{"env value newline", &agentv1.TerminalOpen{Env: map[string]string{"LANG": "C\nX=1"}}, "env LANG"},
		{"env value empty", &agentv1.TerminalOpen{Env: map[string]string{"LANG": ""}}, "env LANG"},
		{"env value too long", &agentv1.TerminalOpen{Env: map[string]string{"LANG": strings.Repeat("a", 129)}}, "env LANG"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkErr(t, ValidateOpen(tt.open, allowed), tt.wantErr)
		})
	}
	t.Run("root not in allowlist", func(t *testing.T) {
		checkErr(t, ValidateOpen(&agentv1.TerminalOpen{}, []string{"deploy"}), "not allowed")
	})
	t.Run("too many env", func(t *testing.T) {
		env := map[string]string{}
		for i := range MaxEnv + 1 {
			env["LC_"+strings.Repeat("A", i+1)] = "C"
		}
		checkErr(t, ValidateOpen(&agentv1.TerminalOpen{Env: env}, allowed), "at most")
	})
}

func TestValidResize(t *testing.T) {
	tests := []struct {
		cols, rows uint32
		want       bool
	}{
		{80, 24, true}, {1, 1, true}, {1000, 1000, true}, {0, 24, false}, {80, 0, false}, {1001, 24, false},
	}
	for _, tt := range tests {
		if got := validResize(&agentv1.StreamResize{Cols: tt.cols, Rows: tt.rows}); got != tt.want {
			t.Errorf("validResize(%d,%d) = %v", tt.cols, tt.rows, got)
		}
	}
}

// accountFiles writes passwd, group and shells files and returns a config
// using them.
func accountFiles(t *testing.T, passwd, group, shells string) Config {
	t.Helper()
	dir := t.TempDir()
	c := Config{
		PasswdFile: filepath.Join(dir, "passwd"),
		GroupFile:  filepath.Join(dir, "group"),
		ShellsFile: filepath.Join(dir, "shells"),
	}.WithDefaults()
	for p, data := range map[string]string{c.PasswdFile: passwd, c.GroupFile: group, c.ShellsFile: shells} {
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestResolve(t *testing.T) {
	passwd := "# comment\nroot:x:0:0:root:/root:/bin/bash\n" +
		"deploy:x:1000:1000::/home/deploy:/bin/sh\n" +
		"svc:x:998:998::relative:/usr/sbin/nologin\n" +
		"broken:x:abc:1::/:/bin/sh\n"
	group := "root:x:0:\nsudo:x:27:deploy,other\ndocker:x:999:deploy\nwheel:x:10:other\nbad:x:zz:deploy\n"
	shells := "# /etc/shells\n/bin/sh\n/bin/bash\n"
	cfg := accountFiles(t, passwd, group, shells)

	tests := []struct {
		name       string
		user       string
		shell      string
		wantErr    string
		wantShell  string
		wantGroups []uint32
		wantHome   string
	}{
		{"root login shell", "root", "", "", "/bin/bash", []uint32{0}, "/root"},
		{"deploy groups", "deploy", "", "", "/bin/sh", []uint32{27, 999, 1000}, "/home/deploy"},
		{"explicit shell", "deploy", "/bin/bash", "", "/bin/bash", []uint32{27, 999, 1000}, "/home/deploy"},
		{"unknown user", "ghost", "", "unknown user", "", nil, ""},
		{"login shell not listed", "svc", "", "not listed", "", nil, ""},
		{"explicit shell not listed", "root", "/usr/bin/zsh", "not listed", "", nil, ""},
		{"shell not clean", "root", "/bin/../bin/sh", "not a clean absolute path", "", nil, ""},
		{"relative home becomes /", "svc", "/bin/sh", "", "/bin/sh", []uint32{998}, "/"},
		{"broken entry", "broken", "", "invalid uid", "", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acc, err := Resolve(cfg, tt.user, tt.shell)
			checkErr(t, err, tt.wantErr)
			if err != nil {
				return
			}
			if acc.Shell != tt.wantShell || acc.Home != tt.wantHome || !slices.Equal(acc.Groups, tt.wantGroups) {
				t.Fatalf("got %+v", acc)
			}
		})
	}

	t.Run("missing passwd file", func(t *testing.T) {
		c := cfg
		c.PasswdFile = filepath.Join(t.TempDir(), "none")
		checkErr(t, func() error { _, err := Resolve(c, "root", ""); return err }(), "read passwd")
	})
	t.Run("unknown user is ErrUnknownUser", func(t *testing.T) {
		_, err := Resolve(cfg, "ghost", "")
		if !errors.Is(err, ErrUnknownUser) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		users   []string
		wantErr string
	}{
		{"defaults", Config{}, DefaultAllowedUsers(), ""},
		{"bad users", Config{}, []string{"ROOT"}, "terminal_users"},
		{"bad config", Config{FlushMillis: -1}, nil, "flush_millis"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.cfg, tt.users, nil)
			checkErr(t, err, tt.wantErr)
		})
	}
}

func TestRegisterAndActionHandler(t *testing.T) {
	cfg := accountFiles(t, "root:x:0:0:root:/root:/bin/sh\nnobody:x:65534:65534::/nonexistent:/usr/sbin/nologin\n", "", "/bin/sh\n")
	term, err := New(cfg, []string{"root", "nobody"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := actions.NewDispatcher()
	m, err := streams.NewManager(streams.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	term.Register(d, m) // panics on an unknown kind or duplicate purpose
	h, ok := d.Lookup(Kind)
	if !ok {
		t.Fatal("terminal_open not registered")
	}
	if h.Capability() != config.CapabilityTerminal {
		t.Fatalf("capability %q", h.Capability())
	}
	if (config.Policy{Terminal: false}).Allows(h.Capability()) {
		t.Fatal("policy without terminal must deny")
	}

	tests := []struct {
		name    string
		open    *agentv1.TerminalOpen
		wantErr string
	}{
		{"root", &agentv1.TerminalOpen{Cols: 80, Rows: 24}, ""},
		{"nologin shell", &agentv1.TerminalOpen{LoginUser: "nobody"}, "not listed"},
		{"nobody explicit shell", &agentv1.TerminalOpen{LoginUser: "nobody", Shell: "/bin/sh"}, ""},
		{"not allowed", &agentv1.TerminalOpen{LoginUser: "daemon"}, "not allowed"},
		{"missing", nil, "missing terminal_open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := &agentv1.ActionEnvelope{ActionId: "a1"}
			if tt.open != nil {
				env.Action = &agentv1.ActionEnvelope_TerminalOpen{TerminalOpen: tt.open}
			}
			checkErr(t, h.Validate(env), tt.wantErr)
		})
	}

	if _, err := h.Execute(context.Background(), &agentv1.ActionEnvelope{}, nil); !errors.Is(err, ErrStreamOnly) {
		t.Fatalf("Execute: %v", err)
	}
}

func checkErr(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("unexpected error: %v", err)
	case want != "" && err == nil:
		t.Fatalf("expected error containing %q", want)
	case want != "" && !strings.Contains(err.Error(), want):
		t.Fatalf("error %q does not contain %q", err, want)
	}
}
