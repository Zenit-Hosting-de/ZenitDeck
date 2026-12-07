package firewall

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Agent errors.
var (
	// ErrNotConnected: the agent has no control stream (or lost it while the
	// action was in flight).
	ErrNotConnected = errors.New("agent not connected")
	// ErrRejected: the agent rejected the action or reported an error.
	ErrRejected = errors.New("rejected by agent")
)

// State is the firewall state reported by the agent.
type State struct {
	Backend string
	Active  bool
	// Managed is the managed ruleset (canonicalized); nil if none.
	Managed *Ruleset
	// Foreign are rules outside the managed part (native text).
	Foreign []string
	// PendingApplyID is set while an apply waits for its confirmation.
	PendingApplyID  string
	PendingDeadline time.Time
}

// AgentPlan is the agent's view of a ruleset (FirewallPlan).
type AgentPlan struct {
	Backend  string
	Rendered string
	Diff     string
	Warnings []Warning
	// Blocked: the agent refuses the ruleset without force.
	Blocked bool
}

// ApplyRequest is a FirewallApply action.
type ApplyRequest struct {
	ApplyID       string
	Ruleset       Ruleset
	RollbackAfter time.Duration
	Force         bool
	RequestedBy   string
	AuditID       string
}

// ApplyResult is the agent's answer to FirewallApply.
type ApplyResult struct {
	Backend  string
	Deadline time.Time
	Warnings []Warning
}

// Agent is the firewall view of a node agent. GatewayAgent implements it.
type Agent interface {
	IsConnected(agentID uuid.UUID) bool
	// Disconnect closes the control stream; the agent reconnects by itself.
	Disconnect(agentID uuid.UUID, reason string)
	Get(ctx context.Context, agentID uuid.UUID) (State, error)
	Plan(ctx context.Context, agentID uuid.UUID, rs Ruleset) (AgentPlan, error)
	Apply(ctx context.Context, agentID uuid.UUID, r ApplyRequest) (ApplyResult, error)
	Confirm(ctx context.Context, agentID uuid.UUID, applyID, by string) (State, error)
	Rollback(ctx context.Context, agentID uuid.UUID, applyID, by string) (State, error)
}

// Gateway is the subset of *gateway.Gateway used by GatewayAgent.
type Gateway interface {
	IsConnected(agentID uuid.UUID) bool
	Disconnect(agentID uuid.UUID, reason string)
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ Gateway = (*gateway.Gateway)(nil)

// GatewayAgent implements Agent with signed FirewallActions over the gateway.
type GatewayAgent struct {
	GW Gateway
	// RequestedBy is used for actions without a user (e.g. "system").
	RequestedBy string
}

var _ Agent = (*GatewayAgent)(nil)

// IsConnected implements Agent.
func (g *GatewayAgent) IsConnected(id uuid.UUID) bool { return g.GW.IsConnected(id) }

// Disconnect implements Agent.
func (g *GatewayAgent) Disconnect(id uuid.UUID, reason string) { g.GW.Disconnect(id, reason) }

func (g *GatewayAgent) exec(ctx context.Context, id uuid.UUID, by, auditID string, a *agentv1.FirewallAction) (*agentv1.ActionResult, error) {
	if by == "" {
		by = g.RequestedBy
	}
	res, err := g.GW.Execute(ctx, gateway.Request{AgentID: id, RequestedBy: by, AuditID: auditID,
		Set: func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Firewall{Firewall: a} }})
	switch {
	case errors.Is(err, gateway.ErrNotConnected), errors.Is(err, gateway.ErrDisconnected):
		return nil, fmt.Errorf("%w: %w", ErrNotConnected, err)
	case errors.Is(err, gateway.ErrRejected):
		return nil, fmt.Errorf("%w: %s", ErrRejected, strings.TrimPrefix(err.Error(), gateway.ErrRejected.Error()+": "))
	case err != nil:
		return nil, err
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := truncate(res.GetError(), 500)
		if msg == "" {
			msg = res.GetStatus().String()
		}
		return nil, fmt.Errorf("%w: %s", ErrRejected, msg)
	}
	return res, nil
}

// Get implements Agent.
func (g *GatewayAgent) Get(ctx context.Context, id uuid.UUID) (State, error) {
	res, err := g.exec(ctx, id, "", "", &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Get{Get: &agentv1.FirewallGet{}}})
	if err != nil {
		return State{}, err
	}
	return stateFromProto(res.GetFirewallState())
}

// Plan implements Agent.
func (g *GatewayAgent) Plan(ctx context.Context, id uuid.UUID, rs Ruleset) (AgentPlan, error) {
	res, err := g.exec(ctx, id, "", "", &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Plan{Plan: &agentv1.FirewallPlan{Ruleset: RulesetToAgent(rs)}}})
	if err != nil {
		return AgentPlan{}, err
	}
	p := res.GetFirewallPlan()
	if p == nil {
		return AgentPlan{}, errors.New("agent returned no firewall plan")
	}
	return AgentPlan{Backend: p.GetBackend(), Rendered: truncate(p.GetRendered(), 256<<10), Diff: truncate(p.GetDiff(), 256<<10),
		Warnings: warningsFromAgent(p.GetWarningDetails(), rs), Blocked: p.GetBlocked()}, nil
}

