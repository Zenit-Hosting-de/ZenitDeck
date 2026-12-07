package clock

import (
	"testing"
	"time"
)

func TestObserve(t *testing.T) {
	local := time.Unix(1_800_000_000, 0)
	tests := []struct {
		name        string
		max         time.Duration
		offset      time.Duration
		wantApplied bool
	}{
		{"small offset applied", 10 * time.Minute, 5 * time.Second, true},
		{"negative offset applied", 10 * time.Minute, -9 * time.Minute, true},
		{"too large offset ignored", 10 * time.Minute, 11 * time.Minute, false},
		{"correction disabled", 0, time.Second, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := New(tt.max, func() time.Time { return local })
			if got := c.Observe(local.Add(tt.offset), local); got != tt.wantApplied {
				t.Fatalf("applied = %v", got)
			}
			want := local
			if tt.wantApplied {
				want = local.Add(tt.offset)
			}
			if !c.Now().Equal(want) || c.Measured() != tt.offset || !c.Local().Equal(local) {
				t.Fatalf("now %v measured %v", c.Now(), c.Measured())
			}
		})
	}
}
