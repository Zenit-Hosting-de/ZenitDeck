package tunnel

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Causes with which an agent session (and with it every tunnel) is cut.
var (
	errReconnectTimeout = errors.New("control stream not re-established in time")
	errAgentSuperseded  = errors.New("another cluster agent registered for the cluster")
)

// maxSessionSerials is how many certificate serials of a session's control
// streams are remembered: the current one and its predecessor (renewal).
const maxSessionSerials = 2

const (
	// defaultIdentifyBurst allows a short burst of fresh DB checks for a
	// previous certificate during a renewal transition so revocation is caught promptly.
	defaultIdentifyBurst = 8
	// defaultIdentifyRefillInterval caps sustained DB checks for a previous serial.
	defaultIdentifyRefillInterval = time.Second
	// defaultIdentifyErrorCooldown suppresses repeated DB checks after Unavailable.
	defaultIdentifyErrorCooldown = 5 * time.Second
)

type identifyCall struct {
	done chan struct{}
	err  error
}

type serialIdentify struct {
	inflight *identifyCall
	tokens   float64
	lastRef  time.Time
	errUntil time.Time
	lastErr  error
}

func (st *serialIdentify) allow(now time.Time, burst int, refill time.Duration) bool {
	if st.lastRef.IsZero() {
		st.tokens = float64(burst)
		st.lastRef = now
	} else if elapsed := now.Sub(st.lastRef); elapsed > 0 {
		st.tokens = min(float64(burst), st.tokens+float64(elapsed)/float64(refill))
		st.lastRef = now
	}
	if st.tokens < 1 {
		return false
	}
	st.tokens--
	return true
}

// agentSession groups the tunnels of one cluster agent identity (agent id
// bound to its cluster). Unlike agentConn it outlives control stream
// reconnects, including the reconnect after a certificate renewal, so that
// running watch/exec/port-forward tunnels are not cut by them. The session
// is cut, which ends every tunnel at once, when
//   - the panel disconnects the cluster (Disconnect: deleted, re-imported,
//     certificates revoked) or shuts down,
//   - another agent registers for the same cluster (the old one is retired),
//   - no control stream of the agent came back within Options.ReconnectGrace
//     (the panel then cannot reach the agent with revocations or key updates
//     and does not keep its tunnels; this also bounds how long the session
//     of an agent that went away stays registered).
type agentSession struct {
	agentID   uuid.UUID
	clusterID uuid.UUID

	ctx    context.Context // done once the session is cut
	cancel context.CancelCauseFunc

	// tunnels counts open and opening tunnels across reconnects
	// (Options.MaxTunnelsPerCluster).
	tunnels atomic.Int32

	pmu     sync.Mutex
	pending map[string]*pendingTunnel // by stream id, guarded by pmu

	// imu guards identifies (never acquired while holding Gateway.mu, and
	// Gateway.mu is never acquired while holding imu).
	imu        sync.Mutex
	identifies map[string]*serialIdentify

	// Guarded by Gateway.mu.
	ctrl    *agentConn  // current control stream, nil while orphaned
	serials []string    // serials of the last control streams, newest last
	orphan  *time.Timer // ReconnectGrace timer while orphaned
}

type pendingTunnel struct {
	via      *agentConn         // control stream the TunnelOpen went out on
	ch       chan *tunnelStream // the accepted stream, buffered 1
	rejected chan string        // TunnelAck reason, buffered 1
	gone     chan struct{}      // closed when via ended without successor
}

func newSession(agentID, clusterID uuid.UUID) *agentSession {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &agentSession{agentID: agentID, clusterID: clusterID, ctx: ctx, cancel: cancel,
		pending: map[string]*pendingTunnel{}, identifies: map[string]*serialIdentify{}}
}

// attachLocked makes c the current control stream (g.mu held).
func (s *agentSession) attachLocked(c *agentConn) {
	if s.orphan != nil {
		s.orphan.Stop()
		s.orphan = nil
	}
	s.ctrl = c
	c.sess = s
	if !slices.Contains(s.serials, c.info.Serial) {
		s.serials = append(s.serials, c.info.Serial)
		if len(s.serials) > maxSessionSerials {
			s.serials = slices.Clone(s.serials[len(s.serials)-maxSessionSerials:])
		}
	}
}

