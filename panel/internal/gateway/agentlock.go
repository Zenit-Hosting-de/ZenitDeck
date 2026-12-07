package gateway

import (
	"sync"

	"github.com/google/uuid"
)

// agentLocks serializes the registration changes of one agent (status write
// to the database plus registry update) without a global lock: a slow
// database write for one agent must not block IsConnected, Execute or the
// connections of other agents. Entries exist only while someone holds or
// waits for the lock of an agent, so the map stays as small as the number of
// agents connecting or disconnecting at the same moment.
type agentLocks struct {
	mu sync.Mutex
	m  map[uuid.UUID]*agentLock
}

type agentLock struct {
	mu   sync.Mutex
	refs int
}

// lock acquires the lock of id and returns its unlock function.
func (l *agentLocks) lock(id uuid.UUID) func() {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[uuid.UUID]*agentLock{}
	}
	e := l.m[id]
	if e == nil {
		e = &agentLock{}
		l.m[id] = e
	}
	e.refs++
	l.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		l.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(l.m, id)
		}
		l.mu.Unlock()
	}
}

// size returns the number of agents with a held or awaited lock (tests).
func (l *agentLocks) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.m)
}
