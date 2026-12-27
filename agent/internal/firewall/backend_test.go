package firewall

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func basicRuleset() *agentv1.FirewallRuleset { return Normalize(renderCases["basic"]) }

func TestNftablesBackend(t *testing.T) {
	ctx := context.Background()
	t.Run("apply validates first and loads atomically", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "nft")
		file := filepath.Join(h.workDir, "apply.nft")
		r.on("nft -c -f "+file, ok("")).on("nft -f "+file, ok(""))
		n := &Nftables{h: h}
		if err := n.Apply(ctx, basicRuleset()); err != nil {
			t.Fatal(err)
		}
		want, _ := os.ReadFile("testdata/golden/nftables_basic.txt")
		got, _ := os.ReadFile(file)
		if string(got) != string(want) {
			t.Errorf("applied file differs from golden")
		}
		if d := cmp.Diff([]string{"nft -c -f " + file, "nft -f " + file}, r.callList()); d != "" {
			t.Error(d)
		}
		if !slices.Equal(r.isolated, []bool{false, true}) {
			t.Errorf("isolated = %v", r.isolated)
		}
	})
	t.Run("failed validation does not load", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "nft")
		file := filepath.Join(h.workDir, "apply.nft")
		r.on("nft -c -f "+file, exit(1, "Error: syntax error"))
		err := (&Nftables{h: h}).Apply(ctx, basicRuleset())
		if err == nil || !strings.Contains(err.Error(), "validation failed") || len(r.callList()) != 1 {
			t.Fatalf("err=%v calls=%v", err, r.callList())
		}
	})
	t.Run("snapshot and restore", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "nft")
		table := "table inet zenitdeck {\n\tchain input {\n\t}\n}\n"
		r.on("nft list tables", ok("table ip filter\ntable inet zenitdeck\n"), ok("table ip filter\n"))
		r.on("nft -s list table inet zenitdeck", ok(table))
		n := &Nftables{h: h}
		s, err := n.Snapshot(ctx)
		if err != nil || !s.Present || s.Text != table {
			t.Fatalf("snapshot = %+v, %v", s, err)
		}
		file := filepath.Join(h.workDir, "restore.nft")
		r.on("nft -c -f "+file, ok(""), ok("")).on("nft -f "+file, ok(""), ok(""))
		if err := n.Restore(ctx, s); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(file)
		if string(got) != "table inet zenitdeck {}\ndelete table inet zenitdeck\n"+table {
			t.Errorf("restore file = %q", got)
		}
		// Absent table: restore deletes the managed table.
		s2, err := n.Snapshot(ctx)
		if err != nil || s2.Present {
			t.Fatalf("snapshot2 = %+v, %v", s2, err)
		}
		if err := n.Restore(ctx, s2); err != nil {
			t.Fatal(err)
		}
		got, _ = os.ReadFile(file)
		if string(got) != "table inet zenitdeck {}\ndelete table inet zenitdeck\n" {
			t.Errorf("restore file = %q", got)
		}
		if err := n.Restore(ctx, &Snapshot{Backend: BackendUFW}); err == nil {
			t.Error("restored foreign snapshot")
		}
	})
	t.Run("get", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "nft")
		r.on("nft list tables", ok("")).on("nft -s list ruleset", ok(fixture(t, "nftables/ruleset.txt")))
		st, err := (&Nftables{h: h}).Get(ctx, nil)
		if err != nil || !st.Active || len(st.Managed.GetRules()) != 7 || st.Raw == "" {
			t.Fatalf("state = %+v, %v", st, err)
		}
	})
	t.Run("apply persists ruleset atomically and restore updates or removes it", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "nft")
		cfg := DefaultConfig()
		cfg.Backend = BackendNftables
		b, err := New(ctx, cfg, h.sys, h.workDir)
		if err != nil {
			t.Fatal(err)
		}
		applyFile := filepath.Join(h.workDir, "apply.nft")
		restoreFile := filepath.Join(h.workDir, "restore.nft")
		persistFile := filepath.Join(h.sys.Root, DefaultNftablesPersistPath)

		// Validation failure must not write persist file.
		r.on("nft -c -f "+applyFile, exit(1, "syntax error"), ok(""))
		if err := b.Apply(ctx, basicRuleset()); err == nil {
			t.Fatal("expected validation failure")
		}
		if _, err := os.Stat(persistFile); !os.IsNotExist(err) {
			t.Fatalf("persist file created on failed validation: %v", err)
		}

		// Successful apply writes 0600 persist file atomically.
		r.on("nft -f "+applyFile, ok(""))
		if err := b.Apply(ctx, basicRuleset()); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(persistFile)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("persist file stat = %v, %v; want mode 0600", fi, err)
		}
		want, _ := os.ReadFile("testdata/golden/nftables_basic.txt")
		got, _ := os.ReadFile(persistFile)
		if string(got) != string(want) {
			t.Errorf("persist file differs from golden")
		}

		// Restore with Present=true updates persist file.
		prev := "table inet zenitdeck {\n\tchain input {\n\t}\n}\n"
		r.on("nft -c -f "+restoreFile, ok(""), ok("")).on("nft -f "+restoreFile, ok(""), ok(""))
		if err := b.Restore(ctx, &Snapshot{Backend: BackendNftables, Present: true, Text: prev}); err != nil {
			t.Fatal(err)
		}
		got, _ = os.ReadFile(persistFile)
		if string(got) != "table inet zenitdeck {}\ndelete table inet zenitdeck\n"+prev {
			t.Errorf("persist file after restore = %q", got)
		}

		// Restore with Present=false removes persist file.
		if err := b.Restore(ctx, &Snapshot{Backend: BackendNftables, Present: false}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(persistFile); !os.IsNotExist(err) {
			t.Fatalf("persist file still present after absent restore: %v", err)
		}
	})
	t.Run("empty persist path disables persistence and unwritable path errors", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "nft")
		applyFile := filepath.Join(h.workDir, "apply.nft")
		r.on("nft -c -f "+applyFile, ok(""), ok("")).on("nft -f "+applyFile, ok(""), ok(""))

		cfg := DefaultConfig()
		cfg.Backend = BackendNftables
		cfg.NftablesPersistPath = ""
		b, err := New(ctx, cfg, h.sys, h.workDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Apply(ctx, basicRuleset()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(h.sys.Root, DefaultNftablesPersistPath)); !os.IsNotExist(err) {
			t.Fatalf("persist file written when disabled: %v", err)
		}

		// Block mkdir by placing a regular file at the parent directory path.
		writeFile(t, h.sys.Root, "/etc/nftables.d", "blocker", 0o600)
		cfg.NftablesPersistPath = DefaultNftablesPersistPath
		b2, err := New(ctx, cfg, h.sys, h.workDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := b2.Apply(ctx, basicRuleset()); err == nil || !strings.Contains(err.Error(), "nftables persist") {
			t.Fatalf("expected persist error, got %v", err)
		}
	})
}

