package metrics

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestPlanRange(t *testing.T) {
	cfg := DefaultConfig()
	now := testNow
	tests := []struct {
		name     string
		from, to time.Time
		step     time.Duration
		want     Plan
		wantErr  error
	}{
		{
			name: "default last hour",
			want: Plan{From: now.Add(-time.Hour), To: now, Step: 10 * time.Second, Source: SourceRaw, DiskSource: SourceRaw, DiskStep: 10 * time.Second},
		},
		{
			name: "6 hours auto",
			from: now.Add(-6 * time.Hour), to: now,
			want: Plan{From: now.Add(-6 * time.Hour), To: now, Step: time.Minute, Source: Source1m, DiskSource: SourceRaw, DiskStep: time.Minute},
		},
		{
			name: "1 day auto",
			from: now.Add(-24 * time.Hour), to: now,
			want: Plan{From: now.Add(-24 * time.Hour), To: now, Step: 5 * time.Minute, Source: Source1m, DiskSource: SourceRaw, DiskStep: 5 * time.Minute},
		},
		{
			name: "7 days auto",
			from: now.Add(-7 * day), to: now,
			want: Plan{From: now.Add(-7 * day), To: now, Step: 30 * time.Minute, Source: Source1m, DiskSource: SourceRaw, DiskStep: 30 * time.Minute},
		},
		{
			name: "30 days auto uses 1h buckets",
			from: now.Add(-30 * day), to: now,
			want: Plan{From: now.Add(-30 * day), To: now, Step: 2 * time.Hour, Source: Source1h, DiskSource: Source1h, DiskStep: 2 * time.Hour},
		},
		{
			name: "explicit small step on old data falls back to 1m",
			from: now.Add(-10 * day), to: now.Add(-10*day + time.Hour), step: 10 * time.Second,
			want: Plan{From: now.Add(-10 * day), To: now.Add(-10*day + time.Hour), Step: time.Minute, Source: Source1m, DiskSource: Source1h, DiskStep: time.Hour},
		},
		{
			name: "explicit step beyond 1m retention uses 1h",
			from: now.Add(-60 * day), to: now.Add(-60*day + 6*time.Hour), step: time.Minute,
			want: Plan{From: now.Add(-60 * day), To: now.Add(-60*day + 6*time.Hour), Step: time.Hour, Source: Source1h, DiskSource: Source1h, DiskStep: time.Hour},
		},
		{
			name: "explicit step rounded up to the source resolution",
			from: now.Add(-2 * time.Hour), to: now, step: 90 * time.Second,
			want: Plan{From: now.Add(-2 * time.Hour), To: now, Step: 2 * time.Minute, Source: Source1m, DiskSource: SourceRaw, DiskStep: 2 * time.Minute},
		},
		{
			name: "explicit tiny step is raised to keep the point count bounded",
			from: now.Add(-24 * time.Hour), to: now, step: time.Second,
			// 86400 s / 2000 points = 43.2 s -> 44 s, raw
			want: Plan{From: alignDown(now.Add(-24*time.Hour), 44*time.Second), To: now, Step: 44 * time.Second, Source: SourceRaw, DiskSource: SourceRaw, DiskStep: 44 * time.Second},
		},
		{
			name: "fractional step rounded to seconds",
			from: now.Add(-time.Minute), to: now, step: 1500 * time.Millisecond,
			want: Plan{From: now.Add(-time.Minute), To: now, Step: 2 * time.Second, Source: SourceRaw, DiskSource: SourceRaw, DiskStep: 2 * time.Second},
		},
		{
			name: "from aligned down to step",
			from: now.Add(-time.Hour - 7*time.Second), to: now, step: 10 * time.Second,
			want: Plan{From: now.Add(-time.Hour - 10*time.Second), To: now, Step: 10 * time.Second, Source: SourceRaw, DiskSource: SourceRaw, DiskStep: 10 * time.Second},
		},
		{
			name: "from older than all retention is clamped",
			from: now.Add(-1000 * day), to: now,
			want: Plan{From: alignDown(now.Add(-400*day), day), To: now, Step: day, Source: Source1h, DiskSource: Source1h, DiskStep: day},
		},
		{name: "from after to", from: now, to: now.Add(-time.Hour), wantErr: ErrInvalidRange},
		{name: "empty range", from: now, to: now, wantErr: ErrInvalidRange},
		{name: "range entirely before retention", from: now.Add(-900 * day), to: now.Add(-800 * day), wantErr: ErrInvalidRange},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := PlanRange(now, tt.from, tt.to, tt.step, cfg)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if !got.From.Equal(tt.want.From) || !got.To.Equal(tt.want.To) || got.Step != tt.want.Step ||
				got.Source != tt.want.Source || got.DiskSource != tt.want.DiskSource || got.DiskStep != tt.want.DiskStep {
				t.Fatalf("plan = %+v (src %v, disk %v)\nwant %+v (src %v, disk %v)", got, got.Source, got.DiskSource, tt.want, tt.want.Source, tt.want.DiskSource)
			}
			if pts := got.To.Sub(got.From) / got.Step; tt.step == 0 && pts > time.Duration(cfg.MaxPoints)+1 {
				t.Fatalf("auto step yields %d points", pts)
			}
		})
	}
}

func TestAutoStepIsBounded(t *testing.T) {
	for _, rng := range []time.Duration{time.Minute, time.Hour, 3 * time.Hour, 12 * time.Hour, day, 3 * day, 30 * day, 90 * day, 400 * day} {
		s := autoStep(rng, 500)
		if rng/s > 500 {
			t.Errorf("range %v: step %v gives %d points", rng, s, rng/s)
		}
	}
	if s := autoStep(10000*day, 500); s%day != 0 || 10000*day/s > 500 {
		t.Errorf("huge range: step %v", s)
	}
}

func TestAlignDown(t *testing.T) {
	tests := []struct {
		in   time.Time
		step time.Duration
		want time.Time
	}{
		{time.Unix(125, 5e8), 10 * time.Second, time.Unix(120, 0)},
		{time.Unix(125, 5e8), time.Second, time.Unix(125, 0)},
		{time.Unix(7*3600+59, 0), time.Hour, time.Unix(7*3600, 0)},
		{time.Unix(-5, 0), 10 * time.Second, time.Unix(-10, 0)},
		{time.Unix(100, 0), 7 * time.Second, time.Unix(98, 0)},
	}
	for _, tt := range tests {
		if got := alignDown(tt.in, tt.step); !got.Equal(tt.want) {
			t.Errorf("alignDown(%v, %v) = %v, want %v", tt.in.Unix(), tt.step, got.Unix(), tt.want.Unix())
		}
	}
}

func TestCeilDivOverflow(t *testing.T) {
	got := ceilDiv(math.MaxInt64, 500)
	if got <= 0 {
		t.Fatalf("ceilDiv(MaxInt64, 500) = %d, must be positive", got)
	}
	if s := autoStep(math.MaxInt64, 500); s <= 0 || s%day != 0 {
		t.Fatalf("autoStep(MaxInt64, 500) = %v, want positive multiple of day", s)
	}
	p, err := PlanRange(testNow, testNow.Add(-100*day), testNow.AddDate(500, 0, 0), 0, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if p.Step < day {
		t.Fatalf("extreme range step = %v, want >= 1d", p.Step)
	}
}
