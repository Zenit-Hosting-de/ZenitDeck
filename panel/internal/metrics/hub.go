package metrics

import (
	"container/list"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	// DefaultMaxSubscribers bounds the number of concurrent subscriptions on a Hub.
	DefaultMaxSubscribers = 4096
	// DefaultMaxLatest bounds the number of cached latest samples kept in memory.
	DefaultMaxLatest = 10000
)

// ErrTooManySubscribers is returned by TrySubscribe when the hub already has
// the maximum number of open subscriptions.
var ErrTooManySubscribers = errors.New("too many metric subscribers")

// Update is a new latest sample of a server.
type Update struct {
	ServerID uuid.UUID
	// Sample must be treated as read-only; it is shared by all subscribers.
	Sample *agentv1.MetricSample
}

type latestEntry struct {
	id     uuid.UUID
	sample *agentv1.MetricSample
}

// Hub keeps the latest sample per server in memory and fans new samples out to
// subscribers (WatchLatest streams). Publishing never blocks: when a
// subscriber's queue is full the update is dropped for that subscriber and
// counted (Subscription.Dropped).
type Hub struct {
	buffer    int
	maxSubs   int
	maxLatest int
	// dropped counts updates dropped for any subscriber since startup.
	dropped atomic.Uint64

	mu        sync.RWMutex
	latest    map[uuid.UUID]*list.Element // value: *latestEntry
	latestLRU *list.List                  // front: most recently published
	subs      map[*Subscription]struct{}
}

// NewHub returns a hub whose subscriptions queue up to buffer updates, with
// DefaultMaxSubscribers and DefaultMaxLatest bounds.
func NewHub(buffer int) *Hub {
	return NewHubWithMax(buffer, DefaultMaxSubscribers, DefaultMaxLatest)
}

// NewHubWithMax returns a hub with explicit buffer, subscriber and cached-server
// limits. Values below 1 are treated as 1.
func NewHubWithMax(buffer, maxSubs, maxLatest int) *Hub {
	if buffer < 1 {
		buffer = 1
	}
	if maxSubs < 1 {
		maxSubs = 1
	}
	if maxLatest < 1 {
		maxLatest = 1
	}
	return &Hub{
		buffer:    buffer,
		maxSubs:   maxSubs,
		maxLatest: maxLatest,
		latest:    map[uuid.UUID]*list.Element{},
		latestLRU: list.New(),
		subs:      map[*Subscription]struct{}{},
	}
}

// Publish records s as the latest sample of the server and notifies
// subscribers. Samples that are not newer than the current latest one (e.g.
// buffered samples delivered after a reconnect) are ignored; Publish then
// returns false. s must not be modified afterwards.
func (h *Hub) Publish(serverID uuid.UUID, s *agentv1.MetricSample) bool {
	if s == nil || s.GetTime() == nil || !s.GetTime().IsValid() {
		return false
	}
	t := s.GetTime().AsTime()
	h.mu.Lock()
	if el, ok := h.latest[serverID]; ok {
		e := el.Value.(*latestEntry)
		if !t.After(e.sample.GetTime().AsTime()) {
			h.mu.Unlock()
			return false
		}
		e.sample = s
		h.latestLRU.MoveToFront(el)
	} else {
		for len(h.latest) >= h.maxLatest {
			back := h.latestLRU.Back()
			if back == nil {
				break
			}
			h.latestLRU.Remove(back)
			delete(h.latest, back.Value.(*latestEntry).id)
		}
		el = h.latestLRU.PushFront(&latestEntry{id: serverID, sample: s})
		h.latest[serverID] = el
	}
	// Downgrade is not available on sync.RWMutex; sending under the write lock is
	// fine because sends never block.
	u := Update{ServerID: serverID, Sample: s}
	for sub := range h.subs {
		if !sub.wants(serverID) {
			continue
		}
		select {
		case sub.ch <- u:
		default:
			sub.dropped.Add(1)
			h.dropped.Add(1)
		}
	}
	h.mu.Unlock()
	return true
}

// Latest returns the latest sample published for the server since startup.
func (h *Hub) Latest(serverID uuid.UUID) (*agentv1.MetricSample, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	el, ok := h.latest[serverID]
	if !ok {
		return nil, false
	}
	return el.Value.(*latestEntry).sample, true
}

// Forget drops the cached sample of a deleted server.
func (h *Hub) Forget(serverID uuid.UUID) {
	h.mu.Lock()
	if el, ok := h.latest[serverID]; ok {
		h.latestLRU.Remove(el)
		delete(h.latest, serverID)
	}
	h.mu.Unlock()
}

// TrySubscribe returns a subscription for the given servers (no ids means all
// servers), or ErrTooManySubscribers if the hub is at its subscriber limit.
// The caller must call Close on a returned subscription.
func (h *Hub) TrySubscribe(serverIDs []uuid.UUID) (*Subscription, error) {
	h.mu.Lock()
	if len(h.subs) >= h.maxSubs {
		h.mu.Unlock()
		return nil, ErrTooManySubscribers
	}
	sub := &Subscription{hub: h, ch: make(chan Update, h.buffer)}
	if len(serverIDs) > 0 {
		sub.filter = make(map[uuid.UUID]struct{}, len(serverIDs))
		for _, id := range serverIDs {
			sub.filter[id] = struct{}{}
		}
	}
	h.subs[sub] = struct{}{}
	h.mu.Unlock()
	return sub, nil
}

// Subscribe returns a subscription for the given servers; no ids means all
// servers. The caller must call Close. If the hub is at its subscriber limit,
// an unsubscribed handle is returned so callers never panic or exceed the cap;
// network handlers should use TrySubscribe instead.
func (h *Hub) Subscribe(serverIDs []uuid.UUID) *Subscription {
	sub, err := h.TrySubscribe(serverIDs)
	if err != nil {
		return &Subscription{hub: h, ch: make(chan Update)}
	}
	return sub
}

// Subscribers returns the number of open subscriptions.
func (h *Hub) Subscribers() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

// DroppedTotal returns how many updates were dropped for slow subscribers
// since the hub was created.
func (h *Hub) DroppedTotal() uint64 { return h.dropped.Load() }

// Subscription receives updates for a set of servers.
type Subscription struct {
	hub     *Hub
	ch      chan Update
	filter  map[uuid.UUID]struct{} // nil = all servers
	dropped atomic.Uint64
	once    sync.Once
}

// C returns the update channel. It is never closed; select on it together with
// a context.
func (s *Subscription) C() <-chan Update { return s.ch }

// Dropped returns how many updates were dropped because the queue was full.
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

// Close unsubscribes. It is safe to call more than once.
func (s *Subscription) Close() {
	s.once.Do(func() {
		s.hub.mu.Lock()
		delete(s.hub.subs, s)
		s.hub.mu.Unlock()
	})
}

func (s *Subscription) wants(id uuid.UUID) bool {
	if s.filter == nil {
		return true
	}
	_, ok := s.filter[id]
	return ok
}
