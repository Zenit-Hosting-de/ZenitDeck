package alerts

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// AgentEvent is an event reported by an agent, attributed to the
// authenticated server (never to an id taken from the message).
type AgentEvent struct {
	ServerID   uuid.UUID
	Kind       string
	Message    string
	Attributes map[string]string
	Time       time.Time
}

// EventSource delivers agent events to the evaluator.
type EventSource interface {
	Events() <-chan AgentEvent
}

// Limits for untrusted event content (a compromised agent controls it).
const (
	maxEventMessage    = 500
	maxEventAttrs      = 16
	maxEventAttrKey    = 64
	maxEventAttrValue  = 256
	maxEventClockSkew  = 5 * time.Minute
	maxEventAgeAllowed = 24 * time.Hour
)

// EventHub is the EventSource fed by the agent gateway (see Publish). It
// never blocks the gateway: events beyond the buffer are dropped and counted.
type EventHub struct {
	ch      chan AgentEvent
	dropped atomic.Uint64
	now     func() time.Time
}

// NewEventHub returns a hub buffering up to buffer events.
func NewEventHub(buffer int) *EventHub {
	if buffer < 1 {
		buffer = 1
	}
	return &EventHub{ch: make(chan AgentEvent, buffer), now: time.Now}
}

// Events implements EventSource.
func (h *EventHub) Events() <-chan AgentEvent { return h.ch }

// Dropped returns the number of events dropped because the buffer was full.
func (h *EventHub) Dropped() uint64 { return h.dropped.Load() }

// Publish hands an agent event to the evaluator. serverID must be the
// authenticated agent id of the connection. Only event kinds that can match a
// rule need to be published, but publishing all is fine. Returns false if the
// event was invalid or dropped.
func (h *EventHub) Publish(serverID uuid.UUID, ev *agentv1.Event) bool {
	if ev == nil || serverID == uuid.Nil || !eventKindRe.MatchString(ev.GetKind()) {
		return false
	}
	now := h.now()
	t := now
	if ev.GetTime() != nil && ev.GetTime().IsValid() {
		// Agent clocks are not trusted beyond a sane window.
		if et := ev.GetTime().AsTime(); et.Before(now.Add(maxEventClockSkew)) && et.After(now.Add(-maxEventAgeAllowed)) {
			t = et
		}
	}
	attrs := make(map[string]string, min(len(ev.GetAttributes()), maxEventAttrs))
	for k, v := range ev.GetAttributes() {
		if len(attrs) >= maxEventAttrs {
			break
		}
		if k == "" || len(k) > maxEventAttrKey || !utf8.ValidString(k) {
			continue
		}
		attrs[sanitize(k, false)] = truncateRunes(sanitize(v, false), maxEventAttrValue)
	}
	e := AgentEvent{ServerID: serverID, Kind: ev.GetKind(), Message: truncateRunes(sanitize(ev.GetMessage(), false), maxEventMessage),
		Attributes: attrs, Time: t}
	select {
	case h.ch <- e:
		return true
	default:
		h.dropped.Add(1)
		return false
	}
}

// validUnitName checks a unit name reported by an agent before it becomes
// part of an alert (fingerprint, details, messages).
func validUnitName(u string) bool {
	if u == "" || len(u) > maxPatternLen || strings.ContainsAny(u, "/\\*?[]") {
		return false
	}
	for _, r := range u {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- watch hub

// Hub fans alert events out to WatchAlerts streams. Publishing never blocks;
// a subscriber whose queue overflows is closed (Lost reports it) and must
// resynchronize with ListAlerts.
type Hub struct {
	buffer int
	mu     sync.Mutex
	subs   map[*Subscription]struct{}
}

// Subscription is a WatchAlerts subscriber.
type Subscription struct {
	C    chan *apiv1.AlertEvent
	lost atomic.Bool
	hub  *Hub
	once sync.Once
}

// NewHub returns a hub whose subscribers queue up to buffer events.
func NewHub(buffer int) *Hub {
	if buffer < 1 {
		buffer = 1
	}
	return &Hub{buffer: buffer, subs: map[*Subscription]struct{}{}}
}

// Subscribe registers a subscriber; call Close when done.
func (h *Hub) Subscribe() *Subscription {
	s := &Subscription{C: make(chan *apiv1.AlertEvent, h.buffer), hub: h}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

// Lost reports whether events were dropped because the subscriber was too slow
// (the channel is closed then).
func (s *Subscription) Lost() bool { return s.lost.Load() }

// Close unregisters the subscriber.
func (s *Subscription) Close() {
	s.hub.mu.Lock()
	s.hub.remove(s)
	s.hub.mu.Unlock()
}

// remove must be called with h.mu held.
func (h *Hub) remove(s *Subscription) {
	if _, ok := h.subs[s]; ok {
		delete(h.subs, s)
		s.once.Do(func() { close(s.C) })
	}
}

// Publish sends ev to all subscribers. ev must not be modified afterwards.
func (h *Hub) Publish(ev *apiv1.AlertEvent) {
	if h == nil || ev == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.C <- ev:
		default:
			s.lost.Store(true)
			h.remove(s)
		}
	}
}
