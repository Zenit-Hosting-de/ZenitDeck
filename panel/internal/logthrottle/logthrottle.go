// Package logthrottle bounds log records caused by external input (agents),
// so that a misbehaving peer cannot flood the panel log (SECURITY.md 5.2). A
// Window allows a budget of records per interval and counts what it
// suppresses; the next allowed record carries the suppressed counts.
package logthrottle

import (
	"math"
	"sync"
	"time"
)

// Window allows at most Budget records per Interval. It is safe for
// concurrent use.
type Window struct {
	interval time.Duration
	budget   int

	mu    sync.Mutex
	start time.Time
	used  int
	// suppressed and weight accumulate since the last allowed record.
	suppressed int
	weight     int64
}

// New returns a window. A budget below 1 is treated as 1; a non-positive
// interval allows every record.
func New(interval time.Duration, budget int) *Window {
	if budget < 1 {
		budget = 1
	}
	return &Window{interval: interval, budget: budget}
}

// Allow reports whether a record may be written at now. weight is an
// arbitrary amount attached to the event (e.g. rejected samples of a batch).
// When ok is true, suppressed is the number of events suppressed since the
// previous allowed record and weight the sum of their weights (excluding the
// current event); both are then reset.
func (w *Window) Allow(now time.Time, weight int64) (ok bool, suppressed int, suppressedWeight int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.interval <= 0 {
		return true, 0, 0
	}
	if w.start.IsZero() || now.Sub(w.start) >= w.interval || now.Before(w.start) {
		w.start, w.used = now, 0
	}
	if w.used >= w.budget {
		if w.suppressed < math.MaxInt {
			w.suppressed++
		}
		if weight > 0 {
			if w.weight > math.MaxInt64-weight {
				w.weight = math.MaxInt64
			} else {
				w.weight += weight
			}
		}
		return false, 0, 0
	}
	w.used++
	suppressed, suppressedWeight = w.suppressed, w.weight
	w.suppressed, w.weight = 0, 0
	return true, suppressed, suppressedWeight
}

// Due reports suppressed events that have not been summarized yet once the
// window in which they were suppressed has ended (or force is set, e.g. when
// the source goes away), and resets the counters. ok is false when there is
// nothing to report.
func (w *Window) Due(now time.Time, force bool) (ok bool, suppressed int, suppressedWeight int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.suppressed == 0 || (!force && !now.Before(w.start) && now.Sub(w.start) < w.interval) {
		return false, 0, 0
	}
	suppressed, suppressedWeight = w.suppressed, w.weight
	w.suppressed, w.weight = 0, 0
	return true, suppressed, suppressedWeight
}
