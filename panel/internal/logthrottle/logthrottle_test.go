package logthrottle

import (
	"math"
	"sync"
	"testing"
	"time"
)

func TestWindow(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	type step struct {
		at             time.Duration
		weight         int64
		wantOK         bool
		wantSuppressed int
		wantWeight     int64
	}
	tests := []struct {
		name     string
		interval time.Duration
		budget   int
		steps    []step
	}{
		{"one per interval", time.Minute, 1, []step{
			{0, 3, true, 0, 0},
			{time.Second, 2, false, 0, 0},
			{30 * time.Second, 5, false, 0, 0},
			{time.Minute, 1, true, 2, 7},
			{time.Minute + time.Second, 1, false, 0, 0},
			{3 * time.Minute, 4, true, 1, 1},
		}},
		{"budget of three", time.Minute, 3, []step{
			{0, 0, true, 0, 0},
			{1, 0, true, 0, 0},
			{2, 0, true, 0, 0},
			{3, 0, false, 0, 0},
			{4, 0, false, 0, 0},
			{time.Minute, 0, true, 2, 0},
		}},
		{"clock going backwards starts a new window", time.Minute, 1, []step{
			{time.Minute, 0, true, 0, 0},
			{0, 0, true, 0, 0},
		}},
		{"disabled", 0, 1, []step{
			{0, 0, true, 0, 0},
			{0, 0, true, 0, 0},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := New(tt.interval, tt.budget)
			for i, s := range tt.steps {
				ok, n, wt := w.Allow(t0.Add(s.at), s.weight)
				if ok != s.wantOK || n != s.wantSuppressed || wt != s.wantWeight {
					t.Fatalf("step %d: Allow = %v, %d, %d; want %v, %d, %d", i, ok, n, wt, s.wantOK, s.wantSuppressed, s.wantWeight)
				}
			}
		})
	}
}

func TestWindowDue(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		at     time.Duration
		force  bool
		wantOK bool
		wantN  int
	}{
		{"window still open", 30 * time.Second, false, false, 0},
		{"window ended", time.Minute, false, true, 2},
		{"forced", time.Second, true, true, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := New(time.Minute, 1)
			w.Allow(t0, 0)
			w.Allow(t0, 1)
			w.Allow(t0, 1)
			ok, n, wt := w.Due(t0.Add(tt.at), tt.force)
			if ok != tt.wantOK || n != tt.wantN {
				t.Fatalf("Due = %v, %d, %d", ok, n, wt)
			}
			if ok {
				if wt != 2 {
					t.Fatalf("weight %d, want 2", wt)
				}
				if ok, _, _ := w.Due(t0.Add(time.Hour), true); ok {
					t.Fatal("Due reported the same events twice")
				}
			}
		})
	}
}

func TestWindowSaturationAndNegativeWeight(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := New(time.Minute, 1)
	if ok, _, _ := w.Allow(t0, 0); !ok {
		t.Fatal("first Allow must succeed")
	}
	w.Allow(t0.Add(time.Second), -5)
	w.Allow(t0.Add(2*time.Second), math.MaxInt64-2)
	w.Allow(t0.Add(3*time.Second), 10)
	ok, n, wt := w.Allow(t0.Add(time.Minute), 0)
	if !ok || n != 3 || wt != math.MaxInt64 {
		t.Fatalf("Allow = %v, %d, %d; want true, 3, %d", ok, n, wt, int64(math.MaxInt64))
	}

	w.mu.Lock()
	w.suppressed = math.MaxInt
	w.used = w.budget
	w.start = t0.Add(time.Minute)
	w.mu.Unlock()
	w.Allow(t0.Add(time.Minute+time.Second), 1)
	ok, n, _ = w.Due(t0.Add(2*time.Minute), false)
	if !ok || n != math.MaxInt {
		t.Fatalf("Due after MaxInt saturation = %v, %d; want true, MaxInt", ok, n)
	}
}

func TestWindowDueClockBackwards(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	w := New(time.Minute, 1)
	w.Allow(t0, 0)
	w.Allow(t0, 4)
	ok, n, wt := w.Due(t0.Add(-time.Second), false)
	if !ok || n != 1 || wt != 4 {
		t.Fatalf("Due with clock backwards = %v, %d, %d; want true, 1, 4", ok, n, wt)
	}
}

func TestWindowConcurrent(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := New(50*time.Millisecond, 2)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				now := t0.Add(time.Duration(i) * time.Millisecond)
				w.Allow(now, int64(id+1))
				if i%10 == 0 {
					w.Due(now, false)
				}
			}
		}(g)
	}
	wg.Wait()
}
