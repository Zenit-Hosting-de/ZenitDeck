// Package conngen numbers the control connections of the agent.
//
// Every control session that received a Welcome gets a new, strictly
// increasing generation. The connection code stores the generation in the
// context of the actions received over that session (WithGeneration), so
// that handlers can tell whether an action arrived over a connection that
// was established after some earlier event. The firewall uses this to accept
// a confirmation only over a NEW connection to the panel (SECURITY.md 4.3):
// a successful reconnect proves that the panel is still reachable with the
// new rules, whereas an already established connection may survive a ruleset
// that blocks new connections (conntrack).
package conngen

import (
	"context"
	"math"
	"sync/atomic"
)

// Counter hands out connection generations. The zero value is ready to use;
// the first generation is 1 (0 means "no connection").
type Counter struct {
	n atomic.Uint64
}

// Next starts a new generation and returns it. Call it once per control
// session, right after the Welcome was received.
func (c *Counter) Next() uint64 {
	for {
		cur := c.n.Load()
		if cur == math.MaxUint64 {
			panic("conngen: generation counter overflow")
		}
		if c.n.CompareAndSwap(cur, cur+1) {
			return cur + 1
		}
	}
}

// Current returns the generation of the newest connection (0 before the first).
func (c *Counter) Current() uint64 { return c.n.Load() }

type ctxKey struct{}

// WithGeneration returns ctx annotated with the connection generation gen.
func WithGeneration(ctx context.Context, gen uint64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKey{}, gen)
}

// FromContext returns the connection generation stored in ctx.
func FromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	g, ok := ctx.Value(ctxKey{}).(uint64)
	return g, ok && g > 0
}
