package alerts

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

type chanSource struct{ ch chan AgentEvent }

func (c chanSource) Events() <-chan AgentEvent { return c.ch }

func TestRestartLoopConfig(t *testing.T) {
	var c RestartLoopConfig
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		mod  func(*RestartLoopConfig)
	}{
		{"threshold", func(c *RestartLoopConfig) { c.Threshold = 1 }},
		{"window", func(c *RestartLoopConfig) { c.Window.Duration = time.Second }},
		{"kind", func(c *RestartLoopConfig) { c.EventKinds = []string{"Bad Kind"} }},
		{"self", func(c *RestartLoopConfig) { c.EventKinds = []string{KindContainerRestartLoop} }},
		{"empty kinds", func(c *RestartLoopConfig) { c.EventKinds = []string{} }},
		{"pair window negative", func(c *RestartLoopConfig) { c.PairWindow.Duration = -time.Second }},
		{"pair window not shorter than window", func(c *RestartLoopConfig) { c.PairWindow = c.Window }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultRestartLoopConfig()
			tc.mod(&c)
			if c.Validate() == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestRestartLoopObserve(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	srv, other := uuid.New(), uuid.New()
	ev := func(server uuid.UUID, kind, id string, at time.Duration) AgentEvent {
		return AgentEvent{ServerID: server, Kind: kind, Time: t0.Add(at), Attributes: map[string]string{"container_id": id, "container_name": "web"}}
	}
	cfg := DefaultRestartLoopConfig()
	cfg.Threshold = 3
	cfg.Window.Duration = 10 * time.Minute
	tests := []struct {
		name   string
		cfg    func(*RestartLoopConfig)
		events []AgentEvent
		fires  []int // indexes of events that must produce a loop event
	}{
		{
			name:   "three restarts in window",
			events: []AgentEvent{ev(srv, "container_restart", "a", 0), ev(srv, "container_restart", "a", time.Minute), ev(srv, "container_die", "a", 2*time.Minute)},
			fires:  []int{2},
		},
		{
			name:   "spread beyond window",
			events: []AgentEvent{ev(srv, "container_restart", "a", 0), ev(srv, "container_restart", "a", 6*time.Minute), ev(srv, "container_restart", "a", 12*time.Minute)},
		},
		{
			name: "per container and server",
			events: []AgentEvent{ev(srv, "container_restart", "a", 0), ev(srv, "container_restart", "b", time.Minute),
				ev(other, "container_restart", "a", 2*time.Minute), ev(srv, "container_restart", "a", 3*time.Minute)},
		},
		{
			name: "once per window then again",
			events: []AgentEvent{ev(srv, "container_restart", "a", 0), ev(srv, "container_restart", "a", time.Minute),
				ev(srv, "container_restart", "a", 2*time.Minute), ev(srv, "container_restart", "a", 3*time.Minute),
				ev(srv, "container_restart", "a", 11*time.Minute), ev(srv, "container_restart", "a", 12*time.Minute)},
			fires: []int{2, 5},
		},
		{
			name: "die and restart of one manual restart count once",
			events: []AgentEvent{ev(srv, "container_die", "a", 0), ev(srv, "container_restart", "a", 2*time.Second),
				ev(srv, "container_die", "a", time.Minute), ev(srv, "container_restart", "a", time.Minute+time.Second),
				ev(srv, "container_die", "a", 2*time.Minute), ev(srv, "container_restart", "a", 2*time.Minute+time.Second)},
			fires: []int{4},
		},
		{
			name: "rapid crash loop of die events counts every die",
			events: []AgentEvent{ev(srv, "container_die", "a", 0), ev(srv, "container_die", "a", 100*time.Millisecond),
				ev(srv, "container_die", "a", 300*time.Millisecond)},
			fires: []int{2},
		},
		{
			name: "three manual restarts count three (threshold four)",
			cfg:  func(c *RestartLoopConfig) { c.Threshold = 4 },
			events: []AgentEvent{ev(srv, "container_die", "a", 0), ev(srv, "container_restart", "a", time.Second),
				ev(srv, "container_die", "a", time.Minute), ev(srv, "container_restart", "a", time.Minute+time.Second),
				ev(srv, "container_die", "a", 2*time.Minute), ev(srv, "container_restart", "a", 2*time.Minute+time.Second)},
		},
		{
			name:   "other kinds ignored",
			events: []AgentEvent{ev(srv, "unit_failed", "a", 0), ev(srv, "unit_failed", "a", time.Second), ev(srv, "unit_failed", "a", 2*time.Second)},
		},
		{
			name:   "disabled",
			cfg:    func(c *RestartLoopConfig) { c.Enabled = false },
			events: []AgentEvent{ev(srv, "container_restart", "a", 0), ev(srv, "container_restart", "a", 1), ev(srv, "container_restart", "a", 2)},
		},
		{
			name:   "missing container",
			events: []AgentEvent{{ServerID: srv, Kind: "container_restart", Time: t0}, {ServerID: srv, Kind: "container_restart", Time: t0}, {ServerID: srv, Kind: "container_restart", Time: t0}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			if tc.cfg != nil {
				tc.cfg(&c)
			}
			s := NewRestartLoopSource(chanSource{}, c, 1)
			var fired []int
			for i, e := range tc.events {
				if loop, ok := s.Observe(e); ok {
					fired = append(fired, i)
					if loop.Kind != KindContainerRestartLoop || loop.ServerID != e.ServerID || loop.Attributes["restarts"] != "3" ||
						loop.Attributes["container_id"] != e.Attributes["container_id"] || !eventKindRe.MatchString(loop.Kind) {
						t.Fatalf("loop event %+v", loop)
					}
				}
			}
			if len(fired) != len(tc.fires) {
				t.Fatalf("fired at %v, want %v", fired, tc.fires)
			}
			for i := range fired {
				if fired[i] != tc.fires[i] {
					t.Fatalf("fired at %v, want %v", fired, tc.fires)
				}
			}
		})
	}
}

func TestRestartLoopRunForwardsAndEvicts(t *testing.T) {
	up := chanSource{ch: make(chan AgentEvent, 10)}
	cfg := DefaultRestartLoopConfig()
	cfg.Threshold, cfg.MaxTracked = 2, 1
	s := NewRestartLoopSource(up, cfg, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	srv := uuid.New()
	now := time.Now()
	for i, id := range []string{"a", "b", "b"} {
		up.ch <- AgentEvent{ServerID: srv, Kind: "container_restart", Time: now.Add(time.Duration(i) * time.Second), Attributes: map[string]string{"container_name": id}}
	}
	var kinds []string
	for range 4 {
		select {
		case e := <-s.Events():
			kinds = append(kinds, e.Kind)
		case <-time.After(2 * time.Second):
			t.Fatalf("got %v", kinds)
		}
	}
	if kinds[3] != KindContainerRestartLoop || s.Loops() != 1 || len(s.track) != 1 {
		t.Fatalf("kinds %v loops %d tracked %d", kinds, s.Loops(), len(s.track))
	}
	close(up.ch)
	<-done
}
