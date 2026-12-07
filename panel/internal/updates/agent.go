package updates

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// AgentClient is the subset of *gateway.Gateway used by updates.
type AgentClient interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ AgentClient = (*gateway.Gateway)(nil)

// ProgressSink is the hook the gateway must call for every ActionProgress
// message it receives (currently ignored in gateway.handle). agentID is the
// authenticated agent of the connection, never a value from the message.
// Implementations must not block.
type ProgressSink interface {
	HandleActionProgress(agentID uuid.UUID, p *agentv1.ActionProgress)
}

// ProgressRouter implements ProgressSink and routes progress messages to the
// job that issued the action (matched by action_id and agent id).
type ProgressRouter struct {
	mu   sync.Mutex
	subs map[string]progressSub
}

type progressSub struct {
	agentID uuid.UUID
	ch      chan *agentv1.ActionProgress
}

var _ ProgressSink = (*ProgressRouter)(nil)

// NewProgressRouter returns an empty router.
func NewProgressRouter() *ProgressRouter {
	return &ProgressRouter{subs: map[string]progressSub{}}
}

// HandleActionProgress implements ProgressSink. Messages for unknown actions,
// from another agent, or for a subscriber whose buffer is full are dropped.
func (r *ProgressRouter) HandleActionProgress(agentID uuid.UUID, p *agentv1.ActionProgress) {
	if p == nil {
		return
	}
	r.mu.Lock()
	s, ok := r.subs[p.GetActionId()]
	r.mu.Unlock()
	if !ok || s.agentID != agentID {
		return
	}
	select {
	case s.ch <- p:
	default:
	}
}

// subscribe registers a buffered channel for an action. The returned function
// unregisters it (the channel is not closed; callers stop reading).
func (r *ProgressRouter) subscribe(actionID string, agentID uuid.UUID, buf int) (<-chan *agentv1.ActionProgress, func()) {
	ch := make(chan *agentv1.ActionProgress, buf)
	r.mu.Lock()
	r.subs[actionID] = progressSub{agentID: agentID, ch: ch}
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.subs, actionID)
		r.mu.Unlock()
	}
}

// ConnectionEvent reports that an agent connected or disconnected.
type ConnectionEvent struct {
	AgentID   uuid.UUID
	Connected bool
	At        time.Time
}

// ConnectionEvents delivers agent connection changes. It is optional: without
// it the reboot wait polls AgentClient.IsConnected and the boot time stored
// from the agent's Hello inventory.
type ConnectionEvents interface {
	Subscribe() (<-chan ConnectionEvent, func())
}

// Connections is a ConnectionEvents broker. The gateway calls AgentConnected
// after registering a control stream and AgentDisconnected after removing it.
// Calls never block; events for slow subscribers are dropped (the reboot wait
// also polls).
type Connections struct {
	mu   sync.Mutex
	subs map[chan ConnectionEvent]struct{}
	now  func() time.Time
}

var _ ConnectionEvents = (*Connections)(nil)

// NewConnections returns a broker.
func NewConnections() *Connections {
	return &Connections{subs: map[chan ConnectionEvent]struct{}{}, now: time.Now}
}

// AgentConnected publishes a connect event.
func (c *Connections) AgentConnected(id uuid.UUID) {
	c.publish(ConnectionEvent{AgentID: id, Connected: true})
}

// AgentDisconnected publishes a disconnect event.
func (c *Connections) AgentDisconnected(id uuid.UUID) { c.publish(ConnectionEvent{AgentID: id}) }

func (c *Connections) publish(ev ConnectionEvent) {
	ev.At = c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for ch := range c.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// Subscribe implements ConnectionEvents.
func (c *Connections) Subscribe() (<-chan ConnectionEvent, func()) {
	ch := make(chan ConnectionEvent, 64)
	c.mu.Lock()
	c.subs[ch] = struct{}{}
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		delete(c.subs, ch)
		c.mu.Unlock()
	}
}
