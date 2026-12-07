// Package actions verifies and executes signed actions sent by the panel.
//
// Each action type of the ActionEnvelope "action" oneof is implemented by a
// Handler registered under the oneof field name (e.g. "ping"). Later
// milestones add new handlers by calling Dispatcher.Register; the verification
// pipeline (Verifier) and the connection code need no changes.
package actions

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ProgressFunc reports progress of long running actions to the panel.
type ProgressFunc func(message string, percent uint32)

// Handler implements one action type.
type Handler interface {
	// Capability is the local policy capability the action requires;
	// config.CapabilityNone for actions that are always allowed.
	Capability() config.Capability
	// Validate checks the action parameters before execution. It must not
	// have side effects.
	Validate(env *agentv1.ActionEnvelope) error
	// Execute runs the action. The returned result only needs the typed
	// result oneof set; action_id and status are filled in by the dispatcher.
	// Execute must honor ctx cancellation.
	Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress ProgressFunc) (*agentv1.ActionResult, error)
}

// Dispatcher maps action kinds to handlers.
type Dispatcher struct {
	mu       sync.RWMutex
	handlers map[string]Handler
}

// NewDispatcher returns an empty dispatcher.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{handlers: map[string]Handler{}}
}

// Register adds a handler for kind, the field name in the ActionEnvelope
// "action" oneof. It panics on unknown kinds or duplicate registration since
// both are programming errors.
func (d *Dispatcher) Register(kind string, h Handler) {
	if !validKinds()[kind] {
		panic(fmt.Sprintf("actions: %q is not a field of ActionEnvelope.action", kind))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.handlers[kind]; dup {
		panic(fmt.Sprintf("actions: duplicate handler for %q", kind))
	}
	d.handlers[kind] = h
}

// Lookup returns the handler for kind.
func (d *Dispatcher) Lookup(kind string) (Handler, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	h, ok := d.handlers[kind]
	return h, ok
}

// Kinds returns the registered kinds, sorted.
func (d *Dispatcher) Kinds() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]string, 0, len(d.handlers))
	for k := range d.handlers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Kind returns the name of the action set in env ("" if none).
func Kind(env *agentv1.ActionEnvelope) string {
	od := env.ProtoReflect().Descriptor().Oneofs().ByName("action")
	if od == nil {
		return ""
	}
	fd := env.ProtoReflect().WhichOneof(od)
	if fd == nil {
		return ""
	}
	return string(fd.Name())
}

func validKinds() map[string]bool {
	env := &agentv1.ActionEnvelope{}
	od := env.ProtoReflect().Descriptor().Oneofs().ByName("action")
	m := map[string]bool{}
	for i := 0; i < od.Fields().Len(); i++ {
		m[string(od.Fields().Get(i).Name())] = true
	}
	return m
}

// Execute runs an accepted action and always returns a complete result.
func Execute(ctx context.Context, acc *Accepted, progress ProgressFunc) *agentv1.ActionResult {
	if progress == nil {
		progress = func(string, uint32) {}
	}
	res, err := acc.Handler.Execute(ctx, acc.Envelope, progress)
	if res == nil {
		res = &agentv1.ActionResult{}
	}
	res.ActionId = acc.Envelope.GetActionId()
	switch {
	case err == nil:
		res.Status = agentv1.ResultStatus_RESULT_STATUS_OK
	case errors.Is(err, context.Canceled) || ctx.Err() != nil:
		res.Status = agentv1.ResultStatus_RESULT_STATUS_CANCELED
		res.Error = "canceled"
		res.Result = nil
	default:
		res.Status = agentv1.ResultStatus_RESULT_STATUS_ERROR
		res.Error = err.Error()
		res.Result = nil
	}
	return res
}
