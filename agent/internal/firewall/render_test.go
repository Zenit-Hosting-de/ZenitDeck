package firewall

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var update = flag.Bool("update", false, "update golden files")

const (
	in     = agentv1.FirewallDirection_FIREWALL_DIRECTION_IN
	out    = agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT
	accept = agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT
	drop   = agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP
	reject = agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT
	tcp    = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP
	udp    = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP
	icmp   = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP
	anyP   = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY
	pDrop  = agentv1.FirewallPolicy_FIREWALL_POLICY_DROP
	pAcc   = agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT
)

func ports(p ...uint32) []*agentv1.FirewallPortRange {
	var out []*agentv1.FirewallPortRange
	for i := 0; i < len(p); i += 2 {
		out = append(out, &agentv1.FirewallPortRange{From: p[i], To: p[i+1]})
	}
	return out
}

func rule(id string, dir agentv1.FirewallDirection, act agentv1.FirewallVerdict, pr agentv1.FirewallProtocol, pts []*agentv1.FirewallPortRange, srcs ...string) *agentv1.FirewallRule {
	return &agentv1.FirewallRule{Id: id, Direction: dir, Action: act, Protocol: pr, Ports: pts, Sources: srcs}
}

func with(r *agentv1.FirewallRule, f func(r *agentv1.FirewallRule)) *agentv1.FirewallRule {
	f(r)
	return r
}

var renderCases = map[string]*agentv1.FirewallRuleset{
	"basic": {InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{
		with(rule("ssh", in, accept, tcp, ports(22, 0)), func(r *agentv1.FirewallRule) { r.Comment = "SSH (all)" }),
		rule("web", in, accept, tcp, ports(80, 0, 443, 0, 8000, 8080), "10.0.0.0/8", "fd00::/8", "192.168.1.10"),
		with(rule("bad", in, drop, anyP, nil, "203.0.113.7"), func(r *agentv1.FirewallRule) { r.Log = true }),
	}},
	"outbound": {InputPolicy: pAcc, Rules: []*agentv1.FirewallRule{
		with(rule("no-smtp", out, reject, tcp, ports(25, 0)), func(r *agentv1.FirewallRule) { r.Destinations = []string{"198.51.100.0/24"} }),
		with(rule("wg", in, accept, udp, ports(51820, 51821)), func(r *agentv1.FirewallRule) { r.Interface = "eth1" }),
	}},
	"icmp_forward": {InputPolicy: pDrop, ForwardPolicy: pDrop, Rules: []*agentv1.FirewallRule{
		rule("icmp", in, accept, icmp, nil),
		rule("icmp4-lan", in, accept, icmp, nil, "192.168.0.0/16"),
	}},
	"empty": {},
}

// renderErrors lists the backends that must reject a case.
var renderErrors = map[string]map[string]string{
	"outbound":     {BackendFirewalld: "not supported"},
	"icmp_forward": {BackendUFW: "ICMP", BackendFirewalld: "forward_policy"},
}

func backendsForRender() []Backend {
	return []Backend{&Nftables{}, &UFW{}, &Firewalld{zone: "public"}}
}

