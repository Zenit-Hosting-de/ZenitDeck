package gateway

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestAgentLocks checks that the lock of one agent serializes its holders,
// does not block other agents and leaves no entries behind.
func TestAgentLocks(t *testing.T) {
	var l agentLocks
	a, b := uuid.New(), uuid.New()

	unlockA := l.lock(a)
	gotB := make(chan struct{})
	go func() {
		unlock := l.lock(b)
		close(gotB)
		unlock()
	}()
	select {
	case <-gotB:
	case <-time.After(time.Second):
		t.Fatal("lock of b blocked by the lock of a")
	}

	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := l.lock(a)
			if n := inside.Add(1); n > maxInside.Load() {
				maxInside.Store(n)
			}
			time.Sleep(time.Millisecond)
			inside.Add(-1)
			unlock()
		}()
	}
	time.Sleep(20 * time.Millisecond)
	if inside.Load() != 0 {
		t.Fatal("waiter entered while the lock was held")
	}
	unlockA()
	wg.Wait()
	if maxInside.Load() != 1 {
		t.Fatalf("%d holders at once", maxInside.Load())
	}
	if n := l.size(); n != 0 {
		t.Fatalf("%d lock entries left", n)
	}
}

func TestLimitListener(t *testing.T) {
	tests := []struct {
		name     string
		max      int
		dial     int
		wantOpen float64
	}{
		{"below the limit", 3, 2, 2},
		{"at the limit", 2, 4, 2},
		{"unlimited", 0, 3, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			open := prometheus.NewGauge(prometheus.GaugeOpts{Name: "open"})
			l := LimitListener(inner, tt.max, open)
			defer l.Close()
			accepted := make(chan net.Conn, tt.dial)
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					accepted <- c
				}
			}()
			for i := 0; i < tt.dial; i++ {
				c, err := net.Dial("tcp", inner.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
			}
			deadline := time.Now().Add(2 * time.Second)
			for testutil.ToFloat64(open) < tt.wantOpen && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
			if got := testutil.ToFloat64(open); got != tt.wantOpen {
				t.Fatalf("open = %v, want %v", got, tt.wantOpen)
			}
			if tt.max > 0 && tt.dial > tt.max {
				// Closing an accepted connection admits a waiting one.
				(<-accepted).Close()
				time.Sleep(50 * time.Millisecond)
				if got := testutil.ToFloat64(open); got != tt.wantOpen {
					t.Fatalf("after close: open = %v, want %v", got, tt.wantOpen)
				}
				if len(accepted) != tt.max {
					t.Fatalf("%d connections waiting in the channel, want %d", len(accepted), tt.max)
				}
			}
		})
	}
}
