package firewall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// TemplateResolver returns the ruleset of a named template (*Manager).
type TemplateResolver interface {
	ResolveTemplate(ctx context.Context, name string) (Ruleset, error)
}

// DriftKind is the drift kind "firewall" for logical clusters
// (panel/internal/drift). Register it with drift.Registry.Register.
//
// Spec: exactly one of
//
//	{"ruleset": {...firewall.Ruleset...}}  desired ruleset inline
//	{"template": "k3s node"}              desired ruleset from a template
//
// Observed: the managed ruleset reported by the agent (FirewallGet).
//
// Reconciling is deliberately not offered by the drift rollout: a firewall
// change must go through the rollback protected apply with the reconnect
// confirmation (SECURITY.md 4.3), which a single reconcile action cannot
// provide. ReconcileAction returns drift.ErrNotReconcilable; operators apply
// the ruleset/template per server with FirewallService.ApplyFirewall.
type DriftKind struct {
	Limits    Limits
	Templates TemplateResolver
	// ResolveTimeout bounds a template lookup (default 10s).
	ResolveTimeout time.Duration
}

var _ drift.Kind = (*DriftKind)(nil)

// NewDriftKind returns the drift kind for a manager.
func NewDriftKind(m *Manager) *DriftKind {
	return &DriftKind{Limits: m.cfg.Limits(), Templates: m}
}

// DriftSpec is the spec of the firewall drift kind.
type DriftSpec struct {
	Ruleset  *Ruleset `json:"ruleset,omitempty"`
	Template string   `json:"template,omitempty"`
}

// DriftObserved is the observed state of the firewall drift kind.
type DriftObserved struct {
	Backend string `json:"backend"`
	Active  bool   `json:"active"`
	// Managed is the managed ruleset; null if none.
	Managed        *Ruleset `json:"managed"`
	PendingApplyID string   `json:"pending_apply_id,omitempty"`
}

// Name implements drift.Kind.
func (*DriftKind) Name() string { return "firewall" }

// Description implements drift.Kind.
func (*DriftKind) Description() string {
	return "Firewall ruleset (inline or template); changes are applied per server with automatic rollback"
}

// Schema implements drift.Kind.
func (*DriftKind) Schema() []byte {
	return []byte(`{"type":"object","additionalProperties":false,` +
		`"oneOf":[{"required":["ruleset"]},{"required":["template"]}],` +
		`"properties":{"template":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9._ -]{0,62}$"},` +
		`"ruleset":{"type":"object","additionalProperties":false,"required":["input_policy","rules"],"properties":{` +
		`"input_policy":{"enum":["accept","drop"]},"forward_policy":{"enum":["","accept","drop"]},` +
		`"rules":{"type":"array","items":{"type":"object","additionalProperties":false,` +
		`"required":["direction","action","protocol"],"properties":{` +
		`"id":{"type":"string","pattern":"^[a-z0-9][a-z0-9-]{0,31}$"},"direction":{"enum":["in","out"]},` +
		`"action":{"enum":["accept","drop","reject"]},"protocol":{"enum":["tcp","udp","icmp","any"]},` +
		`"ports":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["from"],` +
		`"properties":{"from":{"type":"integer","minimum":1,"maximum":65535},"to":{"type":"integer","minimum":0,"maximum":65535}}}},` +
		`"sources":{"type":"array","items":{"type":"string"}},"destinations":{"type":"array","items":{"type":"string"}},` +
		`"interface":{"type":"string"},"comment":{"type":"string","maxLength":64},"log":{"type":"boolean"}}}}}}}}`)
}

func (k *DriftKind) parse(spec json.RawMessage) (DriftSpec, error) {
	var s DriftSpec
	if err := decodeStrict(spec, &s); err != nil {
		return DriftSpec{}, err
	}
	if (s.Ruleset == nil) == (s.Template == "") {
		return DriftSpec{}, errors.New("exactly one of ruleset and template is required")
	}
	return s, nil
}

func (k *DriftKind) resolve(s DriftSpec) (Ruleset, error) {
	if s.Ruleset != nil {
		return *s.Ruleset, nil
	}
	if k.Templates == nil {
		return Ruleset{}, errors.New("firewall templates are not available")
	}
	t := k.ResolveTimeout
	if t <= 0 {
		t = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), t)
	defer cancel()
	rs, err := k.Templates.ResolveTemplate(ctx, s.Template)
	if err != nil {
		return Ruleset{}, fmt.Errorf("template %q: %w", s.Template, err)
	}
	return rs, nil
}

