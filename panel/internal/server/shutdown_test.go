package server

import (
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

// TestDrainThenClose checks the shutdown order of App.Serve: the agent
// gateway is closed only after the job engine stopped, or once the bounded
// wait expired.
func TestDrainThenClose(t *testing.T) {
	tests := []struct {
		name      string
		stopAfter time.Duration // job engine stops after this (0 = never)
		timeout   time.Duration
		wantMin   time.Duration // closeFn not called before
		wantMax   time.Duration
	}{
		{name: "engine stops first", stopAfter: 50 * time.Millisecond, timeout: 5 * time.Second,
			wantMin: 50 * time.Millisecond, wantMax: 4 * time.Second},
		{name: "bounded wait expires", timeout: 100 * time.Millisecond,
			wantMin: 100 * time.Millisecond, wantMax: 4 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done := make(chan struct{})
			var engineStopped atomic.Bool
			if tt.stopAfter > 0 {
				go func() {
					time.Sleep(tt.stopAfter)
					engineStopped.Store(true)
					close(done)
				}()
			}
			start := time.Now()
			var closedAt time.Duration
			var stoppedBeforeClose bool
			drainThenClose(slog.New(slog.NewTextHandler(io.Discard, nil)), done, tt.timeout, func() {
				closedAt = time.Since(start)
				stoppedBeforeClose = engineStopped.Load()
			})
			if closedAt < tt.wantMin || closedAt > tt.wantMax {
				t.Fatalf("gateway closed after %s, want between %s and %s", closedAt, tt.wantMin, tt.wantMax)
			}
			if tt.stopAfter > 0 && !stoppedBeforeClose {
				t.Fatal("gateway closed before the job engine stopped")
			}
		})
	}
}
