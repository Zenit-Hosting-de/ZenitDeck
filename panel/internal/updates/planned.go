package updates

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// PlannedReboots records the reboots the runner issued (updates.install with
// a reboot policy, updates.reboot, and so reboots inside rollouts) from the
// moment the reboot is issued until the agent reconnects, at most until the
// scheduled reboot time plus updates.reconnect_timeout. The alert evaluator
// suppresses server_offline for these servers (a planned reboot is no
// outage); when the server does not come back in time the entry ends and the
// alert fires normally. The registry is in memory: like the alert evaluator
// it belongs to the single panel instance.
type PlannedReboots struct {
	mu   sync.Mutex
	seq  uint64
	byID map[uuid.UUID]plannedReboot
	now  func() time.Time
}

type plannedReboot struct {
	seq   uint64
	until time.Time
}

// NewPlannedReboots returns an empty registry.
func NewPlannedReboots() *PlannedReboots {
	return &PlannedReboots{byID: map[uuid.UUID]plannedReboot{}, now: time.Now}
}

// begin records a planned reboot of serverID until the deadline; the returned
// function ends it (it does not remove a newer entry of the same server).
func (p *PlannedReboots) begin(serverID uuid.UUID, until time.Time) func() {
	if p == nil {
		return func() {}
	}
	p.mu.Lock()
	p.seq++
	seq := p.seq
	p.byID[serverID] = plannedReboot{seq: seq, until: until}
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if cur, ok := p.byID[serverID]; ok && cur.seq == seq {
			delete(p.byID, serverID)
		}
	}
}

// PlannedReboots returns the servers with a planned reboot in progress and
// the end of the suppression (entries past their deadline are left out).
func (p *PlannedReboots) PlannedReboots() map[uuid.UUID]time.Time {
	if p == nil {
		return nil
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[uuid.UUID]time.Time, len(p.byID))
	for id, r := range p.byID {
		if r.until.After(now) {
			out[id] = r.until
		}
	}
	return out
}