// Validate implements drift.Kind.
func (k *DriftKind) Validate(spec json.RawMessage, _ drift.Limits) (json.RawMessage, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	if s.Ruleset != nil {
		n, err := Normalize(*s.Ruleset, k.Limits)
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(DriftSpec{Ruleset: &n})
		return b, nil
	}
	if !ValidTemplateName(s.Template) {
		return nil, fmt.Errorf("invalid template name %q", truncate(s.Template, 64))
	}
	if _, err := k.resolve(s); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(DriftSpec{Template: s.Template})
	return b, nil
}

// ObserveAction implements drift.Kind.
func (k *DriftKind) ObserveAction(spec json.RawMessage) (drift.Action, func(*agentv1.ActionResult) (json.RawMessage, error), error) {
	if _, err := k.parse(spec); err != nil {
		return drift.Action{}, nil, err
	}
	act := drift.Action{
		Summary: "read firewall state",
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Firewall{Firewall: &agentv1.FirewallAction{
				Op: &agentv1.FirewallAction_Get{Get: &agentv1.FirewallGet{}}}}
		},
	}
	decode := func(res *agentv1.ActionResult) (json.RawMessage, error) {
		st, err := stateFromProto(res.GetFirewallState())
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(DriftObserved{Backend: st.Backend, Active: st.Active, Managed: st.Managed, PendingApplyID: st.PendingApplyID})
		return b, err
	}
	return act, decode, nil
}

// Compare implements drift.Kind.
func (k *DriftKind) Compare(spec, observed json.RawMessage) ([]drift.Diff, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	want, err := k.resolve(s)
	if err != nil {
		return nil, err
	}
	want = Canonicalize(want)
	var obs DriftObserved
	if err := json.Unmarshal(observed, &obs); err != nil {
		return nil, fmt.Errorf("invalid observed state: %w", err)
	}
	if obs.Managed == nil {
		return []drift.Diff{{Path: "ruleset", Expected: fmt.Sprintf("%d rules, input policy %s", len(want.Rules), want.InputPolicy), Actual: "<not managed>"}}, nil
	}
	got := Canonicalize(*obs.Managed)
	var diffs []drift.Diff
	if obs.PendingApplyID != "" {
		diffs = append(diffs, drift.Diff{Path: "pending_apply", Expected: "<none>", Actual: obs.PendingApplyID})
	}
	d := Diff(&got, want)
	if d.InputPolicyChanged {
		diffs = append(diffs, drift.Diff{Path: "input_policy", Expected: string(want.InputPolicy), Actual: string(got.InputPolicy)})
	}
	if d.ForwardPolicyChanged {
		diffs = append(diffs, drift.Diff{Path: "forward_policy", Expected: policyText(want.ForwardPolicy), Actual: policyText(got.ForwardPolicy)})
	}
	for _, r := range d.Added {
		diffs = append(diffs, drift.Diff{Path: "rules." + r.ID, Expected: ruleText(r), Actual: "<missing>"})
	}
	for _, r := range d.Removed {
		diffs = append(diffs, drift.Diff{Path: "rules." + r.ID, Expected: "<absent>", Actual: ruleText(r)})
	}
	if d.Reordered {
		diffs = append(diffs, drift.Diff{Path: "rules", Expected: "rule order as configured", Actual: "different order"})
	}
	return diffs, nil
}

// ReconcileAction implements drift.Kind: firewall drift is never reconciled
// by a plain action (see DriftKind).
func (*DriftKind) ReconcileAction(_, _ json.RawMessage, _ drift.Limits) (drift.Action, error) {
	return drift.Action{}, fmt.Errorf("%w: firewall changes need the rollback protected apply (FirewallService.ApplyFirewall)", drift.ErrNotReconcilable)
}

func policyText(p Policy) string {
	if p == PolicyUnchanged {
		return "<unchanged>"
	}
	return string(p)
}

// ruleText renders a rule compactly for diffs and logs.
func ruleText(r Rule) string {
	s := fmt.Sprintf("%s %s %s", r.Direction, r.Action, r.Protocol)
	if len(r.Ports) > 0 {
		s += " ports"
		for i, p := range r.Ports {
			if i > 0 {
				s += ","
			} else {
				s += " "
			}
			s += p.String()
		}
	}
	if len(r.Sources) > 0 {
		s += fmt.Sprintf(" from %v", r.Sources)
	}
	if len(r.Destinations) > 0 {
		s += fmt.Sprintf(" to %v", r.Destinations)
	}
	if r.Interface != "" {
		s += " if " + r.Interface
	}
	if r.Log {
		s += " log"
	}
	if r.Comment != "" {
		s += " (" + r.Comment + ")"
	}
	return truncate(s, 400)
}
