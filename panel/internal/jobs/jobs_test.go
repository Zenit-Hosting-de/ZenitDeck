package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"defaults", func(*Config) {}, ""},
		{"concurrency zero", func(c *Config) { c.Concurrency = 0 }, "jobs.concurrency"},
		{"concurrency too high", func(c *Config) { c.Concurrency = 1000 }, "jobs.concurrency"},
		{"poll interval", func(c *Config) { c.PollInterval.Duration = time.Millisecond }, "jobs.poll_interval"},
		{"lease", func(c *Config) { c.LeaseDuration.Duration = 0 }, "jobs.lease_duration"},
		{"recovery", func(c *Config) { c.RecoveryInterval.Duration = 0 }, "jobs.recovery_interval"},
		{"retention", func(c *Config) { c.Retention.Duration = time.Minute }, "jobs.retention"},
		{"backoff order", func(c *Config) { c.RetryBackoffMax.Duration = time.Second; c.RetryBackoffBase.Duration = time.Minute }, "retry_backoff_base"},
		{"attempts", func(c *Config) { c.DefaultMaxAttempts = 0 }, "default_max_attempts"},
		{"events", func(c *Config) { c.MaxEventsPerJob = 1 }, "max_events_per_job"},
		{"message length", func(c *Config) { c.MaxMessageLength = 10 }, "max_message_length"},
		{"payload", func(c *Config) { c.MaxPayloadBytes = 10 }, "max_payload_bytes"},
		{"watch poll", func(c *Config) { c.WatchPollInterval.Duration = 0 }, "watch_poll_interval"},
		{"grace", func(c *Config) { c.ShutdownGrace.Duration = -1 }, "shutdown_grace"},
		{"channel injection", func(c *Config) { c.NotifyChannel = `jobs"; DROP TABLE jobs; --` }, "notify_channel"},
		{"metrics query timeout too short", func(c *Config) { c.MetricsQueryTimeout.Duration = time.Millisecond }, "metrics_query_timeout"},
		{"metrics query timeout too long", func(c *Config) { c.MetricsQueryTimeout.Duration = time.Hour }, "metrics_query_timeout"},
		{"channel upper", func(c *Config) { c.NotifyChannel = "Jobs" }, "notify_channel"},
		{"instance id", func(c *Config) { c.InstanceID = strings.Repeat("x", 200) }, "instance_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mutate(&c)
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestConfigJSON(t *testing.T) {
	c := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"concurrency": 8, "lease_duration": "2m"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.Concurrency != 8 || c.LeaseDuration.Duration != 2*time.Minute || c.PollInterval.Duration != 10*time.Second {
		t.Fatalf("unexpected config %+v", c)
	}
	if err := json.Unmarshal([]byte(`{"lease_duration": 5}`), &c); err == nil {
		t.Fatal("numeric duration accepted")
	}
	b, _ := json.Marshal(c)
	if !strings.Contains(string(b), `"lease_duration":"2m0s"`) {
		t.Fatalf("marshal: %s", b)
	}
}

func TestRetryable(t *testing.T) {
	base := errors.New("boom")
	tests := []struct {
		name      string
		err       error
		retryable bool
		after     time.Duration
	}{
		{"plain", base, false, 0},
		{"nil", Retryable(nil), false, 0},
		{"retryable", Retryable(base), true, 0},
		{"wrapped retryable", fmt.Errorf("ctx: %w", Retryable(base)), true, 0},
		{"after", RetryAfter(base, time.Minute), true, time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			after, ok := IsRetryable(tt.err)
			if ok != tt.retryable || after != tt.after {
				t.Fatalf("IsRetryable = %v, %v; want %v, %v", after, ok, tt.after, tt.retryable)
			}
			if tt.retryable && !errors.Is(tt.err, base) {
				t.Fatal("cause not unwrapped")
			}
		})
	}
}

func TestBackoff(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RetryBackoffBase.Duration = time.Second
	cfg.RetryBackoffMax.Duration = 10 * time.Second
	e, err := New(nil, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		attempt int
		nominal time.Duration
	}{
		{1, time.Second}, {2, 2 * time.Second}, {3, 4 * time.Second}, {4, 8 * time.Second}, {5, 10 * time.Second}, {50, 10 * time.Second},
	}
	for _, tt := range tests {
		for range 20 {
			d := e.backoff(tt.attempt)
			lo, hi := time.Duration(float64(tt.nominal)*0.8), time.Duration(float64(tt.nominal)*1.2)
			if d < lo || d > hi {
				t.Fatalf("attempt %d: backoff %s outside [%s, %s]", tt.attempt, d, lo, hi)
			}
		}
	}
}

func TestRegister(t *testing.T) {
	e, err := New(nil, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h := func(_ context.Context, _ *Job) (any, error) { return nil, nil }
	tests := []struct {
		name string
		kind string
		h    HandlerFunc
		o    KindOptions
		ok   bool
	}{
		{"valid", "updates.refresh", h, KindOptions{}, true},
		{"duplicate", "updates.refresh", h, KindOptions{}, false},
		{"upper case", "Updates", h, KindOptions{}, false},
		{"empty", "", h, KindOptions{}, false},
		{"space", "a b", h, KindOptions{}, false},
		{"nil handler", "x", nil, KindOptions{}, false},
		{"bad policy", "y", h, KindOptions{OnLeaseExpiry: "maybe"}, false},
		{"bad attempts", "z", h, KindOptions{MaxAttempts: 101}, false},
		{"fail policy", "updates.install", h, KindOptions{OnLeaseExpiry: LeaseFail, MaxAttempts: 1}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := e.Register(tt.kind, tt.h, tt.o)
			if (err == nil) != tt.ok {
				t.Fatalf("Register(%q) = %v, want ok=%v", tt.kind, err, tt.ok)
			}
		})
	}
}

func TestSanitizeTruncate(t *testing.T) {
	tests := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"a\x1b[31mred\x1b[0m", 100, "a[31mred[0m"},
		{"tab\there\r\n", 100, "tab here"},
		{"äöü", 3, "ä…"},
		{"abcdef", 3, "abc…"},
	}
	for _, tt := range tests {
		if got := truncateUTF8(sanitize(tt.in), tt.n); got != tt.want {
			t.Errorf("sanitize+truncate(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
		}
	}
}

func TestHub(t *testing.T) {
	h := newHub()
	id := uuid.New()
	a, unsubA := h.subscribe(id)
	b, unsubB := h.subscribe(id)
	h.publish(id)
	h.publish(id) // coalesced
	for _, ch := range []<-chan struct{}{a, b} {
		select {
		case <-ch:
		default:
			t.Fatal("no signal")
		}
		select {
		case <-ch:
			t.Fatal("signals not coalesced")
		default:
		}
	}
	unsubA()
	unsubB()
	if h.count(id) != 0 {
		t.Fatal("subscription leaked")
	}
	h.publish(uuid.New()) // no subscribers: no panic
}

func TestStateFinal(t *testing.T) {
	for s, want := range map[State]bool{StateQueued: false, StateRunning: false, StateSucceeded: true, StateFailed: true, StateCanceled: true} {
		if s.Final() != want {
			t.Errorf("%s.Final() = %v", s, !want)
		}
	}
}
