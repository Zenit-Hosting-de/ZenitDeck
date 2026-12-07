package firewall

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type mapTemplates map[string]Ruleset

func (m mapTemplates) ResolveTemplate(_ context.Context, name string) (Ruleset, error) {
	rs, ok := m[name]
	if !ok {
		return Ruleset{}, ErrTemplateNotFound
	}
	return rs, nil
}

func TestDriftKindRegisters(t *testing.T) {
	r := drift.DefaultRegistry()
	if err := r.Register(&DriftKind{Limits: testLimits()}); err != nil {
		t.Fatal(err)
	}
	if k, ok := r.Get("firewall"); !ok || k.Description() == "" || !json.Valid(k.Schema()) {
		t.Fatal("firewall kind not registered properly")
	}
}

func TestDriftKindValidate(t *testing.T) {
	k := &DriftKind{Limits: testLimits(), Templates: mapTemplates{"webserver": Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{}}}}
	tests := []struct {
		name string
		spec string
		want string // substring of the normalized spec, or of the error with "!" prefix
	}{
		{"inline", `{"ruleset":{"input_policy":"drop","rules":[{"direction":"in","action":"accept","protocol":"tcp","ports":[{"from":22}]}]}}`, `"id":"r`},
		{"template", `{"template":"webserver"}`, `{"template":"webserver"}`},
		{"unknown template", `{"template":"nope"}`, "!not found"},
		{"both", `{"template":"webserver","ruleset":{"input_policy":"drop","rules":[]}}`, "!exactly one"},
		{"none", `{}`, "!exactly one"},
		{"unknown field", `{"rules":[]}`, "!unknown field"},
		{"invalid ruleset", `{"ruleset":{"input_policy":"drop","rules":[{"direction":"in","action":"accept","protocol":"tcp","sources":["10.0.0.1/8"]}]}}`, "!host bits"},
		{"invalid template name", `{"template":"../x"}`, "!invalid template name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := k.Validate(json.RawMessage(tc.spec), drift.Limits{})
			if strings.HasPrefix(tc.want, "!") {
				if err == nil || !strings.Contains(err.Error(), tc.want[1:]) {
					t.Fatalf("Validate() err = %v, want %q", err, tc.want[1:])
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("normalized %s does not contain %s", out, tc.want)
			}
		})
	}
}

func TestDriftKindObserveCompare(t *testing.T) {
	want := mustNormalize(t, Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{
		{ID: "ssh", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 22}}},
		{ID: "web", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 443}}},
	}})
	k := &DriftKind{Limits: testLimits(), Templates: mapTemplates{"web": want}}
	spec, err := k.Validate(json.RawMessage(`{"template":"web"}`), drift.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	act, decode, err := k.ObserveAction(spec)
	if err != nil {
		t.Fatal(err)
	}
	env := &agentv1.ActionEnvelope{}
	act.Set(env)
	if env.GetFirewall().GetGet() == nil {
		t.Fatal("observe action is not FirewallGet")
	}

	drifted := RulesetToAgent(Ruleset{InputPolicy: PolicyAccept, Rules: []Rule{want.Rules[0],
		{ID: "db", Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 3306}}}}})
	tests := []struct {
		name  string
		state *agentv1.FirewallState
		paths []string
	}{
		{"in sync", &agentv1.FirewallState{Backend: "ufw", Active: true, Managed: RulesetToAgent(want)}, nil},
		{"not managed", &agentv1.FirewallState{Backend: "ufw"}, []string{"ruleset"}},
		{"drifted", &agentv1.FirewallState{Backend: "ufw", Managed: drifted}, []string{"input_policy", "rules.web", "rules.db"}},
		{"pending apply", &agentv1.FirewallState{Backend: "ufw", Managed: RulesetToAgent(want), Pending: &agentv1.FirewallPending{ApplyId: "0193-abc-def"}},
			[]string{"pending_apply"}},
		{"reordered", &agentv1.FirewallState{Managed: RulesetToAgent(Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{want.Rules[1], want.Rules[0]}})}, []string{"rules"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			obs, err := decode(&agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK,
				Result: &agentv1.ActionResult_FirewallState{FirewallState: tc.state}})
			if err != nil {
				t.Fatal(err)
			}
			diffs, err := k.Compare(spec, obs)
			if err != nil {
				t.Fatal(err)
			}
			var paths []string
			for _, d := range diffs {
				paths = append(paths, d.Path)
			}
			if strings.Join(paths, ",") != strings.Join(tc.paths, ",") {
				t.Fatalf("diff paths %v, want %v (%+v)", paths, tc.paths, diffs)
			}
		})
	}
	if _, err := decode(&agentv1.ActionResult{}); err == nil {
		t.Fatal("missing state accepted")
	}
	if _, err := k.ReconcileAction(spec, nil, drift.Limits{}); !errors.Is(err, drift.ErrNotReconcilable) {
		t.Fatalf("ReconcileAction err = %v", err)
	}
}
