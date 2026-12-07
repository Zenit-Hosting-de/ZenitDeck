// Package ratelimit provides an in-memory per-key token bucket limiter.
package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limiter limits events per key (e.g. client IP).
type Limiter struct {
	mu      sync.Mutex
	limit   rate.Limit
	burst   int
	entries map[string]*entry
	lastGC  time.Time
}

type entry struct {
	l    *rate.Limiter
	seen time.Time
}

// New allows `burst` events immediately and then one event every `every`.
func New(every time.Duration, burst int) *Limiter {
	return &Limiter{limit: rate.Every(every), burst: burst, entries: map[string]*entry{}, lastGC: time.Now()}
}

// Allow reports whether an event for key may happen now.
func (l *Limiter) Allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastGC) > 10*time.Minute {
		for k, e := range l.entries {
			if now.Sub(e.seen) > 30*time.Minute {
				delete(l.entries, k)
			}
		}
		l.lastGC = now
	}
	e, ok := l.entries[key]
	if !ok {
		e = &entry{l: rate.NewLimiter(l.limit, l.burst)}
		l.entries[key] = e
	}
	e.seen = now
	return e.l.AllowN(now, 1)
}
