// Package clock provides the agent's time base: the local clock corrected by
// the offset to the panel clock from Welcome, but only up to a configured
// maximum (Welcome.panel_time is not signed; docs/ARCHITECTURE.md 3.4).
package clock

import (
	"sync"
	"time"
)

// Clock is safe for concurrent use.
type Clock struct {
	maxCorrection time.Duration
	local         func() time.Time

	mu         sync.RWMutex
	offset     time.Duration // applied offset (bounded)
	measured   time.Duration // last measured offset (unbounded)
	floorAt    time.Time     // local time when floorPanel was anchored (carries monotonic reading)
	floorPanel time.Time     // monotonic non-decreasing lower bound on panel time
}

// New returns a clock that applies offsets up to maxCorrection (0 = never).
// local may be nil (time.Now).
func New(maxCorrection time.Duration, local func() time.Time) *Clock {
	if local == nil {
		local = time.Now
	}
	now := local()
	return &Clock{
		maxCorrection: maxCorrection,
		local:         local,
		floorAt:       now,
		floorPanel:    now,
	}
}

// Now returns the corrected time.
func (c *Clock) Now() time.Time {
	c.mu.RLock()
	off := c.offset
	c.mu.RUnlock()
	return c.local().Add(off)
}

// ReplayNow returns a time base for replay and expiry checks that cannot be
// shifted backwards by an unsigned Welcome.panel_time. It follows Now() when
// a bounded positive offset moves it forward, and otherwise advances
// monotonically from the highest anchored time (initially local time at New).
func (c *Clock) ReplayNow() time.Time {
	now := c.local()
	c.mu.RLock()
	off := c.offset
	floorAt := c.floorAt
	floorPanel := c.floorPanel
	c.mu.RUnlock()
	corrected := now.Add(off)
	elapsed := now.Sub(floorAt)
	if elapsed < 0 {
		elapsed = 0
	}
	anchored := floorPanel.Add(elapsed)
	if corrected.Before(anchored) {
		return anchored
	}
	return corrected
}

// StartFloor returns the minimum acceptable issued_at timestamp for a process
// that started at local time start. An unsigned Welcome.panel_time may raise
// the floor (within maxCorrection) but can never lower it below start or a
// previously raised floor.
func (c *Clock) StartFloor(start time.Time) time.Time {
	c.mu.RLock()
	floorAt := c.floorAt
	floorPanel := c.floorPanel
	c.mu.RUnlock()
	if elapsed := floorAt.Sub(start); elapsed >= 0 {
		if shifted := floorPanel.Add(-elapsed); shifted.After(start) {
			return shifted
		}
	}
	return start
}

// Local returns the uncorrected local time.
func (c *Clock) Local() time.Time { return c.local() }

// Offset returns the currently applied offset.
func (c *Clock) Offset() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.offset
}

// Measured returns the last measured (unbounded) offset.
func (c *Clock) Measured() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.measured
}

// Observe records the panel time received at local time localAt. The offset
// is applied only if its absolute value does not exceed the maximum
// correction; otherwise the local clock is used (fail closed). It reports
// whether the offset was applied. The replay-protection floor used by
// ReplayNow and StartFloor is only ever advanced, never lowered.
func (c *Clock) Observe(panelTime, localAt time.Time) bool {
	off := panelTime.Sub(localAt)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.measured = off
	if c.maxCorrection <= 0 || off < -c.maxCorrection || off > c.maxCorrection {
		c.offset = 0
		return false
	}
	c.offset = off
	elapsed := localAt.Sub(c.floorAt)
	if elapsed < 0 {
		elapsed = 0
	}
	anchored := c.floorPanel.Add(elapsed)
	if panelTime.After(anchored) {
		c.floorPanel = panelTime
		if !localAt.Before(c.floorAt) {
			c.floorAt = localAt
		}
	}
	return true
}
