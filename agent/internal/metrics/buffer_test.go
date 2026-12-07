package metrics

import (
	"sync"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func sample(n uint64) *agentv1.MetricSample { return &agentv1.MetricSample{UptimeSeconds: n} }

func ids(s []*agentv1.MetricSample) []uint64 {
	out := make([]uint64, len(s))
	for i, x := range s {
		out[i] = x.UptimeSeconds
	}
	return out
}

func equalIDs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCapacityFor(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		minutes  int
		want     int
	}{
		{name: "default 10s 60min", interval: 10 * time.Second, minutes: 60, want: 360},
		{name: "rounds up", interval: 7 * time.Second, minutes: 1, want: 9},
		{name: "buffer disabled", interval: 10 * time.Second, minutes: 0, want: 1},
		{name: "interval larger than window", interval: time.Hour, minutes: 1, want: 1},
		{name: "invalid interval", interval: 0, minutes: 60, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CapacityFor(tt.interval, tt.minutes); got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}

func TestBuffer(t *testing.T) {
	tests := []struct {
		name        string
		capacity    int
		push        int
		drains      []int
		want        [][]uint64
		wantDropped uint64
		wantLen     int
	}{
		{name: "empty drain", capacity: 3, push: 0, drains: []int{5}, want: [][]uint64{{}}},
		{name: "fifo order", capacity: 5, push: 3, drains: []int{0}, want: [][]uint64{{1, 2, 3}}},
		{name: "overflow drops oldest", capacity: 3, push: 5, drains: []int{0}, want: [][]uint64{{3, 4, 5}}, wantDropped: 2},
		{name: "partial drains", capacity: 4, push: 6, drains: []int{2, 1, 5}, want: [][]uint64{{3, 4}, {5}, {6}}, wantDropped: 2},
		{name: "partial drain leaves rest", capacity: 4, push: 3, drains: []int{2}, want: [][]uint64{{1, 2}}, wantLen: 1},
		{name: "zero capacity becomes one", capacity: 0, push: 3, drains: []int{0}, want: [][]uint64{{3}}, wantDropped: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBuffer(tt.capacity)
			b.Push(nil) // ignored
			for i := 1; i <= tt.push; i++ {
				b.Push(sample(uint64(i)))
			}
			for i, n := range tt.drains {
				if got := ids(b.Drain(n)); !equalIDs(got, tt.want[i]) {
					t.Errorf("drain %d: got %v, want %v", i, got, tt.want[i])
				}
			}
			if b.Dropped() != tt.wantDropped {
				t.Errorf("dropped = %d, want %d", b.Dropped(), tt.wantDropped)
			}
			if b.Len() != tt.wantLen {
				t.Errorf("len = %d, want %d", b.Len(), tt.wantLen)
			}
		})
	}
}

func TestBufferWrapAroundAfterDrain(t *testing.T) {
	b := NewBuffer(3)
	for i := 1; i <= 3; i++ {
		b.Push(sample(uint64(i)))
	}
	b.Drain(2)
	for i := 4; i <= 6; i++ {
		b.Push(sample(uint64(i)))
	}
	if got := ids(b.Drain(0)); !equalIDs(got, []uint64{4, 5, 6}) {
		t.Errorf("got %v", got)
	}
	if b.Dropped() != 1 {
		t.Errorf("dropped = %d", b.Dropped())
	}
}

func TestBufferRequeue(t *testing.T) {
	tests := []struct {
		name        string
		capacity    int
		buffered    []uint64
		requeue     []uint64
		want        []uint64
		wantDropped uint64
	}{
		{name: "fits", capacity: 5, buffered: []uint64{4, 5}, requeue: []uint64{1, 2, 3}, want: []uint64{1, 2, 3, 4, 5}},
		{name: "drops oldest requeued", capacity: 3, buffered: []uint64{4, 5}, requeue: []uint64{1, 2, 3}, want: []uint64{3, 4, 5}, wantDropped: 2},
		{name: "into empty", capacity: 3, requeue: []uint64{1, 2}, want: []uint64{1, 2}},
		{name: "nothing", capacity: 3, buffered: []uint64{1}, want: []uint64{1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBuffer(tt.capacity)
			for _, id := range tt.buffered {
				b.Push(sample(id))
			}
			var rq []*agentv1.MetricSample
			for _, id := range tt.requeue {
				rq = append(rq, sample(id))
			}
			b.Requeue(rq)
			if got := ids(b.Drain(0)); !equalIDs(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
			if b.Dropped() != tt.wantDropped {
				t.Errorf("dropped = %d, want %d", b.Dropped(), tt.wantDropped)
			}
		})
	}
}

func TestBufferConcurrent(t *testing.T) {
	b := NewBuffer(100)
	var wg sync.WaitGroup
	var drained sync.Map
	for w := range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 250 {
				b.Push(sample(uint64(w*1000 + i)))
			}
		}()
		go func() {
			defer wg.Done()
			for range 100 {
				for _, s := range b.Drain(7) {
					drained.Store(s.UptimeSeconds, true)
				}
			}
		}()
	}
	wg.Wait()
	n := 0
	drained.Range(func(any, any) bool { n++; return true })
	if total := uint64(n) + uint64(b.Len()) + b.Dropped(); total != 1000 {
		t.Errorf("drained+len+dropped = %d, want 1000", total)
	}
	if b.Cap() != 100 {
		t.Errorf("cap = %d", b.Cap())
	}
}

func TestNewBatchMessage(t *testing.T) {
	m := NewBatchMessage([]*agentv1.MetricSample{sample(1), sample(2)})
	if got := ids(m.GetMetrics().GetSamples()); !equalIDs(got, []uint64{1, 2}) {
		t.Errorf("got %v", got)
	}
}
