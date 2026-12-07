package firewall

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func testLimits() Limits { return DefaultConfig().Limits() }

func tcpIn(ports ...PortRange) Rule {
	return Rule{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: ports}
}

func TestNormalizeErrors(t *testing.T) {
	many := make([]Rule, 201)
	for i := range many {
		many[i] = tcpIn(PortRange{From: uint16(i + 1)})
	}
	long := strings.Repeat("a", 65)
	tests := []struct {
		name string
		rs   Ruleset
		want string
	}{
		{"missing input policy", Ruleset{}, "input_policy"},
		{"bad input policy", Ruleset{InputPolicy: "reject"}, "input_policy"},
		{"bad forward policy", Ruleset{InputPolicy: PolicyDrop, ForwardPolicy: "maybe"}, "forward_policy"},
		{"too many rules", Ruleset{InputPolicy: PolicyDrop, Rules: many}, "at most 200 rules"},
		{"bad direction", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: "up", Action: VerdictAccept, Protocol: ProtocolTCP}}}, "direction"},
		{"bad action", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: "allow", Protocol: ProtocolTCP}}}, "action"},
		{"bad protocol", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: "sctp"}}}, "protocol"},
		{"ports with icmp", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolICMP, Ports: []PortRange{{From: 1}}}}}, "only allowed for tcp and udp"},
		{"ports with any", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolAny, Ports: []PortRange{{From: 1}}}}}, "only allowed for tcp and udp"},
		{"port zero", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{tcpIn(PortRange{From: 0})}}, "port 0"},
		{"reversed range", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{tcpIn(PortRange{From: 100, To: 50})}}, "invalid port range"},
		{"too many ports", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{tcpIn(make([]PortRange, 16)...)}}, "port ranges"},
		{"bad ip", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: []string{"1.2.3"}}}}, "invalid address"},
		{"bad cidr", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: []string{"10.0.0.0/33"}}}}, "invalid CIDR"},
		{"host bits", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: []string{"10.0.0.1/8"}}}}, "host bits"},
		{"zone", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: []string{"fe80::1%eth0"}}}}, "invalid address"},
		{"match all", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: []string{"0.0.0.0/0"}}}}, "every address"},
		{"shell chars in address", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: []string{"1.2.3.4;rm -rf /"}}}}, "invalid"},
		{"too many addresses", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: make([]string, 33)}}}, "at most 32 addresses"},
		{"mixed families", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Sources: []string{"10.0.0.0/8"}, Destinations: []string{"2001:db8::/32"}}}}, "address families"},
		{"bad interface", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Interface: "eth0; reboot"}}}, "interface"},
		{"long interface", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Interface: "abcdefghijklmnop"}}}, "interface"},
		{"comment quote", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Comment: `ssh"; drop`}}}, "comment may only"},
		{"comment newline", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Comment: "a\nb"}}}, "comment may only"},
		{"comment too long", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Comment: long}}}, "longer than 64"},
		{"bad id", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{{ID: "SSH", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP}}}, "invalid id"},
		{"duplicate rule", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{tcpIn(PortRange{From: 22}), tcpIn(PortRange{From: 22})}}, "duplicate of rule 1"},
		{"duplicate id", Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{
			{ID: "a", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP},
			{ID: "a", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolUDP}}}, "already used"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// make([]string, 33) contains empty strings; make them valid
			for i := range tc.rs.Rules {
				for j, s := range tc.rs.Rules[i].Sources {
					if s == "" {
						tc.rs.Rules[i].Sources[j] = "10.0.0." + string(rune('0'+j%10))
					}
				}
				for j, p := range tc.rs.Rules[i].Ports {
					if p.From == 0 && len(tc.rs.Rules[i].Ports) > 1 {
						tc.rs.Rules[i].Ports[j] = PortRange{From: uint16(j + 1)}
					}
				}
			}
			_, err := Normalize(tc.rs, testLimits())
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("error %v is not a ValidationError", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestNormalizeCanonical(t *testing.T) {
	tests := []struct {
		name string
		in   Rule
		want Rule // without ID
	}{
		{
			name: "ports merged and sorted",
			in:   tcpIn(PortRange{From: 443}, PortRange{From: 80}, PortRange{From: 81, To: 90}, PortRange{From: 85, To: 85}, PortRange{From: 444, To: 444}),
			want: Rule{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP,
				Ports: []PortRange{{From: 80, To: 90}, {From: 443, To: 444}}},
		},
		{
			name: "addresses canonical sorted unique",
			in: Rule{Direction: DirectionIn, Action: VerdictDrop, Protocol: ProtocolAny,
				Sources: []string{" 192.0.2.7 ", "10.0.0.0/8", "192.0.2.7/32", "::ffff:198.51.100.1", "2001:DB8::/32"}},
			want: Rule{Direction: DirectionIn, Action: VerdictDrop, Protocol: ProtocolAny,
				Sources: []string{"10.0.0.0/8", "192.0.2.7", "198.51.100.1", "2001:db8::/32"}},
		},
		{
			name: "comment trimmed",
			in:   Rule{Direction: DirectionOut, Action: VerdictReject, Protocol: ProtocolUDP, Comment: "  dns (53)  ", Interface: "eth0", Log: true},
			want: Rule{Direction: DirectionOut, Action: VerdictReject, Protocol: ProtocolUDP, Comment: "dns (53)", Interface: "eth0", Log: true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Normalize(Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{tc.in}}, testLimits())
			if err != nil {
				t.Fatal(err)
			}
			got := out.Rules[0]
			if !ruleIDRe.MatchString(got.ID) || !strings.HasPrefix(got.ID, "r") {
				t.Fatalf("derived id %q", got.ID)
			}
			got.ID = ""
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestNormalizeIDsStableAndIdempotent(t *testing.T) {
	rs := Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{tcpIn(PortRange{From: 22}), {ID: "web", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 443}}}}}
	a, err := Normalize(rs, testLimits())
	if err != nil {
		t.Fatal(err)
	}
	// The same rule gets the same derived id in a different ruleset.
	b, err := Normalize(Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{tcpIn(PortRange{From: 80}), tcpIn(PortRange{From: 22})}}, testLimits())
	if err != nil {
		t.Fatal(err)
	}
	if a.Rules[0].ID != b.Rules[1].ID {
		t.Fatalf("derived ids differ: %s vs %s", a.Rules[0].ID, b.Rules[1].ID)
	}
	if a.Rules[1].ID != "web" {
		t.Fatalf("explicit id changed: %s", a.Rules[1].ID)
	}
	again, err := Normalize(a, testLimits())
	if err != nil {
		t.Fatal(err)
	}
	if again.Hash() != a.Hash() {
		t.Fatal("Normalize is not idempotent")
	}
	parsed, err := ParseRuleset(a.JSON())
	if err != nil || parsed.Hash() != a.Hash() {
		t.Fatalf("JSON round trip: %v", err)
	}
	if Canonicalize(a).Hash() != a.Hash() {
		t.Fatal("Canonicalize changes a normalized ruleset")
	}
}

func TestParseRulesetStrict(t *testing.T) {
	for _, in := range []string{``, `{"input_policy":"drop","rules":[],"extra":1}`, `{"input_policy":"drop","rules":[]} {}`} {
		if _, err := ParseRuleset([]byte(in)); err == nil {
			t.Errorf("ParseRuleset(%q) accepted", in)
		}
	}
}

func TestTemplateNameAndDescription(t *testing.T) {
	for name, ok := range map[string]bool{"webserver": true, "k3s node": true, "a.b_c-d": true, "": false, " x": false,
		"x/y": false, strings.Repeat("a", 64): false} {
		if ValidTemplateName(name) != ok {
			t.Errorf("ValidTemplateName(%q) = %v", name, !ok)
		}
	}
	if err := ValidateDescription("line1\nline2"); err != nil {
		t.Error(err)
	}
	if err := ValidateDescription("bell\a"); err == nil {
		t.Error("control character accepted")
	}
	if err := ValidateDescription(strings.Repeat("x", 1001)); err == nil {
		t.Error("long description accepted")
	}
}
