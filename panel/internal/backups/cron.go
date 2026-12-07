package backups

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed five field cron expression ("minute hour
// day-of-month month day-of-week"). Supported per field: "*", numbers,
// ranges "a-b", lists "a,b", steps "*/n" and "a-b/n"; names (MON, JAN) and
// macros "@hourly", "@daily", "@weekly", "@monthly". Day of week 0 and 7 are
// Sunday. As in classic cron, when both day-of-month and day-of-week are
// restricted, a day matches if either matches.
type Schedule struct {
	minute, hour, dom, month, dow uint64
	domStar, dowStar              bool
	expr                          string
}

var cronMacros = map[string]string{
	"@hourly":   "0 * * * *",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@weekly":   "0 0 * * 0",
	"@monthly":  "0 0 1 * *",
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
}

var monthNames = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
var dowNames = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}

// ParseSchedule parses a cron expression.
func ParseSchedule(expr string) (Schedule, error) {
	e := strings.TrimSpace(expr)
	if len(e) > 128 {
		return Schedule{}, errors.New("cron expression too long")
	}
	if m, ok := cronMacros[strings.ToLower(e)]; ok {
		e = m
	}
	f := strings.Fields(e)
	if len(f) != 5 {
		return Schedule{}, fmt.Errorf("cron expression %q must have 5 fields (minute hour day-of-month month day-of-week)", expr)
	}
	var s Schedule
	var err error
	if s.minute, err = parseField(f[0], 0, 59, nil); err != nil {
		return Schedule{}, fmt.Errorf("minute: %w", err)
	}
	if s.hour, err = parseField(f[1], 0, 23, nil); err != nil {
		return Schedule{}, fmt.Errorf("hour: %w", err)
	}
	if s.dom, err = parseField(f[2], 1, 31, nil); err != nil {
		return Schedule{}, fmt.Errorf("day of month: %w", err)
	}
	if s.month, err = parseField(f[3], 1, 12, monthNames); err != nil {
		return Schedule{}, fmt.Errorf("month: %w", err)
	}
	if s.dow, err = parseField(f[4], 0, 7, dowNames); err != nil {
		return Schedule{}, fmt.Errorf("day of week: %w", err)
	}
	if s.dow&(1<<7) != 0 {
		s.dow |= 1
		s.dow &^= 1 << 7
	}
	s.domStar = f[2] == "*" || f[2] == "?"
	s.dowStar = f[4] == "*" || f[4] == "?"
	s.expr = expr
	return s, nil
}

func parseValue(s string, names map[string]int) (int, error) {
	if v, ok := names[strings.ToLower(s)]; ok {
		return v, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", s)
	}
	return n, nil
}

func parseField(f string, lo, hi int, names map[string]int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(f, ",") {
		if part == "" {
			return 0, errors.New("empty list element")
		}
		rng, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n < 1 || n > hi {
				return 0, fmt.Errorf("invalid step %q", stepStr)
			}
			step = n
		}
		a, b := lo, hi
		switch {
		case rng == "*" || rng == "?":
		case strings.Contains(rng, "-"):
			x, y, _ := strings.Cut(rng, "-")
			var err error
			if a, err = parseValue(x, names); err != nil {
				return 0, err
			}
			if b, err = parseValue(y, names); err != nil {
				return 0, err
			}
		default:
			v, err := parseValue(rng, names)
			if err != nil {
				return 0, err
			}
			a = v
			b = v
			if hasStep {
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return 0, fmt.Errorf("value out of range %d-%d in %q", lo, hi, part)
		}
		for v := a; v <= b; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, nil
}

func (s Schedule) dayMatches(t time.Time) bool {
	dom := s.dom&(1<<uint(t.Day())) != 0
	dow := s.dow&(1<<uint(t.Weekday())) != 0
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dow
	case s.dowStar:
		return dom
	}
	return dom || dow
}

// Next returns the first activation strictly after t, in loc. It returns the
// zero time if there is none within five years (e.g. "0 0 30 2 *").
func (s Schedule) Next(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if s.month&(1<<uint(t.Month())) == 0 {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if s.hour&(1<<uint(t.Hour())) == 0 {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			// DST gaps: time.Date normalizes; continue checking.
			continue
		}
		if s.minute&(1<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

// MinInterval returns the smallest gap between two activations within the
// next two weeks after from (used to reject too frequent schedules).
func (s Schedule) MinInterval(from time.Time, loc *time.Location) time.Duration {
	prev := s.Next(from, loc)
	if prev.IsZero() {
		return 0
	}
	shortest := time.Duration(1<<63 - 1)
	end := from.Add(14 * 24 * time.Hour)
	for i := 0; i < 5000; i++ {
		n := s.Next(prev, loc)
		if n.IsZero() || n.After(end) {
			break
		}
		if d := n.Sub(prev); d < shortest {
			shortest = d
		}
		prev = n
	}
	return shortest
}

// String returns the source expression.
func (s Schedule) String() string { return s.expr }
