package metrics

import (
	"errors"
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
	clamped := NewHubWithMax(0, 0, 0)
	if clamped.buffer != 1 || clamped.maxSubs != 1 || clamped.maxLatest != 1 {
		t.Fatalf("clamped limits = %d, %d, %d; want 1, 1, 1", clamped.buffer, clamped.maxSubs, clamped.maxLatest)
	}
}

func TestHubMaxSubscribers(t *testing.T) {
	h := NewHubWithMax(2, 2, 10)
	s1, err := h.TrySubscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := h.TrySubscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.TrySubscribe(nil); !errors.Is(err, ErrTooManySubscribers) {
		t.Fatalf("3rd TrySubscribe err = %v, want ErrTooManySubscribers", err)
	}
	// Subscribe returns an unsubscribed handle without exceeding maxSubs.
	extra := h.Subscribe(nil)
	if h.Subscribers() != 2 {
		t.Fatalf("subscribers = %d, want 2", h.Subscribers())
	}
	h.Publish(uuid.New(), sampleAt(testNow))
	if len(extra.C()) != 0 {
		t.Fatal("unsubscribed handle received an update")
	}
	extra.Close()
	s1.Close()
	s3, err := h.TrySubscribe(nil)
	if err != nil {
		t.Fatalf("TrySubscribe after Close failed: %v", err)
	}
	s2.Close()
	s3.Close()
	if h.Subscribers() != 0 {
		t.Fatalf("subscribers after closing all = %d, want 0", h.Subscribers())
	}
}

func TestHubLatestLRUEviction(t *testing.T) {
	h := NewHubWithMax(1, 10, 2)
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	h.Publish(a, sampleAt(testNow))
	h.Publish(b, sampleAt(testNow))
	// Refresh a so b becomes least recently published.
	h.Publish(a, sampleAt(testNow.Add(time.Second)))
	h.Publish(c, sampleAt(testNow))

	if _, ok := h.Latest(b); ok {
		t.Fatal("expected least recently published server b to be evicted")
	}
	if _, ok := h.Latest(a); !ok {
		t.Fatal("expected refreshed server a to remain cached")
	}
	if _, ok := h.Latest(c); !ok {
		t.Fatal("expected newly published server c to remain cached")
	}
}

func TestHubRejectsInvalidTimestamp(t *testing.T) {
	h := NewHub(1)
	id := uuid.New()
	if h.Publish(id, &agentv1.MetricSample{Time: &timestamppb.Timestamp{Nanos: -1}}) {
		t.Fatal("invalid timestamp must be rejected")
	}
	if _, ok := h.Latest(id); ok {
		t.Fatal("invalid timestamp must not populate latest")
	}
}

func TestHubConcurrent(t *testing.T) {
	h := NewHubWithMax(4, 16, 8)
	ids := make([]uuid.UUID, 12)
	for i := range ids {
		ids[i] = uuid.New()
	}
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for i := range 100 {
				id := ids[(i+seed)%len(ids)]
				h.Publish(id, sampleAt(testNow.Add(time.Duration(i)*time.Millisecond)))
				_, _ = h.Latest(id)
				if i%17 == 0 {
					h.Forget(id)
				}
			}
		}(g)
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				sub, err := h.TrySubscribe(ids[:i%len(ids)])
				if err != nil {
					continue
				}
				select {
				case <-sub.C():
				default:
				}
				sub.Close()
			}
		}()
	}
	wg.Wait()
}