func TestRenderGolden(t *testing.T) {
	for name, rs := range renderCases {
		for _, b := range backendsForRender() {
			t.Run(b.Name()+"_"+name, func(t *testing.T) {
				if err := ValidateRuleset(rs); err != nil {
					t.Fatalf("invalid test ruleset: %v", err)
				}
				plan, err := b.Render(Normalize(rs))
				if want, ok := renderErrors[name][b.Name()]; ok {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("Render error = %v, want %q", err, want)
					}
					return
				}
				if err != nil {
					t.Fatalf("Render: %v", err)
				}
				golden := filepath.Join("testdata", "golden", b.Name()+"_"+name+".txt")
				if *update {
					if err := os.WriteFile(golden, []byte(plan.Text), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				want, err := os.ReadFile(golden)
				if err != nil {
					t.Fatalf("read golden (run with -update): %v", err)
				}
				if d := cmp.Diff(string(want), plan.Text); d != "" {
					t.Errorf("rendered output differs from %s (-want +got):\n%s", golden, d)
				}
			})
		}
	}
}

func TestNftRoundTrip(t *testing.T) {
	for name, rs := range renderCases {
		t.Run(name, func(t *testing.T) {
			norm := Normalize(rs)
			text, err := renderNft(norm)
			if err != nil {
				t.Fatal(err)
			}
			st := parseNftRuleset(text)
			if len(st.Foreign) != 0 {
				t.Errorf("foreign = %q, want none", st.Foreign)
			}
			want := proto.Clone(norm).(*agentv1.FirewallRuleset)
			if want.InputPolicy == agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED {
				want.InputPolicy = pAcc
			}
			if want.ForwardPolicy == agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED {
				want.ForwardPolicy = pAcc
			}
			if d := cmp.Diff(want, Normalize(st.Managed), protocmp.Transform()); d != "" {
				t.Errorf("round trip (-want +got):\n%s", d)
			}
		})
	}
}

func TestFirewalldRoundTrip(t *testing.T) {
	for name, rs := range renderCases {
		if _, bad := renderErrors[name][BackendFirewalld]; bad {
			continue
		}
		t.Run(name, func(t *testing.T) {
			norm := Normalize(rs)
			cmds, err := firewalldCommands(norm, "public")
			if err != nil {
				t.Fatal(err)
			}
			target := "default"
			var rich []string
			for _, c := range cmds {
				for _, a := range c {
					if v, ok := strings.CutPrefix(a, "--add-rich-rule="); ok {
						rich = append(rich, v)
					}
					if v, ok := strings.CutPrefix(a, "--set-target="); ok {
						target = v
					}
				}
			}
			st := parseFirewalldState("public", target, strings.Join(rich, "\n"), "", norm)
			want := proto.Clone(norm).(*agentv1.FirewallRuleset)
			if d := cmp.Diff(want, Normalize(st.Managed), protocmp.Transform()); d != "" {
				t.Errorf("round trip (-want +got):\n%s", d)
			}
		})
	}
}

func TestParseNftFixture(t *testing.T) {
	st := parseNftRuleset(fixture(t, "nftables/ruleset.txt"))
	want := &agentv1.FirewallRuleset{InputPolicy: pDrop, ForwardPolicy: pAcc, Rules: []*agentv1.FirewallRule{
		with(rule("ssh", in, accept, tcp, ports(22, 0)), func(r *agentv1.FirewallRule) { r.Comment = "SSH from anywhere" }),
		rule("web", in, accept, tcp, ports(80, 0, 443, 0, 8000, 8080), "10.0.0.0/8", "192.168.1.10", "fd00::/8"),
		rule("icmp", in, accept, icmp, nil),
		with(rule("bad", in, drop, anyP, nil, "203.0.113.7"), func(r *agentv1.FirewallRule) { r.Log = true }),
		with(rule("wg", in, reject, udp, ports(51820, 0)), func(r *agentv1.FirewallRule) { r.Interface = "eth1" }),
		rule("pg", in, accept, tcp, ports(5432, 0)),
		with(rule("no-smtp", out, reject, tcp, ports(25, 0)), func(r *agentv1.FirewallRule) { r.Destinations = []string{"198.51.100.0/24"} }),
	}}
	if d := cmp.Diff(Normalize(want), Normalize(st.Managed), protocmp.Transform()); d != "" {
		t.Errorf("managed (-want +got):\n%s", d)
	}
	wantForeign := []string{
		"ip filter chain INPUT: type filter hook input priority filter; policy accept;",
		`ip filter chain INPUT: iifname "docker0" accept`,
		"ip filter chain DOCKER-USER: return",
		"inet f2b-table chain f2b-chain: type filter hook input priority filter - 1; policy accept;",
		"inet f2b-table chain f2b-chain: tcp dport 22 ip saddr @addr-set-sshd reject",
		`modified managed rule redis: inet zenitdeck chain input: tcp dport 6379 accept comment "zenitdeck:redis"`,
		`modified managed rule redis: inet zenitdeck chain input: udp dport 6379 accept comment "zenitdeck:redis"`,
		"unmanaged rule in inet zenitdeck chain input: tcp dport 3306 accept",
	}
	if d := cmp.Diff(wantForeign, st.Foreign); d != "" {
		t.Errorf("foreign (-want +got):\n%s", d)
	}
}

func TestParseUfwFixture(t *testing.T) {
	tuples := append(parseUfwTuples(fixture(t, "ufw/user.rules"), false), parseUfwTuples(fixture(t, "ufw/user6.rules"), true)...)
	st := parseUfwState(tuples, fixture(t, "ufw/default"))
	want := &agentv1.FirewallRuleset{InputPolicy: pDrop, ForwardPolicy: pDrop, Rules: []*agentv1.FirewallRule{
		with(rule("ssh", in, accept, tcp, ports(22, 0), "10.0.0.0/8", "fd00::/8"), func(r *agentv1.FirewallRule) { r.Comment = "SSH" }),
		rule("web", in, accept, tcp, ports(80, 0, 443, 0)),
		with(rule("bad", in, drop, anyP, nil, "203.0.113.7"), func(r *agentv1.FirewallRule) { r.Log = true; r.Interface = "eth0" }),
		rule("out", out, reject, udp, ports(9000, 9100)),
	}}
	if d := cmp.Diff(Normalize(want), Normalize(st.Managed), protocmp.Transform()); d != "" {
		t.Errorf("managed (-want +got):\n%s", d)
	}
	wantForeign := []string{
		"v4: allow tcp 8080 0.0.0.0/0 any 0.0.0.0/0 in",
		"v4: allow tcp 22 0.0.0.0/0 any 0.0.0.0/0 OpenSSH - in",
		"modified managed rule mail: v4: allow any 25 0.0.0.0/0 any 0.0.0.0/0 in (comment: zenitdeck:mail)",
		"default routed: REJECT",
	}
	if d := cmp.Diff(wantForeign, st.Foreign); d != "" {
		t.Errorf("foreign (-want +got):\n%s", d)
	}
}

func TestParseFirewalldFixture(t *testing.T) {
	last := &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
		with(rule("ssh", in, accept, tcp, ports(22, 0), "10.0.0.0/8", "fd00::/8"), func(r *agentv1.FirewallRule) { r.Comment = "SSH" }),
		rule("web", in, accept, tcp, ports(80, 0, 443, 0)),
		rule("bad", in, drop, anyP, nil, "203.0.113.7"),
		rule("icmp", in, accept, icmp, nil),
		rule("udp-rej", in, reject, udp, ports(5000, 5010)),
	}}
	st := parseFirewalldState("public", "default\n", fixture(t, "firewalld/rich_rules.txt"), fixture(t, "firewalld/list_all.txt"), last)
	want := &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
		with(rule("ssh", in, accept, tcp, ports(22, 0), "10.0.0.0/8", "fd00::/8"), func(r *agentv1.FirewallRule) { r.Comment = "SSH" }),
		rule("web", in, accept, tcp, ports(80, 0, 443, 0)),
		with(rule("bad", in, drop, anyP, nil, "203.0.113.7"), func(r *agentv1.FirewallRule) { r.Log = true }),
		rule("icmp", in, accept, icmp, nil),
	}}
	if d := cmp.Diff(Normalize(want), Normalize(st.Managed), protocmp.Transform()); d != "" {
		t.Errorf("managed (-want +got):\n%s", d)
	}
	for _, w := range []string{
		"zone public target: default",
		"zone public: services: cockpit dhcpv6-client ssh",
		`zone public: rule family="ipv4" source address="192.0.2.50" service name="http" accept`,
		`modified managed rule udp-rej: zone public: rule priority="-31996" port port="5000-5010" protocol="udp" reject`,
	} {
		found := false
		for _, f := range st.Foreign {
			if f == w {
				found = true
			}
		}
		if !found {
			t.Errorf("foreign rules miss %q; got %q", w, st.Foreign)
		}
	}
	for _, f := range st.Foreign {
		if strings.Contains(f, `priority="-32000"`) && !strings.HasPrefix(f, "modified") {
			t.Errorf("managed rule listed as foreign: %q", f)
		}
	}
}

