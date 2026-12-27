package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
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
		{"instance id nul", func(c *Config) { c.InstanceID = "node\x001" }, "instance_id"},
		{"instance id invalid utf8", func(c *Config) { c.InstanceID = "node\xff1" }, "instance_id"},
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
		{"a\x00b\xffc", 100, "ab" + textutil.Replacement + "c"},
		{"äöü", 3, "ä…"},
		{"abcdef", 3, "abc…"},
		{"abcdef", 0, ""},
		{"abcdef", -5, ""},
	}
	for _, tt := range tests {
		got := truncateUTF8(sanitize(tt.in), tt.n)
		if got != tt.want {
			t.Errorf("sanitize+truncate(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
		}
		if !textutil.IsClean(got) {
			t.Errorf("sanitize+truncate(%q, %d) produced unclean string %q", tt.in, tt.n, got)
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

func TestBackoffOverflow(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RetryBackoffBase.Duration = math.MaxInt64 / 3
	cfg.RetryBackoffMax.Duration = math.MaxInt64
	e, err := New(nil, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if d := e.backoff(10); d <= 0 {
			t.Fatalf("backoff overflowed to %v", d)
		}
	}
}

func TestNewAutoInstanceIDClean(t *testing.T) {
	e, err := New(nil, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if id := e.InstanceID(); id == "" || len(id) > 128 || !textutil.IsClean(id) {
		t.Fatalf("unexpected instance id %q", id)
	}
}

func TestJSONNULAndMarshalResult(t *testing.T) {
	if containsJSONNUL([]byte(`{"msg":"ok"}`)) {
		t.Fatal("clean JSON falsely flagged")
	}
	if containsJSONNUL([]byte(`{"msg":"literal \\u0000"}`)) {
		t.Fatal("escaped backslash literal \\u0000 falsely flagged")
	}
	if !containsJSONNUL([]byte(`{"msg":"a\u0000b"}`)) {
		t.Fatal("NUL value not detected")
	}
	if !containsJSONNUL([]byte(`{"k\u0000":1}`)) {
		t.Fatal("NUL key not detected")
	}
	if !containsJSONNUL([]byte(`{"nested":[{"x":"\u0000"}]}`)) {
		t.Fatal("nested NUL not detected")
	}

	cleaned := cleanJSONNUL([]byte(`{"k\u0000":"a\u0000b","lit":"\\u0000","big":9007199254740993}`))
	want := `{"big":9007199254740993,"k":"ab","lit":"\\u0000"}`
	if string(cleaned) != want {
		t.Fatalf("cleanJSONNUL = %s, want %s", cleaned, want)
	}
	escapedOnly := []byte(`{"lit":"\\u0000"}`)
	if got := cleanJSONNUL(escapedOnly); string(got) != string(escapedOnly) {
		t.Fatalf("escaped literal changed: %s", got)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e, err := New(nil, DefaultConfig(), log)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.marshalResult(log, json.RawMessage(`{bad`)); got != nil {
		t.Fatalf("invalid RawMessage result = %q, want nil", got)
	}
	if got := e.marshalResult(log, map[string]string{"x": "a\x00b"}); string(got) != `{"x":"ab"}` {
		t.Fatalf("sanitized result = %s, want {\"x\":\"ab\"}", got)
	}
}

func TestEnqueueAndCancelQueuedRejectUnclean(t *testing.T) {
	e, err := New(nil, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Register("test.clean", func(context.Context, *Job) (any, error) { return nil, nil }, KindOptions{}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		payload any
		opts    EnqueueOptions
	}{
		{"dedupe nul", nil, EnqueueOptions{DedupeKey: "k\x00"}},
		{"target kind invalid utf8", nil, EnqueueOptions{TargetKind: "srv\xff"}},
		{"target id nul", nil, EnqueueOptions{TargetID: "id\x00"}},
		{"created by invalid utf8", nil, EnqueueOptions{CreatedBy: "bob\xff"}},
		{"payload nul", map[string]string{"x": "a\x00b"}, EnqueueOptions{}},
		{"raw payload nul", json.RawMessage(`{"x":"\u0000"}`), EnqueueOptions{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.Enqueue(context.Background(), nil, "test.clean", tc.payload, tc.opts); !errors.Is(err, ErrInvalidOptions) {
				t.Fatalf("Enqueue err = %v, want ErrInvalidOptions", err)
			}
		})
	}
	if _, err := e.CancelQueuedForTarget(context.Background(), nil, "srv\x00", "1", "alice", "gone"); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("CancelQueuedForTarget unclean targetKind err = %v, want ErrInvalidOptions", err)
	}
	if _, err := e.CancelQueuedForTarget(context.Background(), nil, "srv", "1\xff", "alice", "gone"); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("CancelQueuedForTarget unclean targetID err = %v, want ErrInvalidOptions", err)
	}
}

func TestRecoveryLoopAndHeartbeatCancel(t *testing.T) {
	e, err := New(nil, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// nil pool proves recoveryLoop returns immediately without querying.
	e.recoveryLoop(ctx)

	done := make(chan struct{})
	hbCtx, hbCancel := context.WithCancel(context.Background())
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		e.heartbeat(hbCtx, uuid.New(), func(error) {}, done)
	}()
	close(done)
	hbCancel()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not exit promptly after done closed")
	}
}

func TestHubConcurrent(t *testing.T) {
	h := newHub()
	id := uuid.New()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				ch, unsub := h.subscribe(id)
				h.publish(id)
				select {
				case <-ch:
				default:
				}
				unsub()
				unsub() // idempotent
			}
		}()
	}
	wg.Wait()
	if h.count(id) != 0 {
		t.Fatalf("subscriptions leaked: %d", h.count(id))
	}
}
