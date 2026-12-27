package actions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// MaxPingPayload bounds the echoed ping payload.
const MaxPingPayload = 4096

// PingHandler echoes the payload together with the agent's (corrected) time.
type PingHandler struct {
	// Now returns the agent time; nil uses time.Now.
	Now func() time.Time
}

// Capability implements Handler; ping is always allowed.
func (PingHandler) Capability() config.Capability { return config.CapabilityNone }

// Validate implements Handler.
func (PingHandler) Validate(env *agentv1.ActionEnvelope) error {
	if n := len(env.GetPing().GetPayload()); n > MaxPingPayload {
		return fmt.Errorf("ping payload too large (%d > %d bytes)", n, MaxPingPayload)
	}
	return nil
}

// Execute implements Handler.
func (h PingHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, _ ProgressFunc) (*agentv1.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{
		Payload:   env.GetPing().GetPayload(),
		AgentTime: timestamppb.New(now()),
	}}}, nil
}

// InventoryHandler returns a freshly collected inventory.
type InventoryHandler struct {
	Collect func(ctx context.Context) *agentv1.Inventory
}

// Capability implements Handler; inventory is always allowed.
func (InventoryHandler) Capability() config.Capability { return config.CapabilityNone }

// Validate implements Handler.
func (InventoryHandler) Validate(*agentv1.ActionEnvelope) error { return nil }

// Execute implements Handler.
func (h InventoryHandler) Execute(ctx context.Context, _ *agentv1.ActionEnvelope, _ ProgressFunc) (*agentv1.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.Collect == nil {
		return nil, errors.New("inventory collector not configured")
	}
	inv := h.Collect(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_Inventory{Inventory: inv}}, nil
}

// RegisterBuiltin registers the Phase 1 handlers (ping, inventory).
func RegisterBuiltin(d *Dispatcher, now func() time.Time, collect func(ctx context.Context) *agentv1.Inventory) {
	d.Register("ping", PingHandler{Now: now})
	d.Register("inventory", InventoryHandler{Collect: collect})
}
