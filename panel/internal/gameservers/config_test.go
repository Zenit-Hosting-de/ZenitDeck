package gameservers

import (
	"strings"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"defaults", func(*Config) {}, ""},
		{"zero values get defaults", func(c *Config) { *c = Config{Enabled: true} }, ""},
		{"interval too short", func(c *Config) { c.UpdateCheck.Interval = jobs.Duration{Duration: time.Minute} }, "update_check.interval"},
		{"action timeout too long", func(c *Config) { c.ActionTimeout = jobs.Duration{Duration: time.Hour} }, "action_timeout"},
		{"ticket ttl too long", func(c *Config) { c.Console.TicketTTL = jobs.Duration{Duration: time.Hour} }, "console.ticket_ttl"},
		{"max instances", func(c *Config) { c.MaxInstancesPerServer = 5000 }, "max_instances_per_server"},
		{"command bytes", func(c *Config) { c.Console.MaxCommandBytes = 8 }, "console.max_command_bytes"},
		{"tail default above max", func(c *Config) { c.Console.TailMax = 10; c.Console.TailDefault = 20 }, "console.tail_default"},
		{"min role", func(c *Config) { c.Console.MinRole = "readonly" }, "min_role"},
		{"relative template dir", func(c *Config) { c.TemplateDir = "templates" }, "template_dir"},
		{"unclean template dir", func(c *Config) { c.TemplateDir = "/etc/zd/../x" }, "template_dir"},
		{"absolute template dir", func(c *Config) { c.TemplateDir = "/etc/zenitdeck/gameservers" }, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mutate(&c)
			c.ApplyDefaults()
			err := c.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}

func TestConsoleMinRole(t *testing.T) {
	tests := []struct {
		role string
		want auth.Role
		err  bool
	}{
		{"operator", auth.RoleOperator, false},
		{"admin", auth.RoleAdmin, false},
		{"root", 0, true},
	}
	for _, tc := range tests {
		c := DefaultConfig()
		c.Console.MinRole = tc.role
		got, err := c.ConsoleMinRole()
		if (err != nil) != tc.err || (!tc.err && got != tc.want) {
			t.Errorf("%s: %v %v", tc.role, got, err)
		}
	}
}

func TestStatusOf(t *testing.T) {
	tests := []struct {
		in   agentv1.GameserverRunState
		want string
	}{
		{agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING, StatusRunning},
		{agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPED, StatusStopped},
		{agentv1.GameserverRunState_GAMESERVER_RUN_STATE_FAILED, StatusFailed},
		{agentv1.GameserverRunState_GAMESERVER_RUN_STATE_NOT_INSTALLED, StatusNotInstalled},
		{agentv1.GameserverRunState_GAMESERVER_RUN_STATE_UNSPECIFIED, StatusUnknown},
	}
	for _, tc := range tests {
		if got := StatusOf(tc.in); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPublicFromAgentDropsSecrets(t *testing.T) {
	cat, err := gamecatalog.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	tpl, ok := cat.Get("minecraft-java")
	if !ok {
		t.Fatal("template missing")
	}
	pub, keys := publicFromAgent(tpl, &agentv1.GameserverInstance{
		Settings:   map[string]string{"motd": "hi", "rcon_password": "leaked", "unknown": "x"},
		SecretKeys: []string{"rcon_password", "motd"},
	})
	if pub["motd"] != "hi" || len(pub) != 1 {
		t.Fatalf("public %v", pub)
	}
	if len(keys) != 1 || keys[0] != "rcon_password" {
		t.Fatalf("keys %v", keys)
	}
}

func TestLastLines(t *testing.T) {
	tests := []struct {
		in   string
		n    int
		want string
	}{
		{"a\nb\nc\n", 2, "b\nc"},
		{"a", 5, "a"},
		{"", 1, ""},
	}
	for _, tc := range tests {
		if got := lastLines(tc.in, tc.n); got != tc.want {
			t.Errorf("%q/%d: %q", tc.in, tc.n, got)
		}
	}
}
