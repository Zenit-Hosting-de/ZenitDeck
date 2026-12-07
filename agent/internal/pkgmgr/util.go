package pkgmgr

import (
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// TailBuffer keeps the last Max bytes of the lines written to it.
type TailBuffer struct {
	Max   int
	mu    sync.Mutex
	b     []byte
	trunc bool
}

// Line appends one line.
func (t *TailBuffer) Line(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	limit := t.Max
	if limit <= 0 {
		limit = MaxLogTail
	}
	t.b = append(t.b, s...)
	t.b = append(t.b, '\n')
	if len(t.b) > limit {
		cut := len(t.b) - limit
		// Keep whole lines where possible.
		if i := strings.IndexByte(string(t.b[cut:]), '\n'); i >= 0 && i < len(t.b)-cut-1 {
			cut += i + 1
		}
		t.b = append([]byte(nil), t.b[cut:]...)
		t.trunc = true
	}
}

// String returns the tail.
func (t *TailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// LineBatcher rate limits output lines: lines are collected and emitted
// joined by "\n" at most once per interval (and at most maxBytes per
// message; excess lines of an interval are summarized). Close flushes.
type LineBatcher struct {
	mu       sync.Mutex
	emit     func(string)
	interval time.Duration
	maxBytes int
	buf      []string
	size     int
	dropped  int
	timer    *time.Timer
	last     time.Time
	closed   bool
	now      func() time.Time
}

// NewLineBatcher returns a batcher calling emit (serialized).
func NewLineBatcher(interval time.Duration, maxBytes int, emit func(string)) *LineBatcher {
	if maxBytes <= 0 {
		maxBytes = 8 << 10
	}
	return &LineBatcher{emit: emit, interval: interval, maxBytes: maxBytes, now: time.Now}
}

// Add queues a line.
func (b *LineBatcher) Add(line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if b.size+len(line)+1 > b.maxBytes {
		b.dropped++
	} else {
		b.buf = append(b.buf, line)
		b.size += len(line) + 1
	}
	if wait := b.interval - b.now().Sub(b.last); wait <= 0 {
		b.flushLocked()
	} else if b.timer == nil {
		b.timer = time.AfterFunc(wait, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.timer = nil
			if !b.closed {
				b.flushLocked()
			}
		})
	}
}

// Close flushes pending lines and stops the batcher.
func (b *LineBatcher) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	b.flushLocked()
	b.closed = true
}

func (b *LineBatcher) flushLocked() {
	if len(b.buf) == 0 && b.dropped == 0 {
		return
	}
	msg := strings.Join(b.buf, "\n")
	if b.dropped > 0 {
		if msg != "" {
			msg += "\n"
		}
		msg += "[" + itoa(b.dropped) + " lines omitted]"
	}
	b.buf, b.size, b.dropped = b.buf[:0], 0, 0
	b.last = b.now()
	b.emit(msg)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for n > 0 {
		d = append([]byte{byte('0' + n%10)}, d...)
		n /= 10
	}
	return string(d)
}

// CompareVersions compares two version strings with the rpmvercmp
// algorithm (alternating numeric and alphabetic segments, numeric segments
// compare numerically and win over alphabetic ones, '~' sorts before
// everything). An "epoch:" prefix is compared first. It is good enough to
// order kernel releases and to compare pacman/rpm versions.
func CompareVersions(a, b string) int {
	ea, ra := splitEpoch(a)
	eb, rb := splitEpoch(b)
	if c := segCompare(ea, eb); c != 0 {
		return c
	}
	return segCompare(ra, rb)
}

func splitEpoch(v string) (string, string) {
	if i := strings.IndexByte(v, ':'); i > 0 && isDigits(v[:i]) {
		return v[:i], v[i+1:]
	}
	return "0", v
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

func segCompare(a, b string) int {
	for {
		// Skip separators, handle tilde.
		for a != "" && !isAlnum(a[0]) && a[0] != '~' {
			a = a[1:]
		}
		for b != "" && !isAlnum(b[0]) && b[0] != '~' {
			b = b[1:]
		}
		if strings.HasPrefix(a, "~") || strings.HasPrefix(b, "~") {
			if !strings.HasPrefix(a, "~") {
				return 1
			}
			if !strings.HasPrefix(b, "~") {
				return -1
			}
			a, b = a[1:], b[1:]
			continue
		}
		if a == "" || b == "" {
			switch {
			case a == "" && b == "":
				return 0
			case a == "":
				return -1
			default:
				return 1
			}
		}
		numeric := a[0] >= '0' && a[0] <= '9'
		sa, ra := takeSeg(a, numeric)
		sb, rb := takeSeg(b, numeric)
		if sb == "" {
			// Different segment types: numeric is newer.
			if numeric {
				return 1
			}
			return -1
		}
		if numeric {
			sa = strings.TrimLeft(sa, "0")
			sb = strings.TrimLeft(sb, "0")
			if len(sa) != len(sb) {
				if len(sa) > len(sb) {
					return 1
				}
				return -1
			}
		}
		if c := strings.Compare(sa, sb); c != 0 {
			return c
		}
		a, b = ra, rb
	}
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func takeSeg(s string, numeric bool) (string, string) {
	i := 0
	for i < len(s) {
		c := s[i]
		d := c >= '0' && c <= '9'
		if numeric != d || !isAlnum(c) {
			break
		}
		i++
	}
	return s[:i], s[i:]
}

// severityRank orders severities of the different distributions.
func severityRank(s string) int {
	switch strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), " risk")) {
	case "critical":
		return 5
	case "important", "high":
		return 4
	case "moderate", "medium":
		return 3
	case "low":
		return 2
	case "none", "unknown", "":
		return 0
	}
	return 1
}

// maxSeverity returns the more severe of a and b.
func maxSeverity(a, b string) string {
	if severityRank(b) > severityRank(a) {
		return b
	}
	return a
}

// sortUpgrades sorts by name, then arch.
func sortUpgrades(u []Upgrade) {
	sort.Slice(u, func(i, j int) bool {
		if u[i].Name != u[j].Name {
			return u[i].Name < u[j].Name
		}
		return u[i].Arch < u[j].Arch
	})
}

func filterSecurity(u []Upgrade) []Upgrade {
	out := u[:0:0]
	for _, x := range u {
		if x.Security {
			out = append(out, x)
		}
	}
	return out
}

// lines splits output into trimmed, non-empty lines.
func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimRightFunc(l, unicode.IsSpace); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// lastLine returns the last non-empty line of s (for error messages).
func lastLine(s string) string {
	l := lines(s)
	if len(l) == 0 {
		return ""
	}
	out := strings.TrimSpace(l[len(l)-1])
	if len(out) > 300 {
		out = out[:300]
	}
	return out
}
