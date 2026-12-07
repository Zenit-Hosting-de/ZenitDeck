package updates

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// RebootHook runs around a reboot of a server. Phase 2 adds a Kubernetes hook
// (BeforeReboot: cordon + drain; AfterReboot: wait for Ready + uncordon) for
// servers with a k8s membership; hooks must ignore servers they do not handle.
//
// Order: BeforeReboot of all hooks in registration order. If one fails, the
// reboot is aborted and AfterReboot of the hooks that already succeeded is
// called in reverse order (rollback, e.g. uncordon). After the agent
// reconnected, AfterReboot of all hooks is called in reverse order. If the
// server does not come back, AfterReboot is not called (an operator must look
// at the server; e.g. a node stays cordoned).
type RebootHook interface {
	BeforeReboot(ctx context.Context, serverID uuid.UUID) error
	AfterReboot(ctx context.Context, serverID uuid.UUID) error
}

// NamedHook can be implemented by hooks to name them in job output.
type NamedHook interface{ Name() string }

func hookName(h RebootHook, i int) string {
	if n, ok := h.(NamedHook); ok {
		return n.Name()
	}
	return fmt.Sprintf("hook %d", i+1)
}

// bootTimeTolerance absorbs the jitter of boot times computed from uptime.
const bootTimeTolerance = 30 * time.Second

// rebootDownMargin: a disconnect of the agent only counts as the reboot when
// it happens at or after the scheduled reboot time minus this margin (clock
// skew between agent and panel, rounding of the delay). Earlier disconnects
// (network blips, replaced connections, agent restarts while the reboot is
// still pending) are flaps and are ignored.
const rebootDownMargin = 2 * time.Second

// rebootSequence runs the pre-reboot hooks, reboots the server, waits for the
// agent to reconnect and runs the post-reboot hooks.
func (r *Runner) rebootSequence(ctx context.Context, t *task, serverID uuid.UUID, requestedBy string, delay time.Duration) error {
	if !r.Agents.IsConnected(serverID) {
		return errors.New("server is not connected")
	}
	boot0 := r.bootTime(ctx, serverID)
	// Subscribe before the reboot is issued so no event is missed.
	var events <-chan ConnectionEvent
	if r.Conns != nil {
		ch, unsub := r.Conns.Subscribe()
		defer unsub()
		events = ch
	}

	for i, h := range r.hooks {
		t.out.Log("pre-reboot: " + hookName(h, i))
		hctx, cancel := context.WithTimeout(ctx, r.cfg.HookTimeout.Duration)
		err := h.BeforeReboot(hctx, serverID)
		cancel()
		if err != nil {
			r.rollbackHooks(ctx, t, serverID, i)
			return fmt.Errorf("pre-reboot %s: %w", hookName(h, i), err)
		}
	}

	issued := r.now()
	res, err := r.pkg(ctx, serverID, requestedBy, t.auditID(), &agentv1.PackageAction{
		Op: &agentv1.PackageAction_Reboot_{Reboot: &agentv1.PackageAction_Reboot{
			DelaySeconds: uint32(delay / time.Second), Message: r.cfg.RebootMessage,
		}},
	}, r.cfg.ActionTimeout.Duration, nil)
	if err != nil {
		r.rollbackHooks(ctx, t, serverID, len(r.hooks))
		return err
	}
	scheduled := issued.Add(delay)
	if st := res.GetRebootInfo().GetRebootScheduledAt(); st != nil && st.IsValid() {
		scheduled = st.AsTime()
	}
	// From now until the agent is back (at most until the reconnect deadline)
	// the server is offline as planned: server_offline alerts are suppressed.
	defer r.Reboots.begin(serverID, scheduled.Add(r.cfg.ReconnectTimeout.Duration))()
	t.out.Progress(fmt.Sprintf("reboot scheduled at %s; waiting for the agent", scheduled.UTC().Format(time.RFC3339)), 86)

	if err := r.waitReconnect(ctx, serverID, boot0, scheduled, events); err != nil {
		return err
	}
	t.out.Progress("agent reconnected after reboot", 92)

	var errs []error
	for i := len(r.hooks) - 1; i >= 0; i-- {
		h := r.hooks[i]
		t.out.Log("post-reboot: " + hookName(h, i))
		hctx, cancel := context.WithTimeout(ctx, r.cfg.HookTimeout.Duration)
		if err := h.AfterReboot(hctx, serverID); err != nil {
			errs = append(errs, fmt.Errorf("post-reboot %s: %w", hookName(h, i), err))
		}
		cancel()
	}
	return errors.Join(errs...)
}

