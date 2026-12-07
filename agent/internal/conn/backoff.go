package conn

import (
	"math/rand/v2"
	"sync/atomic"
	"time"
)

// Backoff computes exponential reconnect delays with jitter. The delay for
// attempt n is drawn uniformly from [d/2, d] with d = min(Min * 2^n, Max), so
// many agents reconnecting after a panel restart spread out over time while
// the delay never exceeds Max.
type Backoff struct {
	Min time.Duration
	Max time.Duration
	// Rand returns a float in [0,1); nil uses math/rand/v2.
	Rand func() float64

	attempt int
}

// DefaultBackoff returns the production backoff (1s .. 60s).
func DefaultBackoff() Backoff { return Backoff{Min: time.Second, Max: 60 * time.Second} }

// Next returns the delay before the next attempt and advances the attempt counter.
func (b *Backoff) Next() time.Duration {
	minD, maxD := b.Min, b.Max
	if minD <= 0 {
		minD = time.Second
	}
	if maxD < minD {
		maxD = minD
	}
	d := minD
	for i := 0; i < b.attempt && d < maxD; i++ {
		d *= 2
	}
	if d > maxD {
		d = maxD
	}
	if b.attempt < 62 {
		b.attempt++
	}
	r := rand.Float64
	if b.Rand != nil {
		r = b.Rand
	}
	half := d / 2
	return half + time.Duration(r()*float64(d-half))
}

// Reset starts over with the minimum delay (after a successful connection).
func (b *Backoff) Reset() { b.attempt = 0 }

// Clock is the agent's view of the panel time: local time corrected by the
// offset learned from Welcome.panel_time. It is safe for concurrent use.
type Clock struct {
	offset atomic.Int64
}

// Now returns the corrected time.
func (c *Clock) Now() time.Time { return time.Now().Add(c.Offset()) }

// Offset returns the current offset (panel time - local time).
func (c *Clock) Offset() time.Duration { return time.Duration(c.offset.Load()) }

// SetOffset sets the offset.
func (c *Clock) SetOffset(d time.Duration) { c.offset.Store(int64(d)) }