func TestUFWBackend(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*fakeRunner, *UFW) {
		r := newFakeRunner(t)
		h := testHost(t, r, "ufw")
		writeFile(t, h.sys.Root, "/etc/ufw/user.rules", fixture(t, "ufw/user.rules"), 0o640)
		writeFile(t, h.sys.Root, "/etc/ufw/user6.rules", fixture(t, "ufw/user6.rules"), 0o640)
		writeFile(t, h.sys.Root, "/etc/default/ufw", fixture(t, "ufw/default"), 0o644)
		return r, &UFW{h: h}
	}
	t.Run("apply deletes tagged rules and prepends", func(t *testing.T) {
		r, u := setup(t)
		r.fn = func(key string, _ pkgmgr.Command) (pkgmgr.Result, bool) {
			if strings.HasPrefix(key, "ufw --force delete allow in proto tcp from any to any port 80,443") {
				// The second (v6) delete of a family-agnostic rule finds nothing.
				return pkgmgr.Result{Stdout: "Could not delete non-existent rule"}, true
			}
			return ok("Rule added"), true
		}
		if err := u.Apply(ctx, basicRuleset()); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"ufw prepend deny in log from 203.0.113.7 to any comment zenitdeck:bad",
			"ufw prepend allow in proto tcp from fd00::/8 to any port 80,443,8000:8080 comment zenitdeck:web",
			"ufw prepend allow in proto tcp from 192.168.1.10 to any port 80,443,8000:8080 comment zenitdeck:web",
			"ufw prepend allow in proto tcp from 10.0.0.0/8 to any port 80,443,8000:8080 comment zenitdeck:web",
			"ufw prepend allow in proto tcp from any to any port 22 comment zenitdeck:ssh SSH (all)",
			"ufw default deny incoming",
			"ufw --force delete allow in proto tcp from 10.0.0.0/8 to any port 22",
			"ufw --force delete allow in proto tcp from any to any port 80,443",
			"ufw --force delete deny in on eth0 log from 203.0.113.7 to any",
			"ufw --force delete reject out proto udp from any to any port 9000:9100",
			"ufw --force delete allow in from any to any port 25",
			"ufw --force delete allow in proto tcp from fd00::/8 to any port 22",
		}
		if d := cmp.Diff(want, r.callList()); d != "" {
			t.Errorf("commands (-want +got):\n%s", d)
		}
		for _, c := range r.callList() {
			if strings.Contains(c, "reset") || strings.Contains(c, "8080 0.0.0.0") {
				t.Errorf("forbidden command %q", c)
			}
		}
	})
	t.Run("apply preserves matching existing rules without deleting", func(t *testing.T) {
		r, u := setup(t)
		existing := "*filter\n### tuple ### allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in comment=7a656e69746465636b3a737368\n" +
			"### tuple ### allow tcp 9999 0.0.0.0/0 any 0.0.0.0/0 in comment=7a656e69746465636b3a6f6c64\nCOMMIT\n"
		writeFile(t, u.h.sys.Root, "/etc/ufw/user.rules", existing, 0o640)
		writeFile(t, u.h.sys.Root, "/etc/ufw/user6.rules", "*filter\nCOMMIT\n", 0o640)
		r.fn = func(string, pkgmgr.Command) (pkgmgr.Result, bool) { return ok("ok"), true }
		rs := Normalize(&agentv1.FirewallRuleset{
			InputPolicy: pDrop,
			Rules:       []*agentv1.FirewallRule{rule("ssh", in, accept, tcp, ports(22, 0))},
		})
		if err := u.Apply(ctx, rs); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"ufw prepend allow in proto tcp from any to any port 22 comment zenitdeck:ssh",
			"ufw default deny incoming",
			"ufw --force delete allow in proto tcp from any to any port 9999",
		}
		if d := cmp.Diff(want, r.callList()); d != "" {
			t.Errorf("commands (-want +got):\n%s", d)
		}
	})
	t.Run("apply reorders inverted rules and updates stale tags", func(t *testing.T) {
		r, u := setup(t)
		type simRule struct {
			key     string
			tuple   string
			comment string
		}
		var state []simRule
		writeState := func() {
			var b strings.Builder
			b.WriteString("*filter\n")
			for _, sr := range state {
				b.WriteString(sr.tuple)
				if sr.comment != "" {
					b.WriteString(" comment=")
					for _, ch := range []byte(sr.comment) {
						b.WriteByte("0123456789abcdef"[ch>>4])
						b.WriteByte("0123456789abcdef"[ch&0xf])
					}
				}
				b.WriteByte('\n')
			}
			b.WriteString("COMMIT\n")
			writeFile(t, u.h.sys.Root, "/etc/ufw/user.rules", b.String(), 0o640)
		}
		// Start with [deny, allow] and stale comment on allow rule.
		denyTuple := "### tuple ### deny tcp 8080 0.0.0.0/0 any 203.0.113.7 in"
		allowTuple := "### tuple ### allow tcp 8080 0.0.0.0/0 any 0.0.0.0/0 in"
		denySpec := []string{"deny", "in", "proto", "tcp", "from", "203.0.113.7", "to", "any", "port", "8080"}
		allowSpec := []string{"allow", "in", "proto", "tcp", "from", "any", "to", "any", "port", "8080"}
		denyKey := ufwSpecKey(denySpec)
		allowKey := ufwSpecKey(allowSpec)
		state = []simRule{
			{key: denyKey, tuple: denyTuple, comment: "zenitdeck:denyold"},
			{key: allowKey, tuple: allowTuple, comment: "zenitdeck:allowold"},
		}
		writeState()
		writeFile(t, u.h.sys.Root, "/etc/ufw/user6.rules", "*filter\nCOMMIT\n", 0o640)

		r.fn = func(_ string, c pkgmgr.Command) (pkgmgr.Result, bool) {
			if len(c.Args) >= 1 && c.Args[0] == "default" {
				return ok("Default changed"), true
			}
			if len(c.Args) >= 3 && c.Args[0] == "--force" && c.Args[1] == "delete" {
				key := ufwSpecKey(c.Args[2:])
				var next []simRule
				removed := false
				for _, sr := range state {
					if !removed && sr.key == key {
						removed = true
						continue
					}
					next = append(next, sr)
				}
				state = next
				writeState()
				if !removed {
					return ok("Could not delete non-existent rule"), true
				}
				return ok("Rule deleted"), true
			}
			if len(c.Args) >= 4 && c.Args[0] == "prepend" && c.Args[len(c.Args)-2] == "comment" {
				key := ufwSpecKey(c.Args[1 : len(c.Args)-2])
				cmt := c.Args[len(c.Args)-1]
				for _, sr := range state {
					if sr.key == key {
						return ok("Skipping inserting existing rule"), true
					}
				}
				tpl := allowTuple
				if key == denyKey {
					tpl = denyTuple
				}
				state = append([]simRule{{key: key, tuple: tpl, comment: cmt}}, state...)
				writeState()
				return ok("Rule inserted"), true
			}
			return pkgmgr.Result{}, false
		}

		// Target order is [allow, deny] with updated rule IDs and comments.
		allowRule := &agentv1.FirewallRule{
			Id: "allownew", Direction: in, Action: accept, Protocol: tcp,
			Ports: ports(8080, 0), Comment: "Allow web",
		}
		denyRule := &agentv1.FirewallRule{
			Id: "denynew", Direction: in, Action: drop, Protocol: tcp,
			Sources: []string{"203.0.113.7"}, Ports: ports(8080, 0), Comment: "Deny bad",
		}
		rs := Normalize(&agentv1.FirewallRuleset{
			InputPolicy: pDrop,
			Rules:       []*agentv1.FirewallRule{allowRule, denyRule},
		})
		if err := u.Apply(ctx, rs); err != nil {
			t.Fatal(err)
		}
		if len(state) != 2 {
			t.Fatalf("final rules = %+v, want 2", state)
		}
		if state[0].key != allowKey || state[0].comment != "zenitdeck:allownew Allow web" {
			t.Fatalf("first rule = %+v, want allow with updated comment", state[0])
		}
		if state[1].key != denyKey || state[1].comment != "zenitdeck:denynew Deny bad" {
			t.Fatalf("second rule = %+v, want deny with updated comment", state[1])
		}
	})
	t.Run("apply fails if rule order remains inverted", func(t *testing.T) {
		r, u := setup(t)
		existing := "*filter\n" +
			"### tuple ### deny tcp 8080 0.0.0.0/0 any 203.0.113.7 in comment=7a656e69746465636b3a64656e79\n" +
			"### tuple ### allow tcp 8080 0.0.0.0/0 any 0.0.0.0/0 in comment=7a656e69746465636b3a616c6c6f77\n" +
			"COMMIT\n"
		writeFile(t, u.h.sys.Root, "/etc/ufw/user.rules", existing, 0o640)
		writeFile(t, u.h.sys.Root, "/etc/ufw/user6.rules", "*filter\nCOMMIT\n", 0o640)
		r.fn = func(string, pkgmgr.Command) (pkgmgr.Result, bool) { return ok("ok"), true }
		rs := Normalize(&agentv1.FirewallRuleset{
			InputPolicy: pDrop,
			Rules: []*agentv1.FirewallRule{
				{Id: "allow", Direction: in, Action: accept, Protocol: tcp, Ports: ports(8080, 0)},
				{Id: "deny", Direction: in, Action: drop, Protocol: tcp, Sources: []string{"203.0.113.7"}, Ports: ports(8080, 0)},
			},
		})
		if err := u.Apply(ctx, rs); err == nil || !strings.Contains(err.Error(), "out of order") {
			t.Fatalf("expected out of order verification error, got %v", err)
		}
	})
	t.Run("apply refuses IPv6 rules when ufw IPv6 is off", func(t *testing.T) {
		r, u := setup(t)
		writeFile(t, u.h.sys.Root, "/etc/default/ufw", "IPV6=no\n", 0o644)
		if err := u.Apply(ctx, basicRuleset()); err == nil || !strings.Contains(err.Error(), "IPV6=no") {
			t.Fatalf("err = %v", err)
		}
		if len(r.callList()) != 0 {
			t.Errorf("commands run: %v", r.callList())
		}
	})
	t.Run("apply stops on error", func(t *testing.T) {
		r, u := setup(t)
		r.fn = func(key string, _ pkgmgr.Command) (pkgmgr.Result, bool) {
			if strings.HasPrefix(key, "ufw default") {
				return exit(1, "ERROR: bad"), true
			}
			return ok(""), true
		}
		if err := u.Apply(ctx, basicRuleset()); err == nil || !strings.Contains(err.Error(), "ERROR: bad") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("snapshot and restore", func(t *testing.T) {
		r, u := setup(t)
		s, err := u.Snapshot(ctx)
		if err != nil || len(s.Files) != 3 || !s.Files[0].Exists {
			t.Fatalf("snapshot = %+v, %v", s, err)
		}
		writeFile(t, u.h.sys.Root, "/etc/ufw/user.rules", "changed", 0o640)
		r.on("ufw reload", ok("Firewall reloaded"))
		if err := u.Restore(ctx, s); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(filepath.Join(u.h.sys.Root, "etc/ufw/user.rules"))
		if string(got) != fixture(t, "ufw/user.rules") {
			t.Error("user.rules not restored")
		}
		bad := *s
		bad.Files = []SnapshotFile{{Path: "/etc/shadow", Exists: true, Data: []byte("x")}}
		if err := u.Restore(ctx, &bad); err == nil {
			t.Error("restored a file outside the snapshot set")
		}
	})
	t.Run("get", func(t *testing.T) {
		r, u := setup(t)
		r.on("ufw status", ok(fixture(t, "ufw/status.txt"))).on("ufw status verbose", ok(fixture(t, "ufw/status.txt")))
		st, err := u.Get(ctx, nil)
		if err != nil || !st.Active || len(st.Managed.GetRules()) != 4 {
			t.Fatalf("state = %+v, %v", st, err)
		}
	})
}

func TestFirewalldBackend(t *testing.T) {
	ctx := context.Background()
	t.Run("apply", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "firewall-cmd")
		r.on("firewall-cmd --get-default-zone", ok("public\n"))
		r.on("firewall-cmd --permanent --zone=public --list-rich-rules", ok(fixture(t, "firewalld/rich_rules.txt")))
		r.fn = func(key string, _ pkgmgr.Command) (pkgmgr.Result, bool) {
			if strings.Contains(key, "--remove-rich-rule=") || strings.Contains(key, "--add-rich-rule=") ||
				strings.Contains(key, "--set-target") || key == "firewall-cmd --reload" {
				return ok("success"), true
			}
			return pkgmgr.Result{}, false
		}
		f := &Firewalld{h: h}
		if err := f.Apply(ctx, basicRuleset()); err != nil {
			t.Fatal(err)
		}
		calls := r.callList()
		removed := 0
		for _, c := range calls {
			if strings.Contains(c, "--remove-rich-rule=") {
				removed++
				if strings.Contains(c, "service name") {
					t.Errorf("foreign rich rule removed: %q", c)
				}
			}
		}
		if removed != 9 {
			t.Errorf("removed %d managed rich rules, want 9", removed)
		}
		if calls[len(calls)-1] != "firewall-cmd --reload" {
			t.Errorf("last command %q", calls[len(calls)-1])
		}
		plan, _ := (&Firewalld{zone: "public"}).Render(basicRuleset())
		var added []string
		for _, c := range calls {
			if strings.Contains(c, "--add-rich-rule=") || strings.Contains(c, "--set-target") {
				added = append(added, "firewall-cmd "+strings.TrimPrefix(c, "firewall-cmd "))
			}
		}
		if len(added) != len(plan.Commands)-1 {
			t.Errorf("added %d, plan has %d", len(added), len(plan.Commands)-1)
		}
	})
	t.Run("snapshot and restore zone xml", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "firewall-cmd")
		writeFile(t, h.sys.Root, "/etc/firewalld/zones/public.xml", "<zone/>", 0o644)
		f := &Firewalld{h: h, zone: "public"}
		s, err := f.Snapshot(ctx)
		if err != nil || len(s.Files) != 1 || string(s.Files[0].Data) != "<zone/>" {
			t.Fatalf("snapshot = %+v, %v", s, err)
		}
		writeFile(t, h.sys.Root, "/etc/firewalld/zones/public.xml", "<zone>changed</zone>", 0o644)
		r.on("firewall-cmd --reload", ok("success"))
		if err := f.Restore(ctx, s); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(filepath.Join(h.sys.Root, "etc/firewalld/zones/public.xml"))
		if string(got) != "<zone/>" {
			t.Errorf("zone = %q", got)
		}
		s.Files[0].Path = "/etc/passwd"
		if err := f.Restore(ctx, s); err == nil {
			t.Error("restored arbitrary path")
		}
	})
	t.Run("get", func(t *testing.T) {
		r := newFakeRunner(t)
		h := testHost(t, r, "firewall-cmd")
		r.on("firewall-cmd --state", ok("running\n"))
		r.on("firewall-cmd --permanent --zone=public --get-target", ok("DROP\n"))
		r.on("firewall-cmd --permanent --zone=public --list-rich-rules", ok(fixture(t, "firewalld/rich_rules.txt")))
		r.on("firewall-cmd --zone=public --list-all", ok(fixture(t, "firewalld/list_all.txt")))
		st, err := (&Firewalld{h: h, zone: "public"}).Get(ctx, nil)
		if err != nil || !st.Active || st.Managed.GetInputPolicy() != pDrop || len(st.Managed.GetRules()) != 4 {
			t.Fatalf("state = %+v, %v", st, err)
		}
		if id := st.Managed.GetRules()[2].GetId(); id != "bad" {
			t.Errorf("rule id from log prefix = %q", id)
		}
		if id := st.Managed.GetRules()[0].GetId(); id != "rule-0" {
			t.Errorf("synthetic id = %q", id)
		}
	})
}