// rollbackHooks calls AfterReboot of hooks[0:n] in reverse order (best effort).
func (r *Runner) rollbackHooks(ctx context.Context, t *task, serverID uuid.UUID, n int) {
	ctx = context.WithoutCancel(ctx)
	for i := n - 1; i >= 0; i-- {
		h := r.hooks[i]
		hctx, cancel := context.WithTimeout(ctx, r.cfg.HookTimeout.Duration)
		if err := h.AfterReboot(hctx, serverID); err != nil {
			t.out.Log(fmt.Sprintf("rollback %s failed: %v", hookName(h, i), err))
		} else {
			t.out.Log("rolled back " + hookName(h, i))
		}
		cancel()
	}
}

// waitReconnect waits until the agent is back after the reboot. It succeeds
// on a disconnect at or after the scheduled reboot time (minus
// rebootDownMargin) followed by a connect, or on a boot time newer than boot0
// (plus bootTimeTolerance) reported in the agent's Hello inventory (the
// gateway may replace a connection without an observable gap). Disconnects
// and reconnects before the scheduled time are ignored: the server has not
// rebooted yet.
func (r *Runner) waitReconnect(ctx context.Context, serverID uuid.UUID, boot0, scheduled time.Time, events <-chan ConnectionEvent) error {
	deadline := scheduled.Add(r.cfg.ReconnectTimeout.Duration)
	timer := time.NewTimer(max(deadline.Sub(r.now()), 0))
	defer timer.Stop()
	poll := time.NewTicker(r.cfg.ReconnectPollInterval.Duration)
	defer poll.Stop()
	downFrom := scheduled.Add(-r.downMargin)
	sawDown := false
	rebooted := func() bool {
		bt := r.bootTime(ctx, serverID)
		return !boot0.IsZero() && bt.After(boot0.Add(bootTimeTolerance))
	}
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-timer.C:
			return fmt.Errorf("server did not come back within %s after the reboot", r.cfg.ReconnectTimeout.Duration)
		case ev := <-events:
			if ev.AgentID != serverID {
				continue
			}
			switch {
			case !ev.Connected:
				if !ev.At.Before(downFrom) {
					sawDown = true
				}
			case sawDown, rebooted():
				return nil
			}
		case <-poll.C:
			if !r.Agents.IsConnected(serverID) {
				if !r.now().Before(downFrom) {
					sawDown = true
				}
				continue
			}
			if sawDown || rebooted() {
				return nil
			}
		}
	}
}

// waitConnected waits until the agent is connected or deadline passes.
func (r *Runner) waitConnected(ctx context.Context, serverID uuid.UUID, deadline time.Time) error {
	var events <-chan ConnectionEvent
	if r.Conns != nil {
		ch, unsub := r.Conns.Subscribe()
		defer unsub()
		events = ch
	}
	if r.Agents.IsConnected(serverID) {
		return nil
	}
	timer := time.NewTimer(max(deadline.Sub(r.now()), 0))
	defer timer.Stop()
	poll := time.NewTicker(r.cfg.ReconnectPollInterval.Duration)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-timer.C:
			return fmt.Errorf("did not reconnect within %s", r.cfg.ReconnectTimeout.Duration)
		case ev := <-events:
			if ev.AgentID == serverID && ev.Connected {
				return nil
			}
		case <-poll.C:
			if r.Agents.IsConnected(serverID) {
				return nil
			}
		}
	}
}

// bootTime returns the boot time from the stored inventory (zero if unknown).
func (r *Runner) bootTime(ctx context.Context, serverID uuid.UUID) time.Time {
	s, err := r.Store.GetServer(ctx, serverID)
	if err != nil || len(s.Inventory) == 0 {
		return time.Time{}
	}
	var inv agentv1.Inventory
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(s.Inventory, &inv); err != nil {
		return time.Time{}
	}
	if bt := inv.GetBootTime(); bt != nil && bt.IsValid() {
		return bt.AsTime()
	}
	return time.Time{}
}
