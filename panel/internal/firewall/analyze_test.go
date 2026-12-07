package firewall

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

func mustNormalize(t *testing.T, rs Ruleset) Ruleset {
	t.Helper()
	n, err := Normalize(rs, testLimits())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type wantWarning struct {
	code      string
	direction Direction
	protocol  Protocol
	port      uint16
	rule      int
}

func TestAnalyze(t *testing.T) {
	base := Analysis{SSHPorts: []uint16{22}, PanelPort: 8443}
	withPanel := base
	withPanel.PanelPrefixes = []netip.Prefix{netip.MustParsePrefix("203.0.113.10/32")}
	k8s := base
	k8s.Kubernetes = true
	k8s.KubernetesPorts = []PortSpec{{Protocol: ProtocolTCP, Range: PortRange{From: 6443}}, {Protocol: ProtocolUDP, Range: PortRange{From: 8472}}}

	sshOK := Rule{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 22}}}
	tests := []struct {
		name string
		a    Analysis
		rs   Ruleset
		want []wantWarning
	}{
		{"accept policy, no rules", base, Ruleset{InputPolicy: PolicyAccept}, nil},
		{"drop policy without ssh rule", base, Ruleset{InputPolicy: PolicyDrop},
			[]wantWarning{{"ssh_blocked", DirectionIn, ProtocolTCP, 22, -1}}},
		{"drop policy with ssh rule", base, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{sshOK}}, nil},
		{"ssh port range covers", base, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 20, To: 30}}}}}, nil},
		{"any protocol accept covers", base, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolAny}}}, nil},
		{"udp 22 does not cover", base, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolUDP, Ports: []PortRange{{From: 22}}}}},
			[]wantWarning{{"ssh_blocked", DirectionIn, ProtocolTCP, 22, -1}}},
		{"ssh only from admin net", base, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 22}}, Sources: []string{"10.0.0.0/8"}}}},
			[]wantWarning{{"ssh_restricted", DirectionIn, ProtocolTCP, 22, 0}}},
		{"ssh only on interface", base, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 22}}, Interface: "wg0"}}},
			[]wantWarning{{"ssh_restricted", DirectionIn, ProtocolTCP, 22, 0}}},
		{"reject before accept", base, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{{Direction: DirectionIn, Action: VerdictReject, Protocol: ProtocolTCP}, sshOK}},
			[]wantWarning{{"ssh_blocked", DirectionIn, ProtocolTCP, 22, 0}}},
		{"partial drop before accept", base, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{{Direction: DirectionIn, Action: VerdictDrop, Protocol: ProtocolTCP, Sources: []string{"198.51.100.0/24"}}}},
			[]wantWarning{{"ssh_restricted", DirectionIn, ProtocolTCP, 22, 0}}},
		{"outgoing drop blocks panel", base, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{{Direction: DirectionOut, Action: VerdictDrop, Protocol: ProtocolTCP, Ports: []PortRange{{From: 8000, To: 9000}}}}},
			[]wantWarning{{"panel_blocked", DirectionOut, ProtocolTCP, 8443, 0}}},
		{"outgoing drop to other net, panel unknown", base, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{{Direction: DirectionOut, Action: VerdictDrop, Protocol: ProtocolAny, Destinations: []string{"198.51.100.0/24"}}}},
			[]wantWarning{{"panel_restricted", DirectionOut, ProtocolTCP, 8443, 0}}},
		{"outgoing drop to other net, panel known", withPanel, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{{Direction: DirectionOut, Action: VerdictDrop, Protocol: ProtocolAny, Destinations: []string{"198.51.100.0/24"}}}}, nil},
		{"outgoing drop to panel net, panel known", withPanel, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{{Direction: DirectionOut, Action: VerdictDrop, Protocol: ProtocolAny, Destinations: []string{"203.0.113.0/24"}}}},
			[]wantWarning{{"panel_blocked", DirectionOut, ProtocolTCP, 8443, 0}}},
		{"panel allowed before outgoing drop", withPanel, Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{
			{Direction: DirectionOut, Action: VerdictAccept, Protocol: ProtocolTCP, Destinations: []string{"203.0.113.10"}},
			{Direction: DirectionOut, Action: VerdictDrop, Protocol: ProtocolAny}}}, nil},
		{"kubernetes ports ignored on non-nodes", base, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{sshOK}}, nil},
		{"kubernetes ports on node", k8s, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{sshOK, {Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 6443}}}}},
			[]wantWarning{{"kubernetes_blocked", DirectionIn, ProtocolUDP, 8472, -1}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws := Analyze(mustNormalize(t, tc.rs), tc.a)
			var got []wantWarning
			for _, w := range ws {
				got = append(got, wantWarning{w.Code, w.Direction, w.Protocol, w.Port, w.RuleIndex})
				if w.Message == "" {
					t.Errorf("warning %s has no message", w.Code)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestMergeWarnings(t *testing.T) {
	panel := []Warning{{Code: "ssh_restricted", Kind: KindSSH, Severity: SeverityRestricted, Direction: DirectionIn, Protocol: ProtocolTCP, Port: 22}}
	agent := []Warning{
		{Code: "ssh_blocked", Kind: KindSSH, Severity: SeverityBlocked, Direction: DirectionIn, Protocol: ProtocolTCP, Port: 22, Message: "agent: x"},
		{Code: "kubernetes_blocked", Kind: KindKubernetes, Severity: SeverityBlocked, Direction: DirectionIn, Protocol: ProtocolTCP, Port: 10250},
	}
	got := MergeWarnings(panel, agent)
	if len(got) != 2 || got[0].Kind != KindKubernetes || got[1].Severity != SeverityBlocked || !strings.HasPrefix(got[1].Message, "agent") {
		t.Fatalf("unexpected merge result %+v", got)
	}
	if !HasBlocking(got) || HasBlocking(panel) {
		t.Fatal("HasBlocking")
	}
}

func TestDiff(t *testing.T) {
	a := Rule{ID: "a", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP}
	b := Rule{ID: "b", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolUDP}
	c := Rule{ID: "c", Direction: DirectionOut, Action: VerdictDrop, Protocol: ProtocolAny}
	tests := []struct {
		name              string
		old               *Ruleset
		next              Ruleset
		added, removed    int
		policy, reordered bool
		unchanged         bool
	}{
		{"nil old", nil, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{a}}, 1, 0, true, false, false},
		{"same", &Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{a, b}}, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{a, b}}, 0, 0, false, false, true},
		{"reordered", &Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{a, b}}, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{b, a}}, 0, 0, false, true, false},
		{"add and remove", &Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{a, b}}, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{a, c}}, 1, 1, false, false, false},
		{"policy", &Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{a}}, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{a}}, 0, 0, true, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Diff(tc.old, tc.next)
			if len(d.Added) != tc.added || len(d.Removed) != tc.removed || d.InputPolicyChanged != tc.policy ||
				d.Reordered != tc.reordered || d.Unchanged != tc.unchanged {
				t.Fatalf("unexpected diff %+v", d)
			}
		})
	}
}
