// Package agentupdate implements the "agent_update" action handler (agent
// self-update, agent_update.proto). It requires the local policy capability
// "self_update" (policy.self_update); the work is done by package
// selfupdate.
package agentupdate

import (
	"context"
	"errors"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/selfupdate"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kind is the ActionEnvelope oneof field of the handler.
const Kind = "agent_update"

// Updater is implemented by *selfupdate.Updater.
type Updater interface {
	Validate(r selfupdate.Request) error
	Update(ctx context.Context, r selfupdate.Request, progress func(string, uint32)) (selfupdate.Result, error)
}

// Handler handles AgentUpdateAction.
type Handler struct {
	Updater Updater
}

// Register adds the handler to d.
func Register(d *actions.Dispatcher, u Updater) { d.Register(Kind, Handler{Updater: u}) }

// Capability implements actions.Handler.
func (Handler) Capability() config.Capability { return config.CapabilitySelfUpdate }

func request(a *agentv1.AgentUpdateAction) selfupdate.Request {
	return selfupdate.Request{
		Version: a.GetVersion(), AllowDowngrade: a.GetAllowDowngrade(),
		ConfirmTimeout: time.Duration(a.GetConfirmTimeoutSeconds()) * time.Second,
	}
}

// Validate implements actions.Handler.
func (h Handler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetAgentUpdate()
	if a == nil {
		return errors.New("agent_update: missing action")
	}
	if h.Updater == nil {
		return errors.New("agent_update: self-update is not available")
	}
	return h.Updater.Validate(request(a))
}

// Execute implements actions.Handler.
func (h Handler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	res, err := h.Updater.Update(ctx, request(env.GetAgentUpdate()), progress)
	if err != nil {
		return nil, err
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_AgentUpdate{AgentUpdate: &agentv1.AgentUpdateResult{
		PreviousVersion: res.PreviousVersion, Version: res.Version, RestartScheduled: res.RestartScheduled,
		Sha256: res.SHA256, ConfirmTimeoutSeconds: uint32(res.ConfirmTimeout / time.Second), // #nosec G115 -- at most 3600
	}}}, nil
}