func TestDetect(t *testing.T) {
	tests := []struct {
		name  string
		progs []string
		resp  map[string]pkgmgr.Result
		want  string
	}{
		{"nothing", nil, nil, BackendNone},
		{"nft only", []string{"nft"}, map[string]pkgmgr.Result{"nft list tables": ok("")}, BackendNftables},
		{"ufw active wins over nft", []string{"nft", "ufw"}, map[string]pkgmgr.Result{"ufw status": ok("Status: active\n")}, BackendUFW},
		{"inactive ufw loses to nft", []string{"nft", "ufw"}, map[string]pkgmgr.Result{"ufw status": ok("Status: inactive\n"), "nft list tables": ok("")}, BackendNftables},
		{"inactive ufw without nft", []string{"ufw"}, map[string]pkgmgr.Result{"ufw status": ok("Status: inactive\n")}, BackendUFW},
		{"firewalld running", []string{"nft", "ufw", "firewall-cmd"}, map[string]pkgmgr.Result{"firewall-cmd --state": ok("running\n")}, BackendFirewalld},
		{"firewalld stopped", []string{"nft", "firewall-cmd"}, map[string]pkgmgr.Result{"firewall-cmd --state": exit(252, "not running"), "nft list tables": ok("")}, BackendNftables},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newFakeRunner(t)
			for k, v := range tt.resp {
				r.on(k, v)
			}
			h := testHost(t, r, tt.progs...)
			b, err := New(context.Background(), DefaultConfig(), h.sys, h.workDir)
			if err != nil {
				t.Fatal(err)
			}
			if b.Name() != tt.want {
				t.Errorf("backend = %s, want %s", b.Name(), tt.want)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mod  func(c *Config)
		want string
	}{
		{"default", func(*Config) {}, ""},
		{"backend", func(c *Config) { c.Backend = "iptables" }, "backend"},
		{"rollback", func(c *Config) { c.DefaultRollbackSeconds = 5 }, "default_rollback_seconds"},
		{"zone", func(c *Config) { c.FirewalldZone = "a b" }, "firewalld_zone"},
		{"ssh port", func(c *Config) { c.SSHPorts = []int{0} }, "ssh_ports"},
		{"k8s proto", func(c *Config) { c.KubernetesPorts = []PortSpec{{Port: 1, Protocol: "sctp"}} }, "protocol"},
		{"k8s distro", func(c *Config) { c.KubernetesDetect = map[string][]string{"microk8s": {"/snap"}} }, "unknown distribution"},
		{"rel path", func(c *Config) { c.AgentBinary = "zenitdeck-agent" }, "agent_binary"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mod(&c)
			err := c.Validate()
			if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSystemdFallback(t *testing.T) {
	r := newFakeRunner(t)
	h := testHost(t, r, "systemd-run", "systemctl")
	f, err := NewSystemdFallback(h.sys, "/usr/local/bin/zenitdeck-agent", "/etc/zenitdeck/agent.json", "/var/lib/zenitdeck")
	if err != nil {
		t.Fatal(err)
	}
	want := "systemd-run --unit=zenitdeck-fw-rollback-apply-0001 --description=ZenitDeck firewall rollback apply-0001 --on-active=75s --timer-property=AccuracySec=1s -- " +
		"/usr/local/bin/zenitdeck-agent firewall-rollback --config /etc/zenitdeck/agent.json --state-dir /var/lib/zenitdeck --apply-id apply-0001"
	r.on(want, ok(""))
	r.on("systemctl stop zenitdeck-fw-rollback-apply-0001.timer", exit(5, "Unit zenitdeck-fw-rollback-apply-0001.timer not loaded."))
	ctx := context.Background()
	if err := f.Schedule(ctx, "apply-0001", 75*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := f.Cancel(ctx, "apply-0001"); err != nil {
		t.Fatal(err)
	}
	if err := f.Schedule(ctx, "bad id;rm", time.Minute); err == nil {
		t.Error("invalid apply id accepted")
	}
	if _, err := NewSystemdFallback(h.sys, "relative", "/a", "/b"); err == nil {
		t.Error("relative binary accepted")
	}
}
