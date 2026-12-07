package alerts

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Container restart loops (Phase 3 step 1).
//
// The agent reports container lifecycle events of its runtime as agent
// events, e.g. Event{kind: "container_restart", attributes: {"container_id":
// ..., "container_name": ..., "exit_code": ...}} (kinds configurable).
// RestartLoopSource sits between the gateway's EventHub and the evaluator: it
// passes every event through unchanged and additionally emits a synthetic
// event of kind KindContainerRestartLoop when one container restarts at least
// Threshold times within Window. An agent_event rule matching that kind turns
// it into an alert (auto_resolve resolves it once the loop stops).
//
// Example rule condition:
//
//	{"agent_event": {"kind": "container_restart_loop", "auto_resolve_seconds": 900}}

// KindContainerRestartLoop is the kind of the synthetic event.
const KindContainerRestartLoop = "container_restart_loop"

// RestartLoopConfig is the "alerts.container_restart_loop" configuration.
type RestartLoopConfig struct {
	// Enabled switches detection on.
	Enabled bool `json:"enabled"`
	// EventKinds are the agent event kinds counted as a restart.
	EventKinds []string `json:"event_kinds"`
	// Threshold restarts within Window make a loop.
	Threshold int      `json:"threshold"`
	Window    Duration `json:"window"`
	// PairWindow: an event of another counted kind for the same container
	// less than PairWindow after the last counted event belongs to the same
	// restart cycle and is not counted again (one "docker restart" reports
	// both container_die and container_restart; a crash loop under a restart
	// policy reports container_die per cycle).
	PairWindow Duration `json:"pair_window"`
	// MaxTracked bounds the tracked containers (oldest entries are evicted).
	MaxTracked int `json:"max_tracked"`
}

// DefaultRestartLoopConfig returns the defaults.
func DefaultRestartLoopConfig() RestartLoopConfig {
	return RestartLoopConfig{
		Enabled:    true,
		EventKinds: []string{"container_restart", "container_die"},
		Threshold:  5,
		Window:     Duration{Duration: 10 * time.Minute},
		PairWindow: Duration{Duration: 30 * time.Second},
		MaxTracked: 10000,
	}
}

// ApplyDefaults fills zero values.
func (c *RestartLoopConfig) ApplyDefaults() {
	d := DefaultRestartLoopConfig()
	if c.EventKinds == nil {
		c.EventKinds = d.EventKinds
	}
	if c.Threshold == 0 {
		c.Threshold = d.Threshold
	}
	if c.Window.Duration == 0 {
		c.Window = d.Window
	}
	if c.PairWindow.Duration == 0 {
		c.PairWindow = d.PairWindow
	}
	if c.MaxTracked == 0 {
		c.MaxTracked = d.MaxTracked
	}
}

// Validate checks the configuration.
func (c RestartLoopConfig) Validate() error {
	var errs []error
	if c.Threshold < 2 || c.Threshold > 1000 {
		errs = append(errs, errors.New("alerts.container_restart_loop.threshold must be between 2 and 1000"))
	}
	if c.Window.Duration < time.Minute || c.Window.Duration > 24*time.Hour {
		errs = append(errs, errors.New("alerts.container_restart_loop.window must be between 1m and 24h"))
	}
	if c.PairWindow.Duration <= 0 || c.PairWindow.Duration > 10*time.Minute || c.PairWindow.Duration >= c.Window.Duration {
		errs = append(errs, errors.New("alerts.container_restart_loop.pair_window must be positive, at most 10m and shorter than window"))
	}
	if c.MaxTracked < 1 || c.MaxTracked > 1000000 {
		errs = append(errs, errors.New("alerts.container_restart_loop.max_tracked must be between 1 and 1000000"))
	}
	if len(c.EventKinds) == 0 {
		errs = append(errs, errors.New("alerts.container_restart_loop.event_kinds must not be empty"))
	}
	for _, k := range c.EventKinds {
		if !eventKindRe.MatchString(k) || k == KindContainerRestartLoop {
			errs = append(errs, fmt.Errorf("alerts.container_restart_loop.event_kinds: invalid kind %q", k))
		}
	}
	return errors.Join(errs...)
}

type restartKey struct {
	server    uuid.UUID
	container string
}

type restartTrack struct {
	times    []time.Time
	lastSeen time.Time
	// lastKind / lastAt: the last counted event (PairWindow).
	lastKind string
	lastAt   time.Time
	// firedAt is the time of the last synthetic event (one per window).
	firedAt time.Time
}

