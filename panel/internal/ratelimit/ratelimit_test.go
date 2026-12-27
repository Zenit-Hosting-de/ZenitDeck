package ratelimit

import (
	"fmt"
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

func TestLimiterExhausted(t *testing.T) {
	l := New(time.Hour, 2)
	steps := []struct {
		allow         bool // call Allow before checking
		wantExhausted bool
	}{
		{false, false}, // unknown key: not exhausted, not tracked
		{true, false},
		{true, true},
		{false, true}, // checking does not consume or refill
	}
	for i, st := range steps {
		if st.allow {
			l.Allow("k")
		}
		if got := l.Exhausted("k"); got != st.wantExhausted {
			t.Fatalf("step %d: exhausted = %v", i, got)
		}
		if i == 0 && l.Len() != 0 {
			t.Fatal("Exhausted started tracking an unknown key")
		}
	}
}

func TestLimiterExhaustedNotEvictedByChurn(t *testing.T) {
	l := NewWithMax(time.Hour, 2, 2)
	l.Allow("attacker")
	l.Allow("attacker") // bucket now empty
	l.Allow("new0")     // [new0, attacker]
	for i := 1; i <= 50; i++ {
		if !l.Exhausted("attacker") {
			t.Fatalf("iteration %d: exhausted key was evicted under churn", i)
		}
		l.Allow(fmt.Sprintf("new%d", i))
	}
	if !l.Exhausted("attacker") {
		t.Fatal("exhausted key was evicted after churn")
	}
}

func TestLimiterExhaustedRefilledDoesNotDisplaceOrPin(t *testing.T) {
	now := time.Now()
	l := NewWithMax(time.Minute, 1, 2)
	l.now = func() time.Time { return now }
	l.Allow("benign")
	now = now.Add(2 * time.Minute) // benign bucket refilled
	l.Allow("attacker")            // [attacker, benign], attacker empty
	if l.Exhausted("benign") {
		t.Fatal("refilled key reported exhausted")
	}
	l.Allow("new") // must evict benign, not attacker
	if !l.Exhausted("attacker") {
		t.Fatal("refilled key displaced exhausted attacker")
	}

	// Refilled key checked via Exhausted must still be collected by idle GC.
	now = now.Add(idleTTL + gcEvery + time.Second)
	if l.Exhausted("new") {
		t.Fatal("refilled key reported exhausted")
	}
	l.Allow("trigger-gc")
	if l.Len() != 1 {
		t.Fatalf("refilled idle keys not collected: len=%d, want 1", l.Len())
	}
}

func TestClientKey(t *testing.T) {
	tests := []struct {
		ip   string
		want string
	}{
		{"10.0.0.1", "10.0.0.1"},
		{"::ffff:10.0.0.1", "10.0.0.1"},
		{"2001:db8::1", "2001:db8::/64"},
		{"2001:db8::ffff", "2001:db8::/64"},
		{"2001:db8:0:0:ffff:ffff:ffff:ffff", "2001:db8::/64"},
		{"2001:db8:0:1::1", "2001:db8:0:1::/64"},
		{"fe80::1%eth0", "fe80::/64"},
		{"::1", "::/64"},
		{"not-an-ip", "not-an-ip"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			if got := ClientKey(tt.ip); got != tt.want {
				t.Fatalf("ClientKey(%q) = %q, want %q", tt.ip, got, tt.want)
			}
		})
	}
}

// TestClientKeyBuckets checks that addresses of one IPv6 /64 share a bucket
// and addresses of other networks do not.
func TestClientKeyBuckets(t *testing.T) {
	tests := []struct {
		name        string
		first, then string
		sameBucket  bool
	}{
		{"same /64", "2001:db8::1", "2001:db8::ffff", true},
		{"other /64", "2001:db8::1", "2001:db8:0:1::1", false},
		{"mapped and plain IPv4", "::ffff:10.0.0.1", "10.0.0.1", true},
		{"other IPv4", "10.0.0.1", "10.0.0.2", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := New(time.Hour, 1)
			if !l.Allow(ClientKey(tt.first)) {
				t.Fatal("first event denied")
			}
			if got := l.Allow(ClientKey(tt.then)); got == tt.sameBucket {
				t.Fatalf("second event allowed=%v, want shared bucket=%v", got, tt.sameBucket)
			}
		})
	}
}

func TestLimiterBounded(t *testing.T) {
	tests := []struct {
		name    string
		maxKeys int
		keys    int
	}{
		{"below limit", 10, 5},
		{"at limit", 10, 10},
		{"far above limit", 10, 10000},
		{"single key", 1, 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := NewWithMax(time.Hour, 1, tt.maxKeys)
			for i := 0; i < tt.keys; i++ {
				l.Allow(fmt.Sprintf("k%d", i))
				if l.Len() > tt.maxKeys {
					t.Fatalf("limiter grew to %d keys (max %d)", l.Len(), tt.maxKeys)
				}
			}
			if want := min(tt.keys, tt.maxKeys); l.Len() != want {
				t.Fatalf("len %d, want %d", l.Len(), want)
			}
		})
	}
}

// TestLimiterEvictsLeastRecentlySeen keeps a frequently seen key while
// other keys are evicted.
func TestLimiterEvictsLeastRecentlySeen(t *testing.T) {
	l := NewWithMax(time.Hour, 1, 2)
	l.Allow("hot")   // bucket of "hot" is now empty
	l.Allow("cold1") // [cold1 hot]
	l.Allow("hot")   // [hot cold1], denied
	l.Allow("cold2") // evicts cold1: [cold2 hot]
	if l.Allow("hot") {
		t.Fatal("hot key was evicted (its bucket was reset)")
	}
	if !l.Allow("cold1") {
		t.Fatal("evicted key did not start with a full bucket")
	}
}

func TestLimiterIdleGC(t *testing.T) {
	now := time.Now()
	l := NewWithMax(time.Hour, 1, 100)
	l.now = func() time.Time { return now }
	l.Allow("old")
	now = now.Add(idleTTL + gcEvery + time.Second)
	l.Allow("new")
	if l.Len() != 2 {
		t.Fatalf("idle but still limited key collected: %d keys", l.Len())
	}
	if l.Allow("old") {
		t.Fatal("idle key got a fresh bucket before its refill time")
	}
	// Once the bucket of "old" has refilled it is collected.
	now = now.Add(2 * time.Hour)
	l.Allow("new2")
	if l.Len() != 1 {
		t.Fatalf("refilled idle keys not collected: %d keys", l.Len())
	}
}

func TestLimiterIdleGCRefilled(t *testing.T) {
	now := time.Now()
	l := NewWithMax(time.Second, 3, 100)
	l.now = func() time.Time { return now }
	l.Allow("old")
	now = now.Add(idleTTL + gcEvery + time.Second)
	l.Allow("new")
	if l.Len() != 1 {
		t.Fatalf("idle refilled key not collected: %d keys", l.Len())
	}
}
