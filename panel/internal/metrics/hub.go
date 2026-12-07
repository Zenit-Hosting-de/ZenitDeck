package metrics

import (
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Update is a new latest sample of a server.
type Update struct {
	ServerID uuid.UUID
	// Sample must be treated as read-only; it is shared by all subscribers.
	Sample *agentv1.MetricSample
}

// Hub keeps the latest sample per server in memory and fans new samples out to
// subscribers (WatchLatest streams). Publishing never blocks: when a
// subscriber's queue is full the update is dropped for that subscriber and
// counted (Subscription.Dropped).
type Hub struct {
	buffer int
	// dropped counts updates dropped for any subscriber since startup.
	dropped atomic.Uint64

	mu     sync.RWMutex
	latest map[uuid.UUID]*agentv1.MetricSample
	subs   map[*Subscription]struct{}
}

// NewHub returns a hub whose subscriptions queue up to buffer updates.
func NewHub(buffer int) *Hub {
	if buffer < 1 {
		buffer = 1
	}
	return &Hub{buffer: buffer, latest: map[uuid.UUID]*agentv1.MetricSample{}, subs: map[*Subscription]struct{}{}}
}

// Publish records s as the latest sample of the server and notifies
// subscribers. Samples that are not newer than the current latest one (e.g.
// buffered samples delivered after a reconnect) are ignored; Publish then
// returns false. s must not be modified afterwards.
func (h *Hub) Publish(serverID uuid.UUID, s *agentv1.MetricSample) bool {
	if s == nil || s.GetTime() == nil {
		return false
	}
	h.mu.Lock()
	if cur, ok := h.latest[serverID]; ok && !s.GetTime().AsTime().After(cur.GetTime().AsTime()) {
		h.mu.Unlock()
		return false
	}
	h.latest[serverID] = s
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
	s, ok := h.latest[serverID]
	return s, ok
}

// Forget drops the cached sample of a deleted server.
func (h *Hub) Forget(serverID uuid.UUID) {
	h.mu.Lock()
	delete(h.latest, serverID)
	h.mu.Unlock()
}

// Subscribe returns a subscription for the given servers; no ids means all
// servers. The caller must call Close.
func (h *Hub) Subscribe(serverIDs []uuid.UUID) *Subscription {
	sub := &Subscription{hub: h, ch: make(chan Update, h.buffer)}
	if len(serverIDs) > 0 {
		sub.filter = make(map[uuid.UUID]struct{}, len(serverIDs))
		for _, id := range serverIDs {
			sub.filter[id] = struct{}{}
		}
	}
	h.mu.Lock()
	h.subs[sub] = struct{}{}
	h.mu.Unlock()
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
