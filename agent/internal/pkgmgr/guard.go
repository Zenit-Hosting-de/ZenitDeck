package pkgmgr

import (
	"context"
	"sync"
	"time"
)

// Guard serializes package operations and reboot scheduling.
type Guard struct {
	mu       sync.Mutex
	busy     bool
	op       string
	rebootAt time.Time
}

// TryAcquire marks op as running or returns ErrBusy.
func (g *Guard) TryAcquire(op string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy {
		return &BusyError{Running: g.op}
	}
	g.busy, g.op = true, op
	return nil
}

// Release ends the running operation.
func (g *Guard) Release() {
	g.mu.Lock()
	g.busy, g.op = false, ""
	g.mu.Unlock()
}

// Running returns the running operation ("" if idle).
func (g *Guard) Running() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.op
}

// SetRebootAt records a scheduled reboot; upgrades are refused afterwards.
func (g *Guard) SetRebootAt(t time.Time) {
	g.mu.Lock()
	g.rebootAt = t
	g.mu.Unlock()
}

// RebootPendingGrace is how long after the scheduled time a reboot still
// counts as pending (after that the reboot was evidently cancelled).
const RebootPendingGrace = 5 * time.Minute

// RebootPending reports whether a scheduled reboot is pending at now.
func (g *Guard) RebootPending(now time.Time) bool {
	at := g.RebootAt()
	return !at.IsZero() && now.Before(at.Add(RebootPendingGrace))
}

// RebootAt returns the scheduled reboot time (zero if none).
func (g *Guard) RebootAt() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rebootAt
}

// BusyError is returned while another operation runs. It matches ErrBusy
// with errors.Is.
type BusyError struct{ Running string }

func (e *BusyError) Error() string { return ErrBusy.Error() + " (" + e.Running + ")" }

// Is implements errors.Is.
func (e *BusyError) Is(target error) bool { return target == ErrBusy }

// Exclusive wraps m so that Refresh, ListUpgrades and Upgrade never run
// concurrently (ErrBusy). RebootStatus is read-only and not serialized.
// Upgrades are refused once a reboot was scheduled.
func Exclusive(m Manager, g *Guard) Manager { return &exclusive{m: m, g: g} }

type exclusive struct {
	m Manager
	g *Guard
}

func (e *exclusive) Name() string { return e.m.Name() }

func (e *exclusive) Refresh(ctx context.Context) error {
	if err := e.g.TryAcquire("refresh"); err != nil {
		return err
	}
	defer e.g.Release()
	return e.m.Refresh(ctx)
}

func (e *exclusive) ListUpgrades(ctx context.Context, securityOnly bool) (*UpgradeList, error) {
	if err := e.g.TryAcquire("list"); err != nil {
		return nil, err
	}
	defer e.g.Release()
	return e.m.ListUpgrades(ctx, securityOnly)
}

func (e *exclusive) Upgrade(ctx context.Context, mode Mode, names []string, autoremove bool, progress func(string)) (*Report, error) {
	if err := e.g.TryAcquire("upgrade"); err != nil {
		return nil, err
	}
	defer e.g.Release()
	if e.g.RebootPending(time.Now()) {
		return nil, ErrRebootScheduled
	}
	return e.m.Upgrade(ctx, mode, names, autoremove, progress)
}

func (e *exclusive) RebootStatus(ctx context.Context) (*RebootInfo, error) {
	return e.m.RebootStatus(ctx)
}
