// Package ratelimit provides an in-memory per-key token bucket limiter.
package ratelimit

import (
	"container/list"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// DefaultMaxKeys is the key limit of New.
const DefaultMaxKeys = 100000

// idleTTL is how long an unused key is kept; idle keys are removed every gcEvery.
const (
	idleTTL = 30 * time.Minute
	gcEvery = 10 * time.Minute
)

// Limiter limits events per key (e.g. ClientKey of the client IP). It tracks
// at most maxKeys keys: when a new key arrives at the limit, the least
// recently seen key is forgotten (its next event starts with a full bucket).
// Memory use is therefore bounded however many distinct keys clients send.
type Limiter struct {
	mu      sync.Mutex
	limit   rate.Limit
	burst   int
	maxKeys int
	entries map[string]*list.Element // value: *entry
	lru     *list.List               // front: most recently seen
	lastGC  time.Time
	now     func() time.Time
}

type entry struct {
	key  string
	l    *rate.Limiter
	seen time.Time
}

// New allows `burst` events immediately and then one event every `every`,
// per key, for at most DefaultMaxKeys keys.
func New(every time.Duration, burst int) *Limiter {
	return NewWithMax(every, burst, DefaultMaxKeys)
}

// NewWithMax is New with a key limit (values below 1 are treated as 1).
func NewWithMax(every time.Duration, burst, maxKeys int) *Limiter {
	return &Limiter{limit: rate.Every(every), burst: burst, maxKeys: max(maxKeys, 1),
		entries: map[string]*list.Element{}, lru: list.New(), lastGC: time.Now(), now: time.Now}
}

// Allow reports whether an event for key may happen now.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastGC) > gcEvery {
		l.gc(now)
	}
	el, ok := l.entries[key]
	if ok {
		l.lru.MoveToFront(el)
	} else {
		for len(l.entries) >= l.maxKeys {
			l.remove(l.lru.Back())
		}
		el = l.lru.PushFront(&entry{key: key, l: rate.NewLimiter(l.limit, l.burst)})
		l.entries[key] = el
	}
	e := el.Value.(*entry)
	e.seen = now
	return e.l.AllowN(now, 1)
}

// Exhausted reports whether key has no event left right now, without
// consuming one or starting to track an unknown key. Callers that count only
// failures check Exhausted before the work and call Allow on failure.
// Exhausted keys are moved to the front of the LRU so active callers are not
// evicted first under new-key churn.
func (l *Limiter) Exhausted(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	el, ok := l.entries[key]
	if !ok {
		return false
	}
	now := l.now()
	e := el.Value.(*entry)
	if e.l.TokensAt(now) >= 1 {
		return false
	}
	l.lru.MoveToFront(el)
	e.seen = now
	return true
}

// Len returns the number of tracked keys.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// gc removes the keys not seen for idleTTL (they are at the back of the list)
// whose bucket has refilled completely: forgetting such a key changes nothing,
// while forgetting a still limited key (every > idleTTL) would hand an
// attacker who just waits a fresh bucket early.
func (l *Limiter) gc(now time.Time) {
	for el := l.lru.Back(); el != nil; {
		e := el.Value.(*entry)
		if now.Sub(e.seen) <= idleTTL {
			break
		}
		prev := el.Prev()
		if e.l.TokensAt(now) >= float64(l.burst) {
			l.remove(el)
		}
		el = prev
	}
	l.lastGC = now
}

func (l *Limiter) remove(el *list.Element) {
	l.lru.Remove(el)
	delete(l.entries, el.Value.(*entry).key)
}

// ClientKey returns the rate limit key of a client address: IPv4 addresses
// (also IPv4-mapped IPv6 addresses) as they are, IPv6 addresses as their /64
// prefix. A single IPv6 client usually controls a whole /64 and could
// otherwise rotate addresses to get a fresh bucket for every attempt. Values
// that are not an IP address are returned unchanged.
func ClientKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.WithZone("").Unmap()
	if a.Is4() {
		return a.String()
	}
	return netip.PrefixFrom(a, 64).Masked().String()
}
