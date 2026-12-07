package firewallapi

import (
	"encoding/json"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// rulesetFromProto converts the API ruleset; enum values outside the known
// set are reported as errors (validation happens in firewall.Normalize).
func rulesetFromProto(m *apiv1.FirewallRuleset) (firewall.Ruleset, error) {
	if m == nil {
		return firewall.Ruleset{}, fmt.Errorf("ruleset is required")
	}
	rs := firewall.Ruleset{Rules: make([]firewall.Rule, 0, len(m.GetRules()))}
	var err error
	if rs.InputPolicy, err = policyFromProto(m.GetInputPolicy()); err != nil {
		return firewall.Ruleset{}, fmt.Errorf("input_policy: %w", err)
	}
	if rs.ForwardPolicy, err = policyFromProto(m.GetForwardPolicy()); err != nil {
		return firewall.Ruleset{}, fmt.Errorf("forward_policy: %w", err)
	}
	for i, r := range m.GetRules() {
		n := firewall.Rule{ID: r.GetId(), Sources: r.GetSources(), Destinations: r.GetDestinations(),
			Interface: r.GetInterface(), Comment: r.GetComment(), Log: r.GetLog()}
		switch r.GetDirection() {
		case apiv1.FirewallDirection_FIREWALL_DIRECTION_IN:
			n.Direction = firewall.DirectionIn
		case apiv1.FirewallDirection_FIREWALL_DIRECTION_OUT:
			n.Direction = firewall.DirectionOut
		default:
			return firewall.Ruleset{}, fmt.Errorf("rule %d: direction is required", i+1)
		}
		switch r.GetAction() {
		case apiv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT:
			n.Action = firewall.VerdictAccept
		case apiv1.FirewallVerdict_FIREWALL_VERDICT_DROP:
			n.Action = firewall.VerdictDrop
		case apiv1.FirewallVerdict_FIREWALL_VERDICT_REJECT:
			n.Action = firewall.VerdictReject
		default:
			return firewall.Ruleset{}, fmt.Errorf("rule %d: action is required", i+1)
		}
		switch r.GetProtocol() {
		case apiv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP:
			n.Protocol = firewall.ProtocolTCP
		case apiv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP:
			n.Protocol = firewall.ProtocolUDP
		case apiv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP:
			n.Protocol = firewall.ProtocolICMP
		case apiv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY:
			n.Protocol = firewall.ProtocolAny
		default:
			return firewall.Ruleset{}, fmt.Errorf("rule %d: protocol is required", i+1)
		}
		for _, p := range r.GetPorts() {
			if p.GetFrom() > 65535 || p.GetTo() > 65535 {
				return firewall.Ruleset{}, fmt.Errorf("rule %d: port out of range", i+1)
			}
			n.Ports = append(n.Ports, firewall.PortRange{From: uint16(p.GetFrom()), To: uint16(p.GetTo())})
		}
		rs.Rules = append(rs.Rules, n)
	}
	return rs, nil
}

func policyFromProto(p apiv1.FirewallPolicy) (firewall.Policy, error) {
	switch p {
	case apiv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED:
		return firewall.PolicyUnchanged, nil
	case apiv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT:
		return firewall.PolicyAccept, nil
	case apiv1.FirewallPolicy_FIREWALL_POLICY_DROP:
		return firewall.PolicyDrop, nil
	}
	return "", fmt.Errorf("unknown policy %d", p)
}

func policyToProto(p firewall.Policy) apiv1.FirewallPolicy {
	switch p {
	case firewall.PolicyAccept:
		return apiv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT
	case firewall.PolicyDrop:
		return apiv1.FirewallPolicy_FIREWALL_POLICY_DROP
	}
	return apiv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED
}

func rulesetToProto(rs *firewall.Ruleset) *apiv1.FirewallRuleset {
	if rs == nil {
		return nil
	}
	out := &apiv1.FirewallRuleset{InputPolicy: policyToProto(rs.InputPolicy), ForwardPolicy: policyToProto(rs.ForwardPolicy)}
	for _, r := range rs.Rules {
		out.Rules = append(out.Rules, ruleToProto(r))
	}
	return out
}

func ruleToProto(r firewall.Rule) *apiv1.FirewallRule {
	pr := &apiv1.FirewallRule{Id: r.ID, Direction: directionToProto(r.Direction), Action: verdictToProto(r.Action),
		Protocol: protocolToProto(r.Protocol), Sources: r.Sources, Destinations: r.Destinations,
		Interface: r.Interface, Comment: r.Comment, Log: r.Log}
	for _, p := range r.Ports {
		pr.Ports = append(pr.Ports, &apiv1.FirewallPortRange{From: uint32(p.From), To: uint32(p.To)})
	}
	return pr
}

func directionToProto(d firewall.Direction) apiv1.FirewallDirection {
	switch d {
	case firewall.DirectionIn:
		return apiv1.FirewallDirection_FIREWALL_DIRECTION_IN
	case firewall.DirectionOut:
		return apiv1.FirewallDirection_FIREWALL_DIRECTION_OUT
	}
	return apiv1.FirewallDirection_FIREWALL_DIRECTION_UNSPECIFIED
}

func verdictToProto(v firewall.Verdict) apiv1.FirewallVerdict {
	switch v {
	case firewall.VerdictAccept:
		return apiv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT
	case firewall.VerdictDrop:
		return apiv1.FirewallVerdict_FIREWALL_VERDICT_DROP
	case firewall.VerdictReject:
		return apiv1.FirewallVerdict_FIREWALL_VERDICT_REJECT
	}
	return apiv1.FirewallVerdict_FIREWALL_VERDICT_UNSPECIFIED
}

func protocolToProto(p firewall.Protocol) apiv1.FirewallProtocol {
	switch p {
	case firewall.ProtocolTCP:
		return apiv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP
	case firewall.ProtocolUDP:
		return apiv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP
	case firewall.ProtocolICMP:
		return apiv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP
	case firewall.ProtocolAny:
		return apiv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY
	}
	return apiv1.FirewallProtocol_FIREWALL_PROTOCOL_UNSPECIFIED
}

func warningsToProto(ws []firewall.Warning) []*apiv1.FirewallWarning {
	out := make([]*apiv1.FirewallWarning, 0, len(ws))
	for _, w := range ws {
		pw := &apiv1.FirewallWarning{Code: w.Code, Direction: directionToProto(w.Direction), Protocol: protocolToProto(w.Protocol),
			Port: uint32(w.Port), RuleIndex: int32(w.RuleIndex), Message: w.Message}
		switch w.Kind {
		case firewall.KindSSH:
			pw.Kind = apiv1.FirewallWarningKind_FIREWALL_WARNING_KIND_SSH
		case firewall.KindPanel:
			pw.Kind = apiv1.FirewallWarningKind_FIREWALL_WARNING_KIND_PANEL
		case firewall.KindKubernetes:
			pw.Kind = apiv1.FirewallWarningKind_FIREWALL_WARNING_KIND_KUBERNETES
		}
		switch w.Severity {
		case firewall.SeverityBlocked:
			pw.Severity = apiv1.FirewallWarningSeverity_FIREWALL_WARNING_SEVERITY_BLOCKED
		case firewall.SeverityRestricted:
			pw.Severity = apiv1.FirewallWarningSeverity_FIREWALL_WARNING_SEVERITY_RESTRICTED
		}
		out = append(out, pw)
	}
	return out
}

func diffToProto(d firewall.RulesetDiff) *apiv1.FirewallRulesetDiff {
	out := &apiv1.FirewallRulesetDiff{InputPolicyChanged: d.InputPolicyChanged, ForwardPolicyChanged: d.ForwardPolicyChanged,
		Reordered: d.Reordered, Unchanged: d.Unchanged}
	for _, r := range d.Added {
		out.Added = append(out.Added, ruleToProto(r))
	}
	for _, r := range d.Removed {
		out.Removed = append(out.Removed, ruleToProto(r))
	}
	return out
}

func applyStateToProto(s string) apiv1.FirewallApplyState {
	switch firewall.ApplyState(s) {
	case firewall.StatePlanned:
		return apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_PLANNED
	case firewall.StateApplied:
		return apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_APPLIED
	case firewall.StateConfirmed:
		return apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_CONFIRMED
	case firewall.StateRolledBack:
		return apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_ROLLED_BACK
	case firewall.StateFailed:
		return apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_FAILED
	}
	return apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_UNSPECIFIED
}

func applyToProto(a sqlc.FirewallApply) *apiv1.FirewallApply {
	out := &apiv1.FirewallApply{
		Id: a.ID.String(), ServerId: a.ServerID.String(), State: applyStateToProto(a.State), RulesetHash: a.RulesetHash,
		TemplateName: a.TemplateName, RollbackAfterSeconds: uint32(max(a.RollbackAfterSeconds, 0)),
		RollbackDeadline: tsPtr(a.RollbackDeadline), Error: a.Error, CreatedBy: a.CreatedBy,
		CreatedAt: timestamppb.New(a.CreatedAt), UpdatedAt: timestamppb.New(a.UpdatedAt),
		AppliedAt: tsPtr(a.AppliedAt), FinishedAt: tsPtr(a.FinishedAt),
	}
	if rs, err := firewall.ParseRuleset(a.Ruleset); err == nil {
		out.Ruleset = rulesetToProto(&rs)
	}
	if a.PreviousRuleset != nil {
		if rs, err := firewall.ParseRuleset(a.PreviousRuleset); err == nil {
			out.PreviousRuleset = rulesetToProto(&rs)
		}
	}
	var ws []firewall.Warning
	if err := json.Unmarshal(a.Warnings, &ws); err == nil {
		out.Warnings = warningsToProto(ws)
	}
	if a.JobID.Valid {
		out.JobId = a.JobID.UUID.String()
	}
	if a.RevertsApplyID.Valid {
		out.RevertsApplyId = a.RevertsApplyID.UUID.String()
	}
	return out
}

func templateToProto(t sqlc.FirewallTemplate) *apiv1.FirewallTemplate {
	out := &apiv1.FirewallTemplate{Id: t.ID.String(), Name: t.Name, Description: t.Description, CreatedBy: t.CreatedBy,
		UpdatedBy: t.UpdatedBy, CreatedAt: timestamppb.New(t.CreatedAt), UpdatedAt: timestamppb.New(t.UpdatedAt)}
	if rs, err := firewall.ParseRuleset(t.Ruleset); err == nil {
		out.Ruleset = rulesetToProto(&rs)
	}
	return out
}

func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func tsNow(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }
