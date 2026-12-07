// Package services implements the action handlers for systemd services and
// the journal (Phase 1 step 3): the "service", "journal" and
// "journal_follow" fields of ActionEnvelope.action.
//
// All three require the local policy capability "services". journal_follow
// is only valid as the authorization of a LOG_FOLLOW data stream
// (agent/internal/streams); sent as a plain action it is verified like any
// action but its execution fails.
package services

import (
	"context"
	"errors"
	"fmt"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/systemd"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// CapabilityServices is the policy capability of all handlers in this
// package (policy.services).
const CapabilityServices = config.CapabilityServices

// Units is implemented by *systemd.Manager.
type Units interface {
	CheckOperation(unit string, op agentv1.UnitOperation) error
	ListUnits(ctx context.Context, patterns, states []string) ([]*agentv1.Unit, error)
	UnitStatus(ctx context.Context, unit string) (*agentv1.Unit, error)
	ControlUnit(ctx context.Context, unit string, op agentv1.UnitOperation) (*agentv1.Unit, error)
}

// Journal is implemented by *journal.Journal.
type Journal interface {
	ValidateQuery(q *agentv1.JournalQuery) error
	ValidateFollow(f *agentv1.JournalFollow) error
	Query(ctx context.Context, q *agentv1.JournalQuery) (*agentv1.JournalEntries, error)
}

// Register adds the service, journal and journal_follow handlers to d.
func Register(d *actions.Dispatcher, units Units, journal Journal) {
	d.Register("service", ServiceHandler{Units: units})
	d.Register("journal", JournalHandler{Journal: journal})
	d.Register("journal_follow", JournalFollowHandler{Journal: journal})
}

// ServiceHandler handles ServiceAction (list, status, control).
type ServiceHandler struct {
	Units Units
}

// Capability implements actions.Handler.
func (ServiceHandler) Capability() config.Capability { return CapabilityServices }

// Validate implements actions.Handler. Protected units (e.g. the agent
// itself) are rejected here, before execution.
func (h ServiceHandler) Validate(env *agentv1.ActionEnvelope) error {
	sa := env.GetService()
	switch op := sa.GetOp().(type) {
	case *agentv1.ServiceAction_List:
		return errors.Join(systemd.ValidatePatterns(op.List.GetPatterns()), systemd.ValidateStates(op.List.GetStates()))
	case *agentv1.ServiceAction_Status:
		return systemd.ValidateUnitName(op.Status.GetUnit())
	case *agentv1.ServiceAction_Control:
		return h.Units.CheckOperation(op.Control.GetUnit(), op.Control.GetOp())
	}
	return errors.New("service action without operation")
}

// Execute implements actions.Handler.
func (h ServiceHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	switch op := env.GetService().GetOp().(type) {
	case *agentv1.ServiceAction_List:
		units, err := h.Units.ListUnits(ctx, op.List.GetPatterns(), op.List.GetStates())
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_Units{Units: &agentv1.UnitList{Units: units}}}, nil
	case *agentv1.ServiceAction_Status:
		u, err := h.Units.UnitStatus(ctx, op.Status.GetUnit())
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_Unit{Unit: u}}, nil
	case *agentv1.ServiceAction_Control:
		if progress != nil {
			progress(fmt.Sprintf("%s %s", opName(op.Control.GetOp()), op.Control.GetUnit()), 0)
		}
		u, err := h.Units.ControlUnit(ctx, op.Control.GetUnit(), op.Control.GetOp())
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_Unit{Unit: u}}, nil
	}
	return nil, errors.New("service action without operation")
}

func opName(op agentv1.UnitOperation) string {
	switch op {
	case agentv1.UnitOperation_UNIT_OPERATION_START:
		return "start"
	case agentv1.UnitOperation_UNIT_OPERATION_STOP:
		return "stop"
	case agentv1.UnitOperation_UNIT_OPERATION_RESTART:
		return "restart"
	case agentv1.UnitOperation_UNIT_OPERATION_RELOAD:
		return "reload"
	case agentv1.UnitOperation_UNIT_OPERATION_ENABLE:
		return "enable"
	case agentv1.UnitOperation_UNIT_OPERATION_DISABLE:
		return "disable"
	}
	return op.String()
}

// JournalHandler handles JournalQuery.
type JournalHandler struct {
	Journal Journal
}

// Capability implements actions.Handler.
func (JournalHandler) Capability() config.Capability { return CapabilityServices }

// Validate implements actions.Handler.
func (h JournalHandler) Validate(env *agentv1.ActionEnvelope) error {
	return h.Journal.ValidateQuery(env.GetJournal())
}

// Execute implements actions.Handler.
func (h JournalHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, _ actions.ProgressFunc) (*agentv1.ActionResult, error) {
	res, err := h.Journal.Query(ctx, env.GetJournal())
	if err != nil {
		return nil, err
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_Journal{Journal: res}}, nil
}

// ErrStreamOnly is returned when journal_follow arrives as a plain action.
var ErrStreamOnly = errors.New("journal_follow is only valid as OpenStream authorization")

// JournalFollowHandler validates JournalFollow so that the verification
// pipeline (policy + parameters) covers stream authorizations. It is never
// executed as a regular action.
type JournalFollowHandler struct {
	Journal Journal
}

// Capability implements actions.Handler.
func (JournalFollowHandler) Capability() config.Capability { return CapabilityServices }

// Validate implements actions.Handler.
func (h JournalFollowHandler) Validate(env *agentv1.ActionEnvelope) error {
	return h.Journal.ValidateFollow(env.GetJournalFollow())
}

// Execute implements actions.Handler.
func (JournalFollowHandler) Execute(context.Context, *agentv1.ActionEnvelope, actions.ProgressFunc) (*agentv1.ActionResult, error) {
	return nil, ErrStreamOnly
}
