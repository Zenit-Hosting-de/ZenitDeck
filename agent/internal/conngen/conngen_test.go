package conngen

import (
	"context"
	"math"
	"sync"
	"testing"
)

func TestCounterAndContext(t *testing.T) {
	var c Counter
	if c.Current() != 0 {
		t.Fatalf("Current = %d, want 0", c.Current())
	}
	tests := []struct {
		name   string
		ctx    context.Context
		want   uint64
		wantOK bool
	}{
		{"nil", nil, 0, false},
		{"none", context.Background(), 0, false},
		{"zero", WithGeneration(context.Background(), 0), 0, false},
		{"shadow zero", WithGeneration(WithGeneration(context.Background(), 9), 0), 0, false},
		{"nil parent", WithGeneration(nil, 7), 7, true},
		{"first", WithGeneration(context.Background(), c.Next()), 1, true},
		{"second", WithGeneration(context.Background(), c.Next()), 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := FromContext(tt.ctx)
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("FromContext = %d,%v want %d,%v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
	if c.Current() != 2 {
		t.Fatalf("Current = %d, want 2", c.Current())
	}
}

func TestCounterConcurrentAndOverflow(t *testing.T) {
	var c Counter
	const workers = 16
	const perWorker = 500
	results := make(chan uint64, workers*perWorker)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var prev uint64
			for j := 0; j < perWorker; j++ {
				g := c.Next()
				if g <= prev {
					t.Errorf("non-increasing generation: %d <= %d", g, prev)
				}
				if cur := c.Current(); cur < g {
					t.Errorf("Current() = %d < %d", cur, g)
				}
				prev = g
				results <- g
			}
		}()
	}
	wg.Wait()
	close(results)
	seen := make(map[uint64]bool, workers*perWorker)
	for g := range results {
		if seen[g] {
			t.Fatalf("duplicate generation %d", g)
		}
		seen[g] = true
	}
	if len(seen) != workers*perWorker || c.Current() != workers*perWorker {
		t.Fatalf("got %d unique generations, Current=%d", len(seen), c.Current())
	}

	c.n.Store(math.MaxUint64)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on MaxUint64 overflow")
			}
		}()
		c.Next()
	}()
	if c.Current() != math.MaxUint64 {
		t.Fatalf("Current after overflow = %d, want MaxUint64", c.Current())
	}
}