// Apply implements Agent.
func (g *GatewayAgent) Apply(ctx context.Context, id uuid.UUID, r ApplyRequest) (ApplyResult, error) {
	res, err := g.exec(ctx, id, r.RequestedBy, r.AuditID, &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Apply{Apply: &agentv1.FirewallApply{
		Ruleset: RulesetToAgent(r.Ruleset), RollbackAfterSeconds: uint32(r.RollbackAfter / time.Second), ApplyId: r.ApplyID, Force: r.Force,
	}}})
	if err != nil {
		return ApplyResult{}, err
	}
	a := res.GetFirewallApply()
	if a == nil {
		return ApplyResult{}, errors.New("agent returned no apply result")
	}
	if a.GetApplyId() != "" && a.GetApplyId() != r.ApplyID {
		return ApplyResult{}, fmt.Errorf("agent answered for apply %q", truncate(a.GetApplyId(), 64))
	}
	out := ApplyResult{Backend: a.GetBackend(), Warnings: warningsFromAgent(a.GetWarningDetails(), r.Ruleset)}
	if t := a.GetRollbackDeadline(); t != nil && t.IsValid() {
		out.Deadline = t.AsTime()
	}
	return out, nil
}

// Confirm implements Agent.
func (g *GatewayAgent) Confirm(ctx context.Context, id uuid.UUID, applyID, by string) (State, error) {
	res, err := g.exec(ctx, id, by, "", &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Confirm{Confirm: &agentv1.FirewallConfirm{ApplyId: applyID}}})
	if err != nil {
		return State{}, err
	}
	return stateFromProtoOptional(res.GetFirewallState())
}

// Rollback implements Agent.
func (g *GatewayAgent) Rollback(ctx context.Context, id uuid.UUID, applyID, by string) (State, error) {
	res, err := g.exec(ctx, id, by, "", &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Rollback{Rollback: &agentv1.FirewallRollback{ApplyId: applyID}}})
	if err != nil {
		return State{}, err
	}
	return stateFromProtoOptional(res.GetFirewallState())
}

func stateFromProtoOptional(s *agentv1.FirewallState) (State, error) {
	if s == nil {
		return State{}, nil
	}
	return stateFromProto(s)
}

// Bounds for agent controlled data (a compromised agent controls it).
const (
	maxForeignRules    = 2000
	maxForeignRuleLen  = 1024
	maxAgentRules      = 2000
	maxAgentWarnings   = 200
	maxAgentWarningLen = 500
)

func stateFromProto(s *agentv1.FirewallState) (State, error) {
	if s == nil {
		return State{}, errors.New("agent returned no firewall state")
	}
	st := State{Backend: truncate(s.GetBackend(), 32), Active: s.GetActive()}
	if m := s.GetManaged(); m != nil && (len(m.GetRules()) > 0 || m.GetInputPolicy() != agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED) {
		if len(m.GetRules()) > maxAgentRules {
			return State{}, errors.New("agent reported too many rules")
		}
		rs := Canonicalize(RulesetFromAgent(m))
		st.Managed = &rs
	}
	for i, l := range s.GetForeignRules() {
		if i >= maxForeignRules {
			break
		}
		st.Foreign = append(st.Foreign, truncate(sanitizeLine(l), maxForeignRuleLen))
	}
	if p := s.GetPending(); p != nil && p.GetApplyId() != "" {
		st.PendingApplyID = truncate(p.GetApplyId(), 64)
		if t := p.GetRollbackDeadline(); t != nil && t.IsValid() {
			st.PendingDeadline = t.AsTime()
		}
	}
	return st, nil
}

func sanitizeLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// warningsFromAgent converts agent warnings (kind OTHER is dropped: those are
// backend notes, not lockouts).
func warningsFromAgent(in []*agentv1.FirewallWarning, rs Ruleset) []Warning {
	var out []Warning
	for i, w := range in {
		if i >= maxAgentWarnings {
			break
		}
		var k WarningKind
		switch w.GetKind() {
		case agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_SSH:
			k = KindSSH
		case agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_PANEL:
			k = KindPanel
		case agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_KUBERNETES:
			k = KindKubernetes
		default:
			continue
		}
		sev := SeverityRestricted
		if w.GetCertain() {
			sev = SeverityBlocked
		}
		dir := DirectionIn
		if k == KindPanel {
			dir = DirectionOut
		}
		proto := ProtocolTCP
		if w.GetProtocol() == "udp" {
			proto = ProtocolUDP
		}
		port := w.GetPort()
		if port > 65535 {
			port = 0
		}
		idx := -1
		for j, r := range rs.Rules {
			if r.ID == w.GetRuleId() && w.GetRuleId() != "" {
				idx = j
				break
			}
		}
		out = append(out, Warning{
			Code: string(k) + "_" + string(sev), Kind: k, Severity: sev, Direction: dir, Protocol: proto, Port: uint16(port),
			RuleIndex: idx, Message: "agent: " + truncate(sanitizeLine(w.GetMessage()), maxAgentWarningLen),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Conversion to and from the agent protocol
// ---------------------------------------------------------------------------

// RulesetToAgent converts a ruleset to the agent protocol.
func RulesetToAgent(rs Ruleset) *agentv1.FirewallRuleset {
	out := &agentv1.FirewallRuleset{InputPolicy: policyToAgent(rs.InputPolicy), ForwardPolicy: policyToAgent(rs.ForwardPolicy)}
	for _, r := range rs.Rules {
		pr := &agentv1.FirewallRule{
			Id: r.ID, Direction: dirToAgent(r.Direction), Action: verdictToAgent(r.Action), Protocol: protoToAgent(r.Protocol),
			Sources: r.Sources, Destinations: r.Destinations, Interface: r.Interface, Comment: r.Comment, Log: r.Log,
		}
		for _, p := range r.Ports {
			pr.Ports = append(pr.Ports, &agentv1.FirewallPortRange{From: uint32(p.From), To: uint32(p.To)})
		}
		out.Rules = append(out.Rules, pr)
	}
	return out
}

// RulesetFromAgent converts an agent ruleset (not validated; invalid enum
// values become empty strings, out of range ports 0).
func RulesetFromAgent(m *agentv1.FirewallRuleset) Ruleset {
	rs := Ruleset{InputPolicy: policyFromAgent(m.GetInputPolicy()), ForwardPolicy: policyFromAgent(m.GetForwardPolicy()), Rules: []Rule{}}
	for _, r := range m.GetRules() {
		n := Rule{
			ID: truncate(r.GetId(), 64), Direction: dirFromAgent(r.GetDirection()), Action: verdictFromAgent(r.GetAction()),
			Protocol: protoFromAgent(r.GetProtocol()), Interface: truncate(r.GetInterface(), 32),
			Comment: truncate(sanitizeLine(r.GetComment()), 128), Log: r.GetLog(),
		}
		for i, p := range r.GetPorts() {
			if i >= 64 {
				break
			}
			n.Ports = append(n.Ports, PortRange{From: clampPort(p.GetFrom()), To: clampPort(p.GetTo())})
		}
		n.Sources = boundedStrings(r.GetSources(), 64, 64)
		n.Destinations = boundedStrings(r.GetDestinations(), 64, 64)
		rs.Rules = append(rs.Rules, n)
	}
	return rs
}

func boundedStrings(in []string, n, l int) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), n))
	for i, s := range in {
		if i >= n {
			break
		}
		out = append(out, truncate(sanitizeLine(s), l))
	}
	return out
}

func clampPort(p uint32) uint16 {
	if p > 65535 {
		return 0
	}
	return uint16(p)
}

func policyToAgent(p Policy) agentv1.FirewallPolicy {
	switch p {
	case PolicyAccept:
		return agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT
	case PolicyDrop:
		return agentv1.FirewallPolicy_FIREWALL_POLICY_DROP
	}
	return agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED
}

func policyFromAgent(p agentv1.FirewallPolicy) Policy {
	switch p {
	case agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT:
		return PolicyAccept
	case agentv1.FirewallPolicy_FIREWALL_POLICY_DROP:
		return PolicyDrop
	}
	return PolicyUnchanged
}

func dirToAgent(d Direction) agentv1.FirewallDirection {
	if d == DirectionOut {
		return agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT
	}
	return agentv1.FirewallDirection_FIREWALL_DIRECTION_IN
}

func dirFromAgent(d agentv1.FirewallDirection) Direction {
	switch d {
	case agentv1.FirewallDirection_FIREWALL_DIRECTION_IN:
		return DirectionIn
	case agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT:
		return DirectionOut
	}
	return ""
}

func verdictToAgent(v Verdict) agentv1.FirewallVerdict {
	switch v {
	case VerdictAccept:
		return agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT
	case VerdictDrop:
		return agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP
	case VerdictReject:
		return agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT
	}
	return agentv1.FirewallVerdict_FIREWALL_VERDICT_UNSPECIFIED
}

func verdictFromAgent(v agentv1.FirewallVerdict) Verdict {
	switch v {
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT:
		return VerdictAccept
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP:
		return VerdictDrop
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT:
		return VerdictReject
	}
	return ""
}

func protoToAgent(p Protocol) agentv1.FirewallProtocol {
	switch p {
	case ProtocolTCP:
		return agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP
	case ProtocolUDP:
		return agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP
	case ProtocolICMP:
		return agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP
	case ProtocolAny:
		return agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY
	}
	return agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UNSPECIFIED
}

func protoFromAgent(p agentv1.FirewallProtocol) Protocol {
	switch p {
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP:
		return ProtocolTCP
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP:
		return ProtocolUDP
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP:
		return ProtocolICMP
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY:
		return ProtocolAny
	}
	return ""
}
