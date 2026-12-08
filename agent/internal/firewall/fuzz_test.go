package firewall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// addFixtures adds every file below testdata/<dir> as a seed.
func addFixtures(f *testing.F, dir string) {
	f.Helper()
	files, _ := filepath.Glob(filepath.Join("testdata", dir, "*"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(string(b))
		}
	}
}

// checkState verifies that a parsed state only reports managed rules that
// are valid rules (they are shown to the panel and diffed against it).
func checkState(t *testing.T, st *State) {
	t.Helper()
	if st == nil || st.Managed == nil {
		t.Fatal("nil state")
	}
	for _, r := range st.Managed.GetRules() {
		if !ruleIDRe.MatchString(r.GetId()) {
			t.Fatalf("managed rule with invalid id %q", r.GetId())
		}
	}
}

func FuzzParseNftRuleset(f *testing.F) {
	addFixtures(f, "nftables")
	for _, rs := range renderCases {
		if text, err := renderNft(Normalize(rs)); err == nil {
			f.Add(text)
		}
	}
	f.Add("table inet zenitdeck {\n chain input {\n tcp dport { 22, \"80 } accept comment \"zenitdeck:x\n}")
	f.Fuzz(func(t *testing.T, out string) {
		checkState(t, parseNftRuleset(out))
	})
}

func FuzzParseUfw(f *testing.F) {
	addFixtures(f, "ufw")
	f.Add("### tuple ### allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 in comment=7a656e69746465636b3a737368\n")
	f.Add("### tuple ### route:deny_log udp 53 ::/0 any ::/0 out_eth0 comment=zz\n")
	f.Fuzz(func(t *testing.T, data string) {
		tuples := append(parseUfwTuples(data, false), parseUfwTuples(data, true)...)
		for _, tp := range tuples {
			_ = tp.text()
			_, _ = tp.atoms()
			_ = tp.deleteSpec()
		}
		checkState(t, parseUfwState(tuples, data))
		_, _, _ = parseUfwDefaults(data)
		_ = ufwIPv6Enabled(data)
	})
}

func FuzzParseFirewalld(f *testing.F) {
	addFixtures(f, "firewalld")
	f.Add(`rule priority="32000" family="ipv4" source address="10.0.0.0/8" port port="22" protocol="tcp" log prefix="zenitdeck:ssh " accept`)
	f.Add(`rule priority="x" reject type="icmp-host-prohibited"`)
	f.Fuzz(func(t *testing.T, s string) {
		_ = parseRichRule(s)
		checkState(t, parseFirewalldState("public", "DROP", s, s, nil))
	})
}

func FuzzParseSSHDPorts(f *testing.F) {
	addFixtures(f, "sshd")
	f.Add("Port 22\nPort 2222\nMatch User bob\nPort 99\n")
	f.Add("port 0\nport 65536\nport -1\nport 22")
	f.Fuzz(func(t *testing.T, text string) {
		for _, p := range parseSSHDPorts(text, nil) {
			if p < 1 || p > 65535 {
				t.Fatalf("port %d", p)
			}
		}
	})
}

func FuzzParsePrefix(f *testing.F) {
	for _, s := range []string{"10.0.0.0/8", "10.0.0.1/8", "::1", "fe80::1%eth0", "::ffff:1.2.3.4", "1.2.3.4"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		p, err := parsePrefix(s)
		if err != nil {
			return
		}
		if p.Masked() != p || p.Addr().Zone() != "" || p.Addr().Is4In6() {
			t.Fatalf("accepted %q as %v", s, p)
		}
		// The canonical form must parse to the same prefix.
		if p2, err := parsePrefix(canonAddr(s)); err != nil || p2 != p {
			t.Fatalf("canonical form of %q does not round-trip: %v %v", s, p2, err)
		}
	})
}

// FuzzRenderRoundTrip builds one rule from fuzzed fields. If the ruleset
// validates, the nftables and firewalld renderings must parse back into the
// same normalized ruleset without foreign entries: no field (comment,
// interface, address) may break out of its native syntax.
func FuzzRenderRoundTrip(f *testing.F) {
	f.Add("ssh", "SSH (all)", "", "10.0.0.0/8", "", uint32(22), uint32(0), uint8(0), uint8(0), true)
	f.Add("web", "a, b: c/d", "eth1", "fd00::/8", "", uint32(80), uint32(90), uint8(1), uint8(1), false)
	f.Add("x", `evil" accept comment "`, "", "", "198.51.100.0/24", uint32(1), uint32(65535), uint8(2), uint8(2), false)
	f.Fuzz(func(t *testing.T, id, comment, iface, src, dst string, from, to uint32, proto8, act8 uint8, log bool) {
		protos := []agentv1.FirewallProtocol{tcp, udp, icmp, anyP}
		acts := []agentv1.FirewallVerdict{accept, drop, reject}
		r := &agentv1.FirewallRule{
			Id: id, Direction: in, Action: acts[int(act8)%len(acts)], Protocol: protos[int(proto8)%len(protos)],
			Comment: comment, Interface: iface, Log: log,
		}
		if r.Protocol == tcp || r.Protocol == udp {
			r.Ports = []*agentv1.FirewallPortRange{{From: from, To: to}}
		}
		if src != "" {
			r.Sources = []string{src}
		}
		if dst != "" {
			r.Destinations = []string{dst}
		}
		rs := &agentv1.FirewallRuleset{InputPolicy: pDrop, ForwardPolicy: pAcc, Rules: []*agentv1.FirewallRule{r}}
		if ValidateRuleset(rs) != nil {
			return
		}
		norm := Normalize(rs)
		text, err := renderNft(norm)
		if err != nil {
			t.Fatalf("render nft: %v", err)
		}
		st := parseNftRuleset(text)
		if len(st.Foreign) != 0 {
			t.Fatalf("nft foreign = %q\n%s", st.Foreign, text)
		}
		if d := cmp.Diff(norm, Normalize(st.Managed), protocmp.Transform()); d != "" {
			t.Fatalf("nft round trip (-want +got):\n%s\n%s", d, text)
		}
		cmds, err := firewalldCommands(norm, "public")
		if err != nil {
			return // not every rule is expressible in firewalld
		}
		var rich []string
		for _, c := range cmds {
			for _, a := range c {
				if v, ok := strings.CutPrefix(a, "--add-rich-rule="); ok {
					rich = append(rich, v)
				}
			}
		}
		fst := parseFirewalldState("public", "DROP", strings.Join(rich, "\n"), "", norm)
		want := proto.Clone(norm).(*agentv1.FirewallRuleset)
		want.ForwardPolicy = agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED
		got := Normalize(fst.Managed)
		got.ForwardPolicy = agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED
		if d := cmp.Diff(want, got, protocmp.Transform()); d != "" {
			t.Fatalf("firewalld round trip (-want +got):\n%s\n%q", d, rich)
		}
	})
}
