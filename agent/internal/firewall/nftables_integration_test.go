package firewall

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// nsRunner runs every command inside a private network namespace, so the
// test never touches the host firewall.
type nsRunner struct {
	nsenter, ns string
}

func (r nsRunner) Run(ctx context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
	args := append([]string{"--net=" + r.ns, c.Path}, c.Args...)
	return pkgmgr.ExecRunner{}.Run(ctx, pkgmgr.Command{Path: r.nsenter, Args: args})
}

// newNetNS creates a persistent network namespace or skips the test.
func newNetNS(t *testing.T) nsRunner {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root for network namespaces")
	}
	unshare, err1 := exec.LookPath("unshare")
	nsenter, err2 := exec.LookPath("nsenter")
	_, err3 := exec.LookPath("nft")
	if err1 != nil || err2 != nil || err3 != nil {
		t.Skip("unshare, nsenter or nft not installed")
	}
	ns := filepath.Join(t.TempDir(), "netns")
	if err := os.WriteFile(ns, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(unshare, "--net="+ns, "true").CombinedOutput(); err != nil {
		t.Skipf("cannot create network namespace: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("umount", ns).Run() })
	return nsRunner{nsenter: nsenter, ns: ns}
}

func TestNftablesIntegration(t *testing.T) {
	r := newNetNS(t)
	ctx := context.Background()
	foreign := "table ip filter {\n chain INPUT {\n  type filter hook input priority 0; policy accept;\n  tcp dport 3306 drop\n }\n}\n"
	ff := filepath.Join(t.TempDir(), "foreign.nft")
	if err := os.WriteFile(ff, []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	nft, _ := exec.LookPath("nft")
	if res, err := r.Run(ctx, pkgmgr.Command{Path: nft, Args: []string{"-f", ff}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("load foreign table: %v %s", err, res.Stderr)
	}

	stateDir := t.TempDir()
	cfg := DefaultConfig()
	cfg.NftablesPersistPath = filepath.Join(stateDir, "zenitdeck.nft")
	b, err := New(ctx, func() Config { c := cfg; c.Backend = BackendNftables; return c }(), &pkgmgr.System{Root: "/", Runner: r}, WorkDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock()
	gens := &conngen.Counter{}
	m, err := NewManager(Options{Backend: b, Config: cfg, StateDir: stateDir, Generations: gens, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}

	for name, rs := range renderCases {
		t.Run(name, func(t *testing.T) {
			if _, err := m.Apply(conngen.WithGeneration(ctx, gens.Next()), &agentv1.FirewallApply{Ruleset: rs, ApplyId: "apply-" + strings.ReplaceAll(name, "_", "-"), Force: true}); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			st, err := m.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := Normalize(rs)
			if want.InputPolicy == agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED {
				want.InputPolicy = pAcc
			}
			if want.ForwardPolicy == agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED {
				want.ForwardPolicy = pAcc
			}
			if d := cmp.Diff(want, st.GetManaged(), protocmp.Transform()); d != "" {
				t.Errorf("managed read back from nft (-want +got):\n%s", d)
			}
			if !strings.Contains(strings.Join(st.GetForeignRules(), "\n"), "tcp dport 3306 drop") {
				t.Errorf("foreign table missing: %q", st.GetForeignRules())
			}
			// No confirmation: the timer restores the previous state.
			clock.Advance(2 * time.Minute)
			st, err = m.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(st.GetManaged().GetRules()) != 0 || st.GetPending() != nil {
				t.Errorf("not rolled back: %v", st.GetManaged())
			}
			if !strings.Contains(st.GetRaw(), "table ip filter") || strings.Contains(st.GetRaw(), "table inet zenitdeck") {
				t.Errorf("raw after rollback:\n%s", st.GetRaw())
			}
		})
	}

	t.Run("confirmed state is the base of the next snapshot", func(t *testing.T) {
		if _, err := m.Apply(conngen.WithGeneration(ctx, gens.Next()), &agentv1.FirewallApply{Ruleset: renderCases["basic"], ApplyId: "apply-keep"}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Confirm(conngen.WithGeneration(ctx, gens.Next()), "apply-keep"); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Apply(conngen.WithGeneration(ctx, gens.Next()), &agentv1.FirewallApply{Ruleset: renderCases["outbound"], ApplyId: "apply-temp"}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(2 * time.Minute)
		st, err := m.Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := basicRuleset()
		want.ForwardPolicy = pAcc
		if d := cmp.Diff(want, st.GetManaged(), protocmp.Transform()); d != "" {
			t.Errorf("after rollback (-want +got):\n%s", d)
		}
	})
}
