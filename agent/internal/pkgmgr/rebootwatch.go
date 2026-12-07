package pkgmgr

import (
	"context"
	"strings"
	"time"
)

// Reboot event kinds reported by WatchReboot.
const (
	EventRebootRequired    = "reboot_required"
	EventRebootNotRequired = "reboot_not_required"
)

// Limits of the reasons attached to a reboot_required event.
const (
	MaxRebootEventReasons   = 20
	MaxRebootEventReasonLen = 200
)

// RebootEvent is a change of the reboot-required state.
type RebootEvent struct {
	Kind string
	// Reasons are the (limited) reasons of a reboot_required event.
	Reasons []string
	// Truncated is set when reasons were dropped or shortened.
	Truncated bool
	Time      time.Time
}

// RebootReportFunc delivers a RebootEvent; it returns false when the event
// could not be delivered, so the watcher retries it on the next check.
type RebootReportFunc func(ctx context.Context, ev RebootEvent) bool

// RebootStatusFunc returns the current reboot status.
type RebootStatusFunc func(ctx context.Context) (*RebootInfo, error)

// rebootTracker remembers the last delivered reboot state. The first
// observation is always reported (also "not required", so an alert raised
// before an agent restart resolves after the reboot); later observations
// only when they differ from the delivered state. The state only changes on
// successful delivery, so an undelivered event is sent again on the next
// check while the state still differs.
type rebootTracker struct {
	known    bool
	required bool
}

// check queries the status once and reports a difference.
func (t *rebootTracker) check(ctx context.Context, status RebootStatusFunc, report RebootReportFunc, now time.Time) error {
	ri, err := status(ctx)
	if err != nil {
		return err
	}
	if t.known && ri.Required == t.required {
		return nil
	}
	ev := RebootEvent{Kind: EventRebootNotRequired, Time: now}
	if ri.Required {
		ev.Kind = EventRebootRequired
		ev.Reasons, ev.Truncated = limitReasons(ri.Reasons)
	}
	if report(ctx, ev) {
		t.known, t.required = true, ri.Required
	}
	return nil
}

// limitReasons caps the number and the length of reboot reasons.
func limitReasons(in []string) ([]string, bool) {
	truncated := false
	out := make([]string, 0, min(len(in), MaxRebootEventReasons))
	for i, r := range in {
		if i == MaxRebootEventReasons {
			truncated = true
			break
		}
		if len(r) > MaxRebootEventReasonLen {
			r = strings.ToValidUTF8(r[:MaxRebootEventReasonLen], "")
			truncated = true
		}
		out = append(out, r)
	}
	return out, truncated
}

// WatchReboot checks the reboot status every interval until ctx ends and
// reports changes (the first observation at start as well). Status errors
// and undelivered events are retried on the next check.
func WatchReboot(ctx context.Context, interval time.Duration, status RebootStatusFunc, report RebootReportFunc) {
	var tr rebootTracker
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		_ = tr.check(ctx, status, report, time.Now()) // errors: retried on the next check
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
