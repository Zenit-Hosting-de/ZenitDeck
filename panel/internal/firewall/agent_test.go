package firewall

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeGateway struct {
	last    *agentv1.ActionEnvelope
	by      string
	respond func(*agentv1.FirewallAction) (*agentv1.ActionResult, error)
}

func (f *fakeGateway) IsConnected(uuid.UUID) bool   { return true }
func (f *fakeGateway) Disconnect(uuid.UUID, string) {}
func (f *fakeGateway) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{}
	r.Set(env)
	f.last, f.by = env, r.RequestedBy
	return f.respond(env.GetFirewall())
}

func ok(r *agentv1.ActionResult) *agentv1.ActionResult {
	r.Status = agentv1.ResultStatus_RESULT_STATUS_OK
	return r
}

func TestRulesetAgentRoundTrip(t *testing.T) {
	rs := mustNormalize(t, Ruleset{InputPolicy: PolicyDrop, ForwardPolicy: PolicyDrop, Rules: []Rule{
		{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 22}, {From: 2379, To: 2380}},
			Sources: []string{"10.0.0.0/8", "2001:db8::/32"}, Comment: "admin", Log: true},
		{Direction: DirectionOut, Action: VerdictReject, Protocol: ProtocolUDP, Destinations: []string{"192.0.2.1"}, Interface: "eth0"},
		{Direction: DirectionIn, Action: VerdictDrop, Protocol: ProtocolICMP},
		{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolAny, Interface: "wg0"},
	}})
	back := Canonicalize(RulesetFromAgent(RulesetToAgent(rs)))
	if !back.Equal(rs) {
		t.Fatalf("round trip changed the ruleset:\n%s\n%s", rs.JSON(), back.JSON())
	}
}

