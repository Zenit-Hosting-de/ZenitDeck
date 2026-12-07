package conngen

import (
	"context"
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
		{"none", context.Background(), 0, false},
		{"zero", WithGeneration(context.Background(), 0), 0, false},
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
