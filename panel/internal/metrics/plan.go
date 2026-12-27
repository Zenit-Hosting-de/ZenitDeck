package metrics

import (
	"errors"
	"time"
)

// Source is the table a range query reads from.
type Source int

// Sources.
const (
	SourceRaw Source = iota
	Source1m
	Source1h
)

func (s Source) String() string {
	switch s {
	case SourceRaw:
		return "raw"
	case Source1m:
		return "1m"
	case Source1h:
		return "1h"
	}
	return "unknown"
}

// resolution is the bucket width of the source.
func (s Source) resolution() time.Duration {
	switch s {
	case Source1m:
		return time.Minute
	case Source1h:
		return time.Hour
	}
	return time.Second
}

// niceSteps are the steps chosen automatically.
var niceSteps = []time.Duration{
	10 * time.Second, 15 * time.Second, 30 * time.Second,
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour,
	day, 2 * day, 7 * day,
}

// explicitPointsFactor allows an explicitly requested step to return up to
// this many times MaxPoints before it is raised.
const explicitPointsFactor = 4

// defaultRange is used when the request has no start time.
const defaultRange = time.Hour

// Plan describes how a range query is executed.
type Plan struct {
	// From is aligned down to Step (epoch based), To is exclusive.
	From, To time.Time
	Step     time.Duration
	Source   Source
	// Disk series come from raw data or the 1 h aggregate (there is no 1 min
	// disk aggregate) and may therefore use a larger step.
	DiskSource Source
	DiskStep   time.Duration
}

// Errors of PlanRange.
var (
	ErrInvalidRange = errors.New("invalid time range: from must be before to")
)

// PlanRange chooses step and source for a query over [from, to). Zero to means
// now, zero from means to minus one hour; step 0 chooses a step automatically so
// that about cfg.MaxPoints buckets are returned. The source is the coarsest
// table whose resolution still fits the step and whose retention covers from:
// raw for steps below one minute, the 1 minute aggregate below one hour,
// otherwise the 1 hour aggregate. The step is rounded up to a multiple of the
// source resolution.
func PlanRange(now, from, to time.Time, step time.Duration, cfg Config) (Plan, error) {
	if to.IsZero() {
		to = now
	}
	if from.IsZero() {
		from = to.Add(-defaultRange)
	}
	if !from.Before(to) {
		return Plan{}, ErrInvalidRange
	}
	// Nothing older than the longest retention exists.
	if oldest := now.Add(-cfg.Retention1h.Duration); from.Before(oldest) {
		from = oldest
		if !from.Before(to) {
			return Plan{}, ErrInvalidRange
		}
	}
	rng := to.Sub(from)

	switch {
	case step <= 0:
		step = autoStep(rng, cfg.MaxPoints)
	default:
		step = roundUp(step, time.Second)
		if minStep := ceilDiv(rng, time.Duration(cfg.MaxPoints*explicitPointsFactor)); step < minStep {
			step = roundUp(minStep, time.Second)
		}
	}

	age := now.Sub(from)
	src := Source1h
	switch {
	case step < time.Minute && age <= cfg.RetentionRaw.Duration:
		src = SourceRaw
	case step < time.Hour && age <= cfg.Retention1m.Duration:
		src = Source1m
	}
	step = roundUp(step, src.resolution())

	diskSrc, diskStep := SourceRaw, step
	if step >= time.Hour || age > cfg.RetentionRaw.Duration {
		diskSrc, diskStep = Source1h, roundUp(step, time.Hour)
	}

	return Plan{
		From:       alignDown(from, step),
		To:         to,
		Step:       step,
		Source:     src,
		DiskSource: diskSrc,
		DiskStep:   diskStep,
	}, nil
}

// autoStep returns the smallest nice step that yields at most maxPoints buckets.
func autoStep(rng time.Duration, maxPoints int) time.Duration {
	want := ceilDiv(rng, time.Duration(maxPoints))
	for _, s := range niceSteps {
		if s >= want {
			return s
		}
	}
	return roundUp(want, day)
}

func ceilDiv(a, b time.Duration) time.Duration {
	if b <= 0 {
		return a
	}
	q, r := a/b, a%b
	if r > 0 {
		return q + 1
	}
	return q
}

// roundUp rounds d up to a multiple of unit.
func roundUp(d, unit time.Duration) time.Duration {
	if d%unit == 0 {
		return d
	}
	return (d/unit + 1) * unit
}

// alignDown aligns t to a multiple of step since the Unix epoch, matching the
// buckets of date_bin(step, time, '1970-01-01') in the queries.
func alignDown(t time.Time, step time.Duration) time.Time {
	s := int64(step / time.Second)
	if s <= 1 {
		return t.Truncate(time.Second)
	}
	u := t.Unix()
	r := u % s
	if r < 0 {
		r += s
	}
	return time.Unix(u-r, 0).In(t.Location())
}