func TestGatewayAgent(t *testing.T) {
	server := uuid.New()
	rs := webRulesetNoT()
	deadline := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	tests := []struct {
		name    string
		respond func(*agentv1.FirewallAction) (*agentv1.ActionResult, error)
		call    func(g *GatewayAgent) (any, error)
		check   func(t *testing.T, out any, err error, fg *fakeGateway)
	}{
		{
			name: "get state",
			respond: func(a *agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				if a.GetGet() == nil {
					return nil, errors.New("not a get")
				}
				return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallState{FirewallState: &agentv1.FirewallState{
					Backend: "firewalld", Active: true, Managed: RulesetToAgent(rs), ForeignRules: []string{"rule\x00 one", "two"},
					Pending: &agentv1.FirewallPending{ApplyId: "abc-12345", RollbackDeadline: timestamppb.New(deadline)},
				}}}), nil
			},
			call: func(g *GatewayAgent) (any, error) { return g.Get(context.Background(), server) },
			check: func(t *testing.T, out any, err error, _ *fakeGateway) {
				st := out.(State)
				if err != nil || st.Backend != "firewalld" || !st.Active || st.Managed == nil || !st.Managed.Equal(rs) ||
					st.PendingApplyID != "abc-12345" || !st.PendingDeadline.Equal(deadline) || st.Foreign[0] != "rule one" {
					t.Fatalf("state %+v err %v", st, err)
				}
			},
		},
		{
			name: "empty managed part is not managed",
			respond: func(*agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallState{FirewallState: &agentv1.FirewallState{
					Backend: "ufw", Managed: &agentv1.FirewallRuleset{}}}}), nil
			},
			call: func(g *GatewayAgent) (any, error) { return g.Get(context.Background(), server) },
			check: func(t *testing.T, out any, err error, _ *fakeGateway) {
				if err != nil || out.(State).Managed != nil {
					t.Fatalf("state %+v err %v", out, err)
				}
			},
		},
		{
			name: "apply sends ruleset and rollback",
			respond: func(a *agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				ap := a.GetApply()
				if ap == nil || ap.GetRollbackAfterSeconds() != 60 || !ap.GetForce() || ap.GetApplyId() != "apply-123456" || len(ap.GetRuleset().GetRules()) != 2 {
					return nil, fmt.Errorf("bad apply %v", ap)
				}
				return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallApply{FirewallApply: &agentv1.FirewallApplyResult{
					ApplyId: "apply-123456", Backend: "nftables", RollbackDeadline: timestamppb.New(deadline),
					WarningDetails: []*agentv1.FirewallWarning{
						{Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_KUBERNETES, Port: 10250, Protocol: "tcp", Certain: true, Message: "kubelet"},
						{Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_OTHER, Message: "ufw ignores forward policy"},
					}}}}), nil
			},
			call: func(g *GatewayAgent) (any, error) {
				return g.Apply(context.Background(), server, ApplyRequest{ApplyID: "apply-123456", Ruleset: rs, RollbackAfter: time.Minute, Force: true, RequestedBy: "alice"})
			},
			check: func(t *testing.T, out any, err error, fg *fakeGateway) {
				r := out.(ApplyResult)
				if err != nil || r.Backend != "nftables" || !r.Deadline.Equal(deadline) || len(r.Warnings) != 1 ||
					r.Warnings[0].Code != "kubernetes_blocked" || r.Warnings[0].Port != 10250 || fg.by != "alice" {
					t.Fatalf("result %+v err %v by %q", r, err, fg.by)
				}
			},
		},
		{
			name: "apply result for another apply id",
			respond: func(*agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallApply{FirewallApply: &agentv1.FirewallApplyResult{ApplyId: "other-123456"}}}), nil
			},
			call: func(g *GatewayAgent) (any, error) {
				return g.Apply(context.Background(), server, ApplyRequest{ApplyID: "apply-123456", Ruleset: rs, RollbackAfter: time.Minute})
			},
			check: func(t *testing.T, _ any, err error, _ *fakeGateway) {
				if err == nil {
					t.Fatal("mismatching apply id accepted")
				}
			},
		},
		{
			name: "ack rejected maps to ErrRejected",
			respond: func(*agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				return nil, fmt.Errorf("%w: capability firewall disabled by local policy", gateway.ErrRejected)
			},
			call: func(g *GatewayAgent) (any, error) { return g.Confirm(context.Background(), server, "apply-123456", "") },
			check: func(t *testing.T, _ any, err error, _ *fakeGateway) {
				if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "local policy") {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "result error maps to ErrRejected",
			respond: func(*agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "not a new connection"}, nil
			},
			call: func(g *GatewayAgent) (any, error) { return g.Confirm(context.Background(), server, "apply-123456", "") },
			check: func(t *testing.T, _ any, err error, fg *fakeGateway) {
				if !errors.Is(err, ErrRejected) || fg.last.GetFirewall().GetConfirm().GetApplyId() != "apply-123456" || fg.by != "system" {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "disconnect maps to ErrNotConnected",
			respond: func(*agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				return nil, gateway.ErrDisconnected
			},
			call: func(g *GatewayAgent) (any, error) {
				return g.Rollback(context.Background(), server, "apply-123456", "bob")
			},
			check: func(t *testing.T, _ any, err error, fg *fakeGateway) {
				if !errors.Is(err, ErrNotConnected) || fg.last.GetFirewall().GetRollback() == nil {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "plan",
			respond: func(a *agentv1.FirewallAction) (*agentv1.ActionResult, error) {
				if a.GetPlan() == nil {
					return nil, errors.New("not a plan")
				}
				return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallPlan{FirewallPlan: &agentv1.FirewallPlanResult{
					Backend: "nftables", Rendered: "table inet zenitdeck", Diff: "+x", Blocked: true,
					WarningDetails: []*agentv1.FirewallWarning{{Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_SSH, Port: 22, RuleId: rs.Rules[0].ID, Protocol: "tcp"}},
				}}}), nil
			},
			call: func(g *GatewayAgent) (any, error) { return g.Plan(context.Background(), server, rs) },
			check: func(t *testing.T, out any, err error, _ *fakeGateway) {
				p := out.(AgentPlan)
				if err != nil || !p.Blocked || p.Rendered == "" || len(p.Warnings) != 1 || p.Warnings[0].Code != "ssh_restricted" || p.Warnings[0].RuleIndex != 0 {
					t.Fatalf("plan %+v err %v", p, err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fg := &fakeGateway{respond: tc.respond}
			g := &GatewayAgent{GW: fg, RequestedBy: "system"}
			out, err := tc.call(g)
			tc.check(t, out, err, fg)
		})
	}
}

func webRulesetNoT() Ruleset {
	rs, err := Normalize(Ruleset{InputPolicy: PolicyDrop, Rules: []Rule{
		{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 22}}},
		{Direction: DirectionIn, Action: VerdictAccept, Protocol: ProtocolTCP, Ports: []PortRange{{From: 443}}},
	}}, DefaultConfig().Limits())
	if err != nil {
		panic(err)
	}
	return rs
}
