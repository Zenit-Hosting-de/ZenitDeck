package clustertools

import (
	"context"
	"errors"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var update = flag.Bool("update", false, "update golden files")

func goldenConfig() *agentv1.KeepalivedConfig {
	return &agentv1.KeepalivedConfig{
		RouterId: "lb1",
		Instances: []*agentv1.VrrpInstance{
			{
				Name: "VI_WEB", State: "MASTER", Interface: "eth0", VirtualRouterId: 51, Priority: 150, AdvertInt: 1,
				AuthPass: "Xy7-?_aB", VirtualIpaddresses: []string{"192.0.2.10/24", "192.0.2.11"},
				UnicastSrcIp: "192.0.2.2", UnicastPeers: []string{"192.0.2.3", "192.0.2.4"}, TrackInterfaces: []string{"eth1"},
			},
			{
				Name: "VI_DB6", State: "BACKUP", Interface: "bond0.20", VirtualRouterId: 52, Priority: 100,
				Nopreempt: true, VirtualIpaddresses: []string{"2001:db8::10/64"},
			},
		},
	}
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run with -update)", err)
	}
	if string(want) != string(got) {
		t.Fatalf("%s mismatch:\n--- want\n%s\n--- got\n%s", name, want, got)
	}
}

func TestRenderKeepalivedGolden(t *testing.T) {
	tests := []struct {
		golden string
		mask   bool
	}{
		{"keepalived.golden.conf", false},
		{"keepalived.masked.golden.conf", true},
	}
	for _, tt := range tests {
		t.Run(tt.golden, func(t *testing.T) {
			got, err := RenderKeepalived(goldenConfig(), 16, tt.mask)
			if err != nil {
				t.Fatal(err)
			}
			checkGolden(t, tt.golden, got)
			if tt.mask && strings.Contains(string(got), "Xy7-?_aB") {
				t.Fatal("masked render contains auth_pass")
			}
		})
	}
}

func TestRenderKeepalivedInjection(t *testing.T) {
	tests := []struct {
		name string
		mod  func(k *agentv1.KeepalivedConfig)
	}{
		{"router_id newline", func(k *agentv1.KeepalivedConfig) { k.RouterId = "lb1\n}\nglobal_defs {" }},
		{"router_id space", func(k *agentv1.KeepalivedConfig) { k.RouterId = "lb1 script" }},
		{"name brace", func(k *agentv1.KeepalivedConfig) { k.Instances[0].Name = "VI}" }},
		{"name newline", func(k *agentv1.KeepalivedConfig) { k.Instances[0].Name = "VI\nvrrp_script x {" }},
		{"state lowercase", func(k *agentv1.KeepalivedConfig) { k.Instances[0].State = "master" }},
		{"state injection", func(k *agentv1.KeepalivedConfig) { k.Instances[0].State = "MASTER\n notify /bin/sh" }},
		{"interface space", func(k *agentv1.KeepalivedConfig) { k.Instances[0].Interface = "eth0 }" }},
		{"interface too long", func(k *agentv1.KeepalivedConfig) { k.Instances[0].Interface = "abcdefghijklmnop" }},
		{"auth_pass brace", func(k *agentv1.KeepalivedConfig) { k.Instances[0].AuthPass = "a}b" }},
		{"auth_pass newline", func(k *agentv1.KeepalivedConfig) { k.Instances[0].AuthPass = "a\nb" }},
		{"auth_pass quote", func(k *agentv1.KeepalivedConfig) { k.Instances[0].AuthPass = `a"b` }},
		{"auth_pass comment", func(k *agentv1.KeepalivedConfig) { k.Instances[0].AuthPass = "a!b" }},
		{"auth_pass too long", func(k *agentv1.KeepalivedConfig) { k.Instances[0].AuthPass = "123456789" }},
		{"auth_pass non-ascii", func(k *agentv1.KeepalivedConfig) { k.Instances[0].AuthPass = "pässwd" }},
		{"vip newline", func(k *agentv1.KeepalivedConfig) { k.Instances[0].VirtualIpaddresses = []string{"192.0.2.10/24\n}"} }},
		{"vip with dev", func(k *agentv1.KeepalivedConfig) {
			k.Instances[0].VirtualIpaddresses = []string{"192.0.2.10/24 dev eth9"}
		}},
		{"vip zone", func(k *agentv1.KeepalivedConfig) { k.Instances[0].VirtualIpaddresses = []string{"fe80::1%eth0"} }},
		{"vip mixed family", func(k *agentv1.KeepalivedConfig) {
			k.Instances[0].VirtualIpaddresses = []string{"192.0.2.10", "2001:db8::1"}
		}},
		{"vip duplicate", func(k *agentv1.KeepalivedConfig) {
			k.Instances[0].VirtualIpaddresses = []string{"192.0.2.10", "192.0.2.10/24"}
		}},
		{"vip none", func(k *agentv1.KeepalivedConfig) { k.Instances[0].VirtualIpaddresses = nil }},
		{"peer hostname", func(k *agentv1.KeepalivedConfig) { k.Instances[0].UnicastPeers = []string{"lb2.example.org"} }},
		{"src ip injection", func(k *agentv1.KeepalivedConfig) { k.Instances[0].UnicastSrcIp = "192.0.2.2 }" }},
		{"track iface injection", func(k *agentv1.KeepalivedConfig) { k.Instances[0].TrackInterfaces = []string{"eth1\n}"} }},
		{"vrid zero", func(k *agentv1.KeepalivedConfig) { k.Instances[0].VirtualRouterId = 0 }},
		{"vrid 256", func(k *agentv1.KeepalivedConfig) { k.Instances[0].VirtualRouterId = 256 }},
		{"priority 255", func(k *agentv1.KeepalivedConfig) { k.Instances[0].Priority = 255 }},
		{"duplicate name", func(k *agentv1.KeepalivedConfig) { k.Instances[1].Name = k.Instances[0].Name }},
		{"duplicate vrid on interface", func(k *agentv1.KeepalivedConfig) {
			k.Instances[1].Interface = "eth0"
			k.Instances[1].VirtualRouterId = 51
			k.Instances[1].VirtualIpaddresses = []string{"192.0.2.50"}
		}},
		{"nopreempt master", func(k *agentv1.KeepalivedConfig) { k.Instances[0].Nopreempt = true }},
		{"no instances", func(k *agentv1.KeepalivedConfig) { k.Instances = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := goldenConfig()
			tt.mod(k)
			if out, err := RenderKeepalived(k, 16, false); err == nil {
				t.Fatalf("accepted, rendered:\n%s", out)
			}
		})
	}
	if _, err := RenderKeepalived(goldenConfig(), 1, false); err == nil {
		t.Fatal("max_instances not enforced")
	}
}

