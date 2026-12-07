package ratelimit

import (
	"testing"
	"time"
)

func TestLimiter(t *testing.T) {
	l := New(time.Hour, 2)
	tests := []struct {
		key  string
		want bool
	}{
		{"a", true}, {"a", true}, {"a", false}, {"b", true},
	}
	for i, tt := range tests {
		if got := l.Allow(tt.key); got != tt.want {
			t.Fatalf("step %d key %s: got %v", i, tt.key, got)
		}
	}
}
