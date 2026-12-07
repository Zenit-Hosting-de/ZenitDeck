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

	mu       sync.RWMutex
	offset   time.Duration // applied offset (bounded)
	measured time.Duration // last measured offset (unbounded)
}

// New returns a clock that applies offsets up to maxCorrection (0 = never).
// local may be nil (time.Now).
func New(maxCorrection time.Duration, local func() time.Time) *Clock {
	if local == nil {
		local = time.Now
	}
	return &Clock{maxCorrection: maxCorrection, local: local}
}

// Now returns the corrected time.
func (c *Clock) Now() time.Time {
	c.mu.RLock()
	off := c.offset
	c.mu.RUnlock()
	return c.local().Add(off)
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
// whether the offset was applied.
func (c *Clock) Observe(panelTime, localAt time.Time) bool {
	off := panelTime.Sub(localAt)
	abs := off
	if abs < 0 {
		abs = -abs
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.measured = off
	if abs > c.maxCorrection {
		c.offset = 0
		return false
	}
	c.offset = off
	return true
}