type fakeIfaces map[string][]string

func (f fakeIfaces) Addrs(name string) ([]netip.Addr, bool, error) {
	a, ok := f[name]
	if !ok {
		return nil, false, errors.New("no such interface")
	}
	var out []netip.Addr
	for _, s := range a {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, true, nil
}

func keepalivedTestConfig(t *testing.T, withBinary bool) (Config, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Keepalived.ConfigPath = filepath.Join(dir, "etc", "keepalived.conf")
	cfg.Keepalived.StatePath = filepath.Join(dir, "state", "keepalived.json")
	cfg.Keepalived.BackupsKept = 2
	cfg.Keepalived.KeepalivedPath = filepath.Join(dir, "keepalived")
	if withBinary {
		if err := os.WriteFile(cfg.Keepalived.KeepalivedPath, []byte("#!/bin/false\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, dir
}

// testRunner answers "keepalived -t -f <tmp>" with exit code testExit and
// systemctl calls with fixed answers.
type kaRunner struct {
	*fakeRunner
	testExit int
	tested   []string
}

func (k *kaRunner) Run(ctx context.Context, c Cmd, m int) (RunResult, error) {
	if filepath.Base(c.Path) == "keepalived" {
		k.mu.Lock()
		k.calls = append(k.calls, c)
		data, err := os.ReadFile(c.Args[2])
		k.tested = append(k.tested, string(data))
		k.mu.Unlock()
		if err != nil || len(c.Args) != 3 || c.Args[0] != "-t" || c.Args[1] != "-f" {
			return RunResult{ExitCode: 2}, nil
		}
		if k.testExit != 0 {
			return RunResult{ExitCode: k.testExit, Stderr: []byte("(" + c.Args[2] + ": Line 9) Unknown keyword 'foo'")}, nil
		}
		return RunResult{}, nil
	}
	return k.fakeRunner.Run(ctx, c, m)
}

func TestKeepalivedRenderWrite(t *testing.T) {
	cfg, _ := keepalivedTestConfig(t, true)
	r := &kaRunner{fakeRunner: newFake(map[string]RunResult{"systemctl reload-or-restart keepalived.service": ok("")})}
	clock := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	s := newTestService(t, cfg, r, WithClock(func() time.Time { clock = clock.Add(time.Second); return clock }))
	ctx := context.Background()
	noop := func(string) {}

	// 1. Dry run: tested, nothing written.
	res, err := s.KeepalivedRender(ctx, &agentv1.KeepalivedRender{Config: goldenConfig(), DryRun: true}, noop)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Tested || res.Written || !res.Changed || fileExists(cfg.Keepalived.ConfigPath) {
		t.Fatalf("dry run %v", res)
	}
	if strings.Contains(res.Config, "Xy7-?_aB") || !strings.Contains(res.Config, MaskedSecret) {
		t.Fatal("result config not masked")
	}
	if !strings.Contains(r.tested[0], "auth_pass Xy7-?_aB") {
		t.Fatal("tested candidate lacks the real auth_pass")
	}

	// 2. First write: no backup (no previous file), state saved, reload.
	res, err = s.KeepalivedRender(ctx, &agentv1.KeepalivedRender{Config: goldenConfig(), Reload: true}, noop)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Written || res.BackupPath != "" || !res.Reloaded {
		t.Fatalf("first write %v", res)
	}
	got, _ := os.ReadFile(cfg.Keepalived.ConfigPath)
	checkGolden(t, "keepalived.golden.conf", got)
	if fi, _ := os.Stat(cfg.Keepalived.ConfigPath); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	state, _ := os.ReadFile(cfg.Keepalived.StatePath)
	if strings.Contains(string(state), "Xy7") || !strings.Contains(string(state), res.Sha256) {
		t.Fatalf("state file %s", state)
	}

	// 3. Unchanged: nothing written.
	res, err = s.KeepalivedRender(ctx, &agentv1.KeepalivedRender{Config: goldenConfig()}, noop)
	if err != nil || res.Changed || res.Written {
		t.Fatalf("unchanged %v %v", res, err)
	}

	// 4. Three changes: backups made, only 2 kept.
	for prio := uint32(101); prio <= 103; prio++ {
		k := goldenConfig()
		k.Instances[0].Priority = prio
		res, err = s.KeepalivedRender(ctx, &agentv1.KeepalivedRender{Config: k}, noop)
		if err != nil || !res.Written || res.BackupPath == "" {
			t.Fatalf("change %d: %v %v", prio, res, err)
		}
	}
	backups, _ := filepath.Glob(cfg.Keepalived.ConfigPath + ".zenitdeck-*.bak")
	if len(backups) != 2 {
		t.Fatalf("backups %v", backups)
	}
	prev, _ := os.ReadFile(res.BackupPath)
	if !strings.Contains(string(prev), "priority 102") {
		t.Fatalf("latest backup does not hold the previous file:\n%s", prev)
	}

	// 5. Failing config test: target untouched, no temp files left.
	before, _ := os.ReadFile(cfg.Keepalived.ConfigPath)
	r.testExit = 1
	k := goldenConfig()
	k.Instances[0].Priority = 50
	_, err = s.KeepalivedRender(ctx, &agentv1.KeepalivedRender{Config: k}, noop)
	if err == nil || !strings.Contains(err.Error(), "configuration test failed") || strings.Contains(err.Error(), ".zenitdeck-") {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(cfg.Keepalived.ConfigPath)
	if string(before) != string(after) {
		t.Fatal("config changed although the test failed")
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(cfg.Keepalived.ConfigPath), ".keepalived.conf.zenitdeck-*"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestKeepalivedRenderWithoutBinary(t *testing.T) {
	tests := []struct {
		name    string
		require bool
		wantErr bool
	}{
		{"skip test", false, false},
		{"require test", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := keepalivedTestConfig(t, false)
			cfg.Keepalived.RequireConfigTest = tt.require
			s := newTestService(t, cfg, newFake(nil))
			res, err := s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: goldenConfig()}, func(string) {})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err == nil && (res.Tested || !res.Written) {
				t.Fatalf("res %v", res)
			}
			if tt.wantErr && fileExists(cfg.Keepalived.ConfigPath) {
				t.Fatal("written without required test")
			}
		})
	}
}

func TestKeepalivedStatus(t *testing.T) {
	cfg, _ := keepalivedTestConfig(t, true)
	f := newFake(map[string]RunResult{
		"systemctl is-active keepalived.service":  ok("active\n"),
		"systemctl is-enabled keepalived.service": ok("enabled\n"),
	})
	ifs := fakeIfaces{"eth0": {"192.0.2.2", "192.0.2.10", "192.0.2.11"}}
	s := newTestService(t, cfg, &kaRunner{fakeRunner: f}, WithInterfaces(ifs))
	st, err := s.KeepalivedStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveState != "active" || !st.Enabled || st.Managed || len(st.Instances) != 0 || !st.Installed {
		t.Fatalf("before render %v", st)
	}
	if _, err := s.KeepalivedRender(context.Background(), &agentv1.KeepalivedRender{Config: goldenConfig()}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	st, err = s.KeepalivedStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Managed || len(st.Instances) != 2 {
		t.Fatalf("after render %v", st)
	}
	if st.Instances[0].ObservedState != "MASTER" || st.Instances[1].ObservedState != "FAULT" {
		t.Fatalf("instances %v", st.Instances)
	}
	// Manual edit: no longer managed.
	if err := os.WriteFile(cfg.Keepalived.ConfigPath, []byte("# edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ = s.KeepalivedStatus(context.Background())
	if st.Managed {
		t.Fatal("edited file reported as managed")
	}
}

func TestObserveInstance(t *testing.T) {
	in := &agentv1.VrrpInstance{Name: "VI", State: "BACKUP", Interface: "eth0", VirtualIpaddresses: []string{"192.0.2.10/24", "192.0.2.11"}}
	tests := []struct {
		name string
		ifs  fakeIfaces
		want string
	}{
		{"all", fakeIfaces{"eth0": {"192.0.2.10", "192.0.2.11"}}, "MASTER"},
		{"none", fakeIfaces{"eth0": {"192.0.2.2"}}, "BACKUP"},
		{"some", fakeIfaces{"eth0": {"192.0.2.10"}}, "PARTIAL"},
		{"missing", fakeIfaces{}, "FAULT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ObserveInstance(in, tt.ifs).ObservedState; got != tt.want {
				t.Fatalf("got %s want %s", got, tt.want)
			}
		})
	}
}
