package clustertools

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// RunMeta links an action to the acting user and the audit entry.
type RunMeta struct {
	RequestedBy string
	AuditID     string
}

// Agent runs actions on member servers. Run returns the result of a
// successful action (status OK); a failed action (status ERROR/CANCELED) is
// an error of type *ActionError.
type Agent interface {
	Connected(serverID uuid.UUID) bool
	Run(ctx context.Context, serverID uuid.UUID, a *agentv1.ActionEnvelope, meta RunMeta) (*agentv1.ActionResult, error)
}

// ActionError is a failed agent action (the agent's error text, sanitized).
type ActionError struct{ Msg string }

func (e *ActionError) Error() string { return "agent: " + e.Msg }

// ErrNotConnected is returned for members without agent connection.
var ErrNotConnected = errors.New("agent not connected")

// ActionExecutor is the subset of *gateway.Gateway used by GatewayAgent.
type ActionExecutor interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ ActionExecutor = (*gateway.Gateway)(nil)

// GatewayAgent implements Agent with the gateway (signed actions).
type GatewayAgent struct{ gw ActionExecutor }

var _ Agent = (*GatewayAgent)(nil)

// NewGatewayAgent returns the adapter.
func NewGatewayAgent(gw ActionExecutor) *GatewayAgent { return &GatewayAgent{gw: gw} }

// Connected implements Agent.
func (g *GatewayAgent) Connected(id uuid.UUID) bool { return g.gw.IsConnected(id) }

// Run implements Agent. Only ClusterToolAction (field 110) and ServiceAction
// unit control (field 12) envelopes are accepted.
func (g *GatewayAgent) Run(ctx context.Context, id uuid.UUID, env *agentv1.ActionEnvelope, meta RunMeta) (*agentv1.ActionResult, error) {
	if env == nil {
		return nil, errors.New("no action")
	}
	switch env.GetAction().(type) {
	case *agentv1.ActionEnvelope_Clustertools, *agentv1.ActionEnvelope_Service:
	default:
		return nil, errors.New("clustertools: unsupported action")
	}
	action := env.GetAction()
	res, err := g.gw.Execute(ctx, gateway.Request{AgentID: id, RequestedBy: meta.RequestedBy, AuditID: meta.AuditID,
		Set: func(e *agentv1.ActionEnvelope) { e.Action = action }})
	if err != nil {
		return nil, err
	}
	return CheckResult(res)
}

// CheckResult turns a non-OK result into an *ActionError.
func CheckResult(res *agentv1.ActionResult) (*agentv1.ActionResult, error) {
	if res == nil {
		return nil, &ActionError{Msg: "empty result"}
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := res.GetError()
		if msg == "" {
			msg = res.GetStatus().String()
		}
		return nil, &ActionError{Msg: Sanitize(msg, 500)}
	}
	return res, nil
}

// Envelope wraps a cluster tool action (unsigned; the gateway fills ids,
// times, nonce and signature).
func Envelope(a *agentv1.ClusterToolAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Clustertools{Clustertools: a}}
}

// UnitEnvelope wraps a systemd unit control action.
func UnitEnvelope(unit string, op agentv1.UnitOperation) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{
		Op: &agentv1.ServiceAction_Control{Control: &agentv1.ControlUnit{Unit: unit, Op: op}}}}}
}

// Runner runs validated actions with a timeout.
type Runner struct {
	Agent Agent
	Cfg   Config
}

// Tool runs a cluster tool action on a server after validating it.
func (r Runner) Tool(ctx context.Context, id uuid.UUID, a *agentv1.ClusterToolAction, timeout Duration, meta RunMeta) (*agentv1.ActionResult, error) {
	if err := ValidateAction(a, r.Cfg); err != nil {
		return nil, err
	}
	if !r.Agent.Connected(id) {
		return nil, ErrNotConnected
	}
	t := timeout.Duration
	if t <= 0 {
		t = r.Cfg.StatusTimeout.Duration
	}
	cctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	return r.Agent.Run(cctx, id, Envelope(a), meta)
}

// Status runs a read-only action with the status timeout.
func (r Runner) Status(ctx context.Context, id uuid.UUID, a *agentv1.ClusterToolAction) (*agentv1.ActionResult, error) {
	return r.Tool(ctx, id, a, r.Cfg.StatusTimeout, RunMeta{RequestedBy: "system"})
}

// ResultError describes an unexpected result type.
func ResultError(want string) error {
	return fmt.Errorf("agent returned no %s (old agent without clustertools support?)", want)
}