func (s *agentSession) acquire(limit int) bool {
	for {
		n := s.tunnels.Load()
		if int(n) >= limit {
			return false
		}
		if s.tunnels.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// addPending registers a pending open sent via c; it fails when c already
// ended (see endConn).
func (s *agentSession) addPending(streamID string, c *agentConn) (*pendingTunnel, bool) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	if c.ended {
		return nil, false
	}
	p := &pendingTunnel{via: c, ch: make(chan *tunnelStream, 1), rejected: make(chan string, 1), gone: make(chan struct{})}
	s.pending[streamID] = p
	return p, true
}

// endConn marks c as ended. With fail (no successor connected), the opens
// still pending on c fail at once; otherwise they stay valid until the open
// timeout, since the agent may still open them after its reconnect.
func (s *agentSession) endConn(c *agentConn, fail bool) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	c.ended = true
	if !fail {
		return
	}
	for id, p := range s.pending {
		if p.via == c {
			close(p.gone)
			delete(s.pending, id)
		}
	}
}

// claim hands an opened tunnel stream to the waiting Dial.
func (s *agentSession) claim(streamID string, ts *tunnelStream) bool {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	p := s.pending[streamID]
	if p == nil {
		return false
	}
	delete(s.pending, streamID)
	select {
	case p.ch <- ts:
		return true
	default:
		return false
	}
}

// reject delivers a TunnelAck refusal to the waiting Dial.
func (s *agentSession) reject(streamID, reason string) {
	s.pmu.Lock()
	p := s.pending[streamID]
	s.pmu.Unlock()
	if p != nil {
		select {
		case p.rejected <- reason:
		default:
		}
	}
}

// removePending forgets a pending open; a stream the agent delivered in the
// meantime is ended (claim and remove share pmu).
func (s *agentSession) removePending(streamID string, p *pendingTunnel) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	if s.pending[streamID] == p {
		delete(s.pending, streamID)
	}
	select {
	case ts := <-p.ch:
		ts.end()
	default:
	}
}

// hasPending reports whether at least one TunnelOpen awaits a stream.
func (s *agentSession) hasPending() bool {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	return len(s.pending) > 0
}

// pendingCount returns the number of pending opens (tests).
func (s *agentSession) pendingCount() int {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	return len(s.pending)
}

// --- session registry of the gateway -------------------------------------

// sessionForLocked returns the session for a newly registered control stream
// of c's agent and the sessions that must be cut because of it (other agents
// of the same cluster, a stale binding of the agent id). g.mu is held.
func (g *Gateway) sessionForLocked(c *agentConn) (*agentSession, []*agentSession) {
	var cut []*agentSession
	for id, s := range g.sessions {
		if (s.clusterID == c.info.ClusterID) != (id == c.info.AgentID) {
			cut = append(cut, g.detachLocked(s))
		}
	}
	s := g.sessions[c.info.AgentID]
	if s == nil {
		s = newSession(c.info.AgentID, c.info.ClusterID)
		g.sessions[c.info.AgentID] = s
	}
	s.attachLocked(c)
	return s, cut
}

// detachLocked removes s from the registry (g.mu held) and returns it for
// kill.
func (g *Gateway) detachLocked(s *agentSession) *agentSession {
	if g.sessions[s.agentID] == s {
		delete(g.sessions, s.agentID)
	}
	if s.orphan != nil {
		s.orphan.Stop()
		s.orphan = nil
	}
	return s
}

// kill cuts a detached session: its control stream and every tunnel end.
func (g *Gateway) kill(s *agentSession, cause error) {
	g.mu.RLock()
	c := s.ctrl
	g.mu.RUnlock()
	if s.ctx.Err() == nil {
		if n := s.tunnels.Load(); n > 0 {
			g.log.Info("cluster agent tunnels cut", "agent_id", s.agentID, "cluster_id", s.clusterID, "tunnels", n, "reason", cause)
		}
	}
	s.cancel(cause)
	if c != nil {
		c.cancel(cause)
	}
}

// orphanLocked handles the end of the session's current control stream
// without successor (g.mu held). It returns true when the session must be
// killed now (already detached); otherwise it stays, with its tunnels and
// the serials of its certificates, for ReconnectGrace.
func (g *Gateway) orphanLocked(s *agentSession) bool {
	s.ctrl = nil
	if g.sessions[s.agentID] != s {
		return true // already detached
	}
	if s.orphan == nil {
		s.orphan = time.AfterFunc(g.opts.ReconnectGrace, func() { g.orphanExpired(s) })
	}
	return false
}

func (g *Gateway) orphanExpired(s *agentSession) {
	g.mu.Lock()
	if s.ctrl != nil || g.sessions[s.agentID] != s {
		g.mu.Unlock()
		return // reconnected (or already gone) meanwhile
	}
	g.detachLocked(s)
	g.mu.Unlock()
	g.kill(s, errReconnectTimeout)
}

// sessionCount returns the number of registered sessions (tests).
func (g *Gateway) sessionCount() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.sessions)
}
