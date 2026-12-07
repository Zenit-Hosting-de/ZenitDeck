// Package firewall implements the action handler for the "firewall" field
// of ActionEnvelope.action (Phase 1 step 9). It requires the local policy
// capability "firewall" and delegates to *firewall.Manager
// (agent/internal/firewall), which applies rulesets with an automatic
// rollback (SECURITY.md 4.3).
package firewall

import (
	"context"
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	fw "github.com/zenit-hosting-de/zenitdeck/agent/internal/firewall"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Service is implemented by *firewall.Manager.
type Service interface {
	Get(ctx context.Context) (*agentv1.FirewallState, error)
	Plan(ctx context.Context, rs *agentv1.FirewallRuleset) (*agentv1.FirewallPlanResult, error)
	Apply(ctx context.Context, req *agentv1.FirewallApply) (*agentv1.FirewallApplyResult, error)
	Confirm(ctx context.Context, applyID string) (*agentv1.FirewallState, error)
	Rollback(ctx context.Context, applyID string) (*agentv1.FirewallState, error)
}

// Register adds the firewall handler to d.
func Register(d *actions.Dispatcher, svc Service) {
	d.Register("firewall", Handler{FW: svc})
}

// Handler handles FirewallAction.
type Handler struct {
	FW Service
}

// Capability implements actions.Handler.
func (Handler) Capability() config.Capability { return config.CapabilityFirewall }

// Validate implements actions.Handler.
func (Handler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetFirewall()
	if a == nil {
		return errors.New("firewall action missing")
	}
	return fw.ValidateAction(a)
}

// Execute implements actions.Handler. State changing operations are not
// interrupted when the action context ends (typically because the new rules
// cut the control connection): a half-applied ruleset is worse than a
// finished one guarded by the rollback timer. Every command still has its
// own timeout. Context values (the connection generation) are preserved.
func (h Handler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	switch op := env.GetFirewall().GetOp().(type) {
	case *agentv1.FirewallAction_Get:
		st, err := h.FW.Get(ctx)
		if err != nil {
			return nil, err
		}
		return stateResult(st), nil
	case *agentv1.FirewallAction_Plan:
		res, err := h.FW.Plan(ctx, op.Plan.GetRuleset())
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallPlan{FirewallPlan: res}}, nil
	case *agentv1.FirewallAction_Apply:
		if progress != nil {
			progress("applying firewall ruleset", 0)
		}
		res, err := h.FW.Apply(context.WithoutCancel(ctx), op.Apply)
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallApply{FirewallApply: res}}, nil
	case *agentv1.FirewallAction_Confirm:
		st, err := h.FW.Confirm(context.WithoutCancel(ctx), op.Confirm.GetApplyId())
		if err != nil {
			return nil, err
		}
		return stateResult(st), nil
	case *agentv1.FirewallAction_Rollback:
		st, err := h.FW.Rollback(context.WithoutCancel(ctx), op.Rollback.GetApplyId())
		if err != nil {
			return nil, err
		}
		return stateResult(st), nil
	}
	return nil, errors.New("firewall action without operation")
}

func stateResult(st *agentv1.FirewallState) *agentv1.ActionResult {
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_FirewallState{FirewallState: st}}
}

// NeedsReconnect reports whether res is a successful firewall apply. The
// connection code may use it to recycle the control session after the
// result was sent, so that the confirmation arrives over a new connection.
func NeedsReconnect(res *agentv1.ActionResult) bool {
	return res.GetStatus() == agentv1.ResultStatus_RESULT_STATUS_OK && res.GetFirewallApply() != nil
}