func TestValidateRuleset(t *testing.T) {
	ok := func() *agentv1.FirewallRule { return rule("ok", in, accept, tcp, ports(22, 0)) }
	tests := []struct {
		name string
		rs   *agentv1.FirewallRuleset
		want string
	}{
		{"nil", nil, "ruleset missing"},
		{"valid", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{ok()}}, ""},
		{"bad policy", &agentv1.FirewallRuleset{InputPolicy: 7}, "invalid input_policy"},
		{"bad id", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Id = "Bad_ID" })}}, "invalid id"},
		{"dup id", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{ok(), ok()}}, "duplicate id"},
		{"no direction", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Direction = 0 })}}, "direction"},
		{"no action", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Action = 0 })}}, "action"},
		{"ports with any", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Protocol = anyP })}}, "only allowed with TCP or UDP"},
		{"port 0", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Ports = ports(0, 0) })}}, "invalid port"},
		{"port range reversed", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Ports = ports(90, 80) })}}, "invalid range"},
		{"port too big", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Ports = ports(70000, 0) })}}, "invalid port"},
		{"too many ports", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) {
			r.Ports = ports(1, 0, 2, 0, 3, 0, 4, 0, 5, 0, 6, 0, 7, 0, 8, 0, 9, 0, 10, 0, 11, 0, 12, 0, 13, 0, 14, 0, 15, 0, 16, 0)
		})}}, "too many ports"},
		{"bad cidr", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Sources = []string{"10.0.0.0/33"} })}}, "invalid CIDR"},
		{"host bits", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Sources = []string{"10.0.0.1/8"} })}}, "host bits"},
		{"injection", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Sources = []string{"1.2.3.4; flush ruleset"} })}}, "invalid address"},
		{"zone", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Sources = []string{"fe80::1%eth0"} })}}, "unsupported address"},
		{"family mismatch", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) {
			r.Sources = []string{"10.0.0.0/8"}
			r.Destinations = []string{"fd00::1"}
		})}}, "same address families"},
		{"bad iface", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Interface = "eth0\"; drop" })}}, "interface"},
		{"bad comment", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Comment = `x" accept` })}}, "comment"},
		{"long comment", &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{with(ok(), func(r *agentv1.FirewallRule) { r.Comment = strings.Repeat("a", 65) })}}, "comment"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRuleset(tt.rs)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestValidateApply(t *testing.T) {
	rs := &agentv1.FirewallRuleset{}
	tests := []struct {
		name string
		a    *agentv1.FirewallApply
		want string
	}{
		{"ok default", &agentv1.FirewallApply{Ruleset: rs, ApplyId: "apply-0001"}, ""},
		{"ok 600", &agentv1.FirewallApply{Ruleset: rs, ApplyId: "apply-0001", RollbackAfterSeconds: 600}, ""},
		{"too short", &agentv1.FirewallApply{Ruleset: rs, ApplyId: "apply-0001", RollbackAfterSeconds: 29}, "rollback_after_seconds"},
		{"too long", &agentv1.FirewallApply{Ruleset: rs, ApplyId: "apply-0001", RollbackAfterSeconds: 601}, "rollback_after_seconds"},
		{"bad id", &agentv1.FirewallApply{Ruleset: rs, ApplyId: "x;y"}, "apply_id"},
		{"no ruleset", &agentv1.FirewallApply{ApplyId: "apply-0001"}, "ruleset missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateApply(tt.a)
			if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	rs := &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{
		rule("a", in, accept, tcp, ports(443, 0, 80, 80, 443, 0), "fd00::/8", "10.0.0.1/32", "10.0.0.0/8"),
	}}
	got := Normalize(rs).GetRules()[0]
	if d := cmp.Diff([]string{"10.0.0.0/8", "10.0.0.1", "fd00::/8"}, got.GetSources()); d != "" {
		t.Errorf("sources: %s", d)
	}
	if d := cmp.Diff(ports(80, 0, 443, 0), got.GetPorts(), protocmp.Transform()); d != "" {
		t.Errorf("ports: %s", d)
	}
	if rs.GetRules()[0].GetSources()[0] != "fd00::/8" {
		t.Error("Normalize modified its input")
	}
}

func TestUnifiedDiff(t *testing.T) {
	tests := []struct {
		name, a, b, want string
	}{
		{"equal", "x\n", "x\n", ""},
		{"change", "a\nb\nc\n", "a\nB\nc\n", "--- current\n+++ planned\n@@ -1,3 +1,3 @@\n a\n-b\n+B\n c\n"},
		{"add", "", "a\n", "--- current\n+++ planned\n@@ -1,0 +1,1 @@\n+a\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := unifiedDiff("current", "planned", tt.a, tt.b); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUnifiedDiffLargeCap(t *testing.T) {
	makeLines := func(prefix string, n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(prefix)
			b.WriteByte('\n')
		}
		return b.String()
	}
	// 4000x4000 exceeds maxDiffCells and must use fallbackDiff without allocating ~128 MiB.
	d := unifiedDiff("a", "b", makeLines("old", 4000), makeLines("new", 4000))
	if !strings.Contains(d, "@@ -1,4000 +1,4000 @@") || strings.Contains(d, "truncated") {
		t.Fatalf("unexpected 4000x4000 diff header: %.200s", d)
	}
	// >maxDiffLines must truncate each side cleanly.
	d2 := unifiedDiff("a", "b", makeLines("old", maxDiffLines+500), makeLines("new", maxDiffLines+250))
	if !strings.Contains(d2, "-... (500 lines truncated)") || !strings.Contains(d2, "+... (250 lines truncated)") {
		t.Fatalf("missing truncation markers in diff (len=%d)", len(d2))
	}
	// Input within maxDiffCells (401*401 = 160,801 <= 250,000) still uses exact LCS.
	a := makeLines("same", 400) + "only-a\n"
	b := makeLines("same", 400) + "only-b\n"
	d3 := unifiedDiff("a", "b", a, b)
	if !strings.Contains(d3, "-only-a\n+only-b\n") || strings.Contains(d3, "truncated") || strings.Contains(d3, "-same\n") {
		t.Fatalf("LCS diff within cap failed: %.300s", d3)
	}
}

// The fixture is the output of "firewall-offline-cmd --list-rich-rules"
// (firewalld 2.3.2) after adding the rules of golden/firewalld_basic.txt.
func TestParseFirewalldRealOutput(t *testing.T) {
	want := basicRuleset()
	st := parseFirewalldState("public", "DROP", fixture(t, "firewalld/rich_rules_fedora43_basic.txt"), "", want)
	if d := cmp.Diff(want, Normalize(st.Managed), protocmp.Transform()); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}
	if len(st.Foreign) != 0 {
		t.Errorf("foreign = %q", st.Foreign)
	}
}