// RestartLoopSource is an EventSource that forwards an upstream source and
// adds KindContainerRestartLoop events. Run must be started.
type RestartLoopSource struct {
	cfg   RestartLoopConfig
	up    EventSource
	out   chan AgentEvent
	kinds map[string]bool
	track map[restartKey]*restartTrack
	loops atomic.Uint64
}

// NewRestartLoopSource wraps up. cfg must be validated. When detection is
// disabled the source only forwards.
func NewRestartLoopSource(up EventSource, cfg RestartLoopConfig, buffer int) *RestartLoopSource {
	if buffer < 1 {
		buffer = 1
	}
	kinds := map[string]bool{}
	for _, k := range cfg.EventKinds {
		kinds[k] = true
	}
	return &RestartLoopSource{cfg: cfg, up: up, out: make(chan AgentEvent, buffer), kinds: kinds, track: map[restartKey]*restartTrack{}}
}

// Events implements EventSource.
func (s *RestartLoopSource) Events() <-chan AgentEvent { return s.out }

// Loops returns the number of detected restart loops.
func (s *RestartLoopSource) Loops() uint64 { return s.loops.Load() }

// Run forwards events until ctx ends or the upstream channel is closed.
func (s *RestartLoopSource) Run(ctx context.Context) {
	in := s.up.Events()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-in:
			if !ok {
				return
			}
			if !s.emit(ctx, ev) {
				return
			}
			if loop, ok := s.Observe(ev); ok && !s.emit(ctx, loop) {
				return
			}
		}
	}
}

func (s *RestartLoopSource) emit(ctx context.Context, ev AgentEvent) bool {
	select {
	case s.out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// Observe records ev and returns a synthetic restart-loop event when ev
// completes a loop. Not safe for concurrent use (Run calls it).
func (s *RestartLoopSource) Observe(ev AgentEvent) (AgentEvent, bool) {
	if !s.cfg.Enabled || !s.kinds[ev.Kind] {
		return AgentEvent{}, false
	}
	id := ev.Attributes["container_id"]
	name := ev.Attributes["container_name"]
	key := id
	if key == "" {
		key = name
	}
	if key == "" || len(key) > 128 {
		return AgentEvent{}, false
	}
	k := restartKey{server: ev.ServerID, container: key}
	t := s.track[k]
	if t == nil {
		if len(s.track) >= s.cfg.MaxTracked {
			s.evict()
		}
		t = &restartTrack{}
		s.track[k] = t
	}
	t.lastSeen = ev.Time
	if d := ev.Time.Sub(t.lastAt); t.lastKind != "" && ev.Kind != t.lastKind && d >= 0 && d < s.cfg.PairWindow.Duration {
		return AgentEvent{}, false // second event of the same restart cycle
	}
	t.lastKind, t.lastAt = ev.Kind, ev.Time
	cutoff := ev.Time.Add(-s.cfg.Window.Duration)
	kept := t.times[:0]
	for _, x := range t.times {
		if x.After(cutoff) {
			kept = append(kept, x)
		}
	}
	kept = append(kept, ev.Time)
	t.times = kept
	t.lastSeen = ev.Time
	if len(t.times) > s.cfg.Threshold {
		t.times = t.times[len(t.times)-s.cfg.Threshold:]
	}
	if len(t.times) < s.cfg.Threshold || (!t.firedAt.IsZero() && ev.Time.Sub(t.firedAt) < s.cfg.Window.Duration) {
		return AgentEvent{}, false
	}
	t.firedAt = ev.Time
	s.loops.Add(1)
	label := name
	if label == "" {
		label = id
	}
	attrs := map[string]string{
		"container_id":   id,
		"container_name": name,
		"restarts":       strconv.Itoa(len(t.times)),
		"window_seconds": strconv.Itoa(int(s.cfg.Window.Seconds())),
	}
	if ec, ok := ev.Attributes["exit_code"]; ok {
		attrs["exit_code"] = ec
	}
	return AgentEvent{
		ServerID: ev.ServerID, Kind: KindContainerRestartLoop, Time: ev.Time, Attributes: attrs,
		Message: truncateRunes(fmt.Sprintf("Container %s wurde %d-mal innerhalb von %s neu gestartet", label, len(t.times), s.cfg.Window.Duration), maxEventMessage),
	}, true
}

// evict drops the least recently seen entry.
func (s *RestartLoopSource) evict() {
	var oldest restartKey
	var ot time.Time
	first := true
	for k, t := range s.track {
		if first || t.lastSeen.Before(ot) {
			oldest, ot, first = k, t.lastSeen, false
		}
	}
	delete(s.track, oldest)
}
