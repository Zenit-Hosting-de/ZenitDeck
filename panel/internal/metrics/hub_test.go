package metrics

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func sampleAt(t time.Time) *agentv1.MetricSample {
	return &agentv1.MetricSample{Time: timestamppb.New(t)}
}

func TestHubPublishAndLatest(t *testing.T) {
	h := NewHub(4)
	a := uuid.New()
	t0 := testNow

	tests := []struct {
		name      string
		sample    *agentv1.MetricSample
		want      bool
		wantLatst time.Time
	}{
		{"first", sampleAt(t0), true, t0},
		{"newer", sampleAt(t0.Add(10 * time.Second)), true, t0.Add(10 * time.Second)},
		{"same time", sampleAt(t0.Add(10 * time.Second)), false, t0.Add(10 * time.Second)},
		{"older (buffered)", sampleAt(t0.Add(-time.Minute)), false, t0.Add(10 * time.Second)},
		{"nil", nil, false, t0.Add(10 * time.Second)},
		{"no time", &agentv1.MetricSample{}, false, t0.Add(10 * time.Second)},
	}
	for _, tt := range tests {
		if got := h.Publish(a, tt.sample); got != tt.want {
			t.Errorf("%s: Publish = %v, want %v", tt.name, got, tt.want)
		}
		l, ok := h.Latest(a)
		if !ok || !l.GetTime().AsTime().Equal(tt.wantLatst) {
			t.Errorf("%s: latest = %v", tt.name, l)
		}
	}
	h.Forget(a)
	if _, ok := h.Latest(a); ok {
		t.Error("Forget did not remove the sample")
	}
}

func TestHubFanOut(t *testing.T) {
	h := NewHub(8)
	a, b := uuid.New(), uuid.New()
	all := h.Subscribe(nil)
	onlyA := h.Subscribe([]uuid.UUID{a})
	onlyB := h.Subscribe([]uuid.UUID{b})
	defer all.Close()
	defer onlyA.Close()
	defer onlyB.Close()

	h.Publish(a, sampleAt(testNow))
	h.Publish(b, sampleAt(testNow))
	h.Publish(a, sampleAt(testNow.Add(time.Second)))

	tests := []struct {
		name string
		sub  *Subscription
		want []uuid.UUID
	}{
		{"all", all, []uuid.UUID{a, b, a}},
		{"only a", onlyA, []uuid.UUID{a, a}},
		{"only b", onlyB, []uuid.UUID{b}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i, want := range tt.want {
				select {
				case u := <-tt.sub.C():
					if u.ServerID != want {
						t.Fatalf("update %d for %v, want %v", i, u.ServerID, want)
					}
				default:
					t.Fatalf("update %d missing", i)
				}
			}
			select {
			case u := <-tt.sub.C():
				t.Fatalf("unexpected update %v", u)
			default:
			}
		})
	}
}

func TestHubSlowSubscriberDoesNotBlock(t *testing.T) {
	h := NewHub(2)
	a := uuid.New()
	slow := h.Subscribe(nil)
	fast := h.Subscribe(nil)
	defer slow.Close()
	defer fast.Close()

	received := 0
	var wg sync.WaitGroup
	wg.Add(1)
	done := make(chan struct{})
	go func() {
		defer wg.Done()
		for {
			select {
			case <-fast.C():
				received++
			case <-done:
				return
			}
		}
	}()

	const n = 100
	finished := make(chan struct{})
	go func() {
		for i := 1; i <= n; i++ {
			h.Publish(a, sampleAt(testNow.Add(time.Duration(i)*time.Second)))
			time.Sleep(100 * time.Microsecond)
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish blocked on a slow subscriber")
	}
	// Let the fast reader drain its queue.
	deadline := time.Now().Add(2 * time.Second)
	for len(fast.C()) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(done)
	wg.Wait()

	if got := slow.Dropped(); got != n-2 {
		t.Errorf("slow subscriber dropped %d, want %d", got, n-2)
	}
	if len(slow.C()) != 2 {
		t.Errorf("slow queue length %d, want 2", len(slow.C()))
	}
	if uint64(received)+fast.Dropped() != n {
		t.Errorf("fast subscriber: received %d + dropped %d != %d", received, fast.Dropped(), n)
	}
	if got, want := h.DroppedTotal(), slow.Dropped()+fast.Dropped(); got != want {
		t.Errorf("hub dropped total %d, want %d", got, want)
	}
}

func TestHubClose(t *testing.T) {
	h := NewHub(1)
	s := h.Subscribe(nil)
	if h.Subscribers() != 1 {
		t.Fatal("subscriber not registered")
	}
	s.Close()
	s.Close() // idempotent
	if h.Subscribers() != 0 {
		t.Fatal("subscriber not removed")
	}
	h.Publish(uuid.New(), sampleAt(testNow))
	if len(s.C()) != 0 {
		t.Fatal("closed subscription received an update")
	}
	if NewHub(0).buffer != 1 {
		t.Fatal("buffer must be at least 1")
	}
}
