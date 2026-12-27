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

func TestReplayFloorAndStartFloor(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	now := base
	c := New(10*time.Minute, func() time.Time { return now })

	// Negative Welcome.panel_time must not move ReplayNow or StartFloor backwards.
	if !c.Observe(base.Add(-9*time.Minute), now) {
		t.Fatal("expected bounded negative offset to be recorded")
	}
	if !c.Now().Equal(base.Add(-9 * time.Minute)) {
		t.Fatalf("Now() = %v, want %v", c.Now(), base.Add(-9*time.Minute))
	}
	if !c.ReplayNow().Equal(base) {
		t.Fatalf("ReplayNow() = %v, want %v", c.ReplayNow(), base)
	}
	if got := c.StartFloor(base); !got.Equal(base) {
		t.Fatalf("StartFloor() = %v, want %v", got, base)
	}

	// Time advances by 5m; a backward panel_time cannot rewind ReplayNow.
	now = base.Add(5 * time.Minute)
	if !c.Observe(base, now) {
		t.Fatal("expected -5m offset to be applied to Now()")
	}
	if !c.ReplayNow().Equal(now) {
		t.Fatalf("ReplayNow() after backward observe = %v, want %v", c.ReplayNow(), now)
	}

	// A positive bounded offset advances ReplayNow and StartFloor.
	if !c.Observe(now.Add(4*time.Minute), now) {
		t.Fatal("expected +4m offset to be applied")
	}
	if want := now.Add(4 * time.Minute); !c.ReplayNow().Equal(want) {
		t.Fatalf("ReplayNow() after positive observe = %v, want %v", c.ReplayNow(), want)
	}
	if want := base.Add(4 * time.Minute); !c.StartFloor(base).Equal(want) {
		t.Fatalf("StartFloor() after positive observe = %v, want %v", c.StartFloor(base), want)
	}

	// A subsequent backward offset (or out-of-range offset) cannot lower either floor.
	now = now.Add(2 * time.Minute) // base + 7m
	if !c.Observe(now.Add(-2*time.Minute), now) {
		t.Fatal("expected -2m offset to be applied to Now()")
	}
	if want := base.Add(11 * time.Minute); !c.ReplayNow().Equal(want) {
		t.Fatalf("ReplayNow() lowered to %v, want %v", c.ReplayNow(), want)
	}
	if want := base.Add(4 * time.Minute); !c.StartFloor(base).Equal(want) {
		t.Fatalf("StartFloor() lowered to %v, want %v", c.StartFloor(base), want)
	}

	if c.Observe(now.Add(20*time.Minute), now) {
		t.Fatal("expected out-of-range offset to be rejected")
	}
	if want := base.Add(11 * time.Minute); !c.ReplayNow().Equal(want) {
		t.Fatalf("ReplayNow() changed on rejected offset: %v, want %v", c.ReplayNow(), want)
	}
	if want := base.Add(4 * time.Minute); !c.StartFloor(base).Equal(want) {
		t.Fatalf("StartFloor() changed on rejected offset: %v, want %v", c.StartFloor(base), want)
	}

	// Local clock jumping backwards cannot pull ReplayNow below the anchored
	// panel time (base+9m) or lower StartFloor (base+4m).
	now = base.Add(-time.Hour)
	if want := base.Add(9 * time.Minute); !c.ReplayNow().Equal(want) {
		t.Fatalf("ReplayNow() jumped backwards to %v, want %v", c.ReplayNow(), want)
	}
	if want := base.Add(4 * time.Minute); !c.StartFloor(base).Equal(want) {
		t.Fatalf("StartFloor() jumped backwards to %v, want %v", c.StartFloor(base), want)
	}
}

func TestObserveExtremeAndNegativeMaxCorrection(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	c := New(10*time.Minute, func() time.Time { return now })
	// Saturating duration difference (math.MinInt64) must be rejected without overflow.
	if c.Observe(time.Time{}, now) {
		t.Fatal("expected zero panelTime to be rejected")
	}
	if c.Offset() != 0 {
		t.Fatalf("offset = %v, want 0", c.Offset())
	}

	neg := New(-time.Second, func() time.Time { return now })
	if neg.Observe(now, now) {
		t.Fatal("expected negative maxCorrection to disable corrections")
	}
}
