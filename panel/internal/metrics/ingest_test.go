package metrics

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// noDB fails every transaction: the tests below only cover the checks that
// happen before anything is written.
type noDB struct{}

var errNoDB = errors.New("no database in this test")

func (noDB) Begin(context.Context) (pgx.Tx, error) { return nil, errNoDB }

func TestIngestLimits(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	samples := func(offsets ...time.Duration) *agentv1.MetricsBatch {
		b := &agentv1.MetricsBatch{}
		for _, o := range offsets {
			b.Samples = append(b.Samples, goodSample(now.Add(-time.Minute+o)))
		}
		return b
	}
	// goodSample has 2 disks and 2 interfaces: 5 rows per sample.
	type call struct {
		batch        *agentv1.MetricsBatch
		wantErr      error
		wantAccepted int
		wantRejected int
	}
	tests := []struct {
		name  string
		mod   func(*Config)
		calls []call
	}{
		{"samples closer than the spacing are dropped", nil, []call{
			{samples(0, 500*time.Millisecond, 0, 10*time.Second, 10*time.Second+999*time.Millisecond, 11*time.Second), errNoDB, 3, 3},
		}},
		{"spacing 0 drops only exact duplicates", func(c *Config) { c.MinSampleSpacing = Duration{} }, []call{
			{samples(0, time.Millisecond, time.Millisecond), errNoDB, 2, 1},
		}},
		{"batch over the byte limit rejected", func(c *Config) { c.MaxBatchBytes = 1024 }, []call{
			{samples(0, 10*time.Second, 20*time.Second, 30*time.Second, 40*time.Second, 50*time.Second), ErrBatchTooLarge, 0, 0},
		}},
		{"row budget exhausted", func(c *Config) { c.IngestBurstRows = 20; c.IngestRowsPerMinute = 1 }, []call{
			{samples(0, 10*time.Second, 20*time.Second), errNoDB, 3, 0}, // 15 rows
			{samples(30 * time.Second), errNoDB, 1, 0},                  // 20 rows
			{samples(40 * time.Second), ErrRateLimited, 0, 1},
		}},
		{"budget is per server", func(c *Config) { c.IngestBurstRows = 5; c.IngestRowsPerMinute = 1 }, []call{
			{samples(0), errNoDB, 1, 0},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.mod != nil {
				tt.mod(&cfg)
			}
			in := NewIngester(noDB{}, nil, cfg, quietLogger())
			in.now = func() time.Time { return now }
			id := uuid.New()
			for i, c := range tt.calls {
				res, err := in.Ingest(context.Background(), id, c.batch)
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("call %d: err = %v, want %v", i, err, c.wantErr)
				}
				if res.Accepted != c.wantAccepted || res.Rejected != c.wantRejected {
					t.Fatalf("call %d: result %+v, want accepted %d rejected %d", i, res, c.wantAccepted, c.wantRejected)
				}
			}
			// Another server has its own budget.
			if _, err := in.Ingest(context.Background(), uuid.New(), samples(0)); errors.Is(err, ErrRateLimited) {
				t.Fatal("other server rate limited")
			}
		})
	}
}

func TestConfigValidateIngestBudget(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr string
	}{
		{"defaults", func(*Config) {}, ""},
		{"burst below one full batch", func(c *Config) { c.IngestBurstRows = 1000 }, "ingest_burst_rows"},
		{"no sustained rate", func(c *Config) { c.IngestRowsPerMinute = 0 }, "ingest_rows_per_minute"},
		{"batch bytes above gateway limit", func(c *Config) { c.MaxBatchBytes = 9 << 20 }, "max_batch_bytes"},
		{"negative spacing", func(c *Config) { c.MinSampleSpacing = Duration{-time.Second} }, "min_sample_spacing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mod(&c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// recordHandler collects log records for assertions.
type recordHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r)
	h.mu.Unlock()
	return nil
}
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordHandler) matching(msg string) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]any
	for _, r := range h.records {
		if r.Message != msg {
			continue
		}
		attrs := map[string]any{}
		r.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.Any(); return true })
		out = append(out, attrs)
	}
	return out
}

// TestIngestRejectedLogThrottle checks that rejected samples are logged at
// most once per server and metrics.rejected_log_interval, with the counts of
// what was suppressed in between.
func TestIngestRejectedLogThrottle(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	// Two samples at the same time: one is rejected as too close.
	bad := func(now time.Time) *agentv1.MetricsBatch {
		return &agentv1.MetricsBatch{Samples: []*agentv1.MetricSample{goodSample(now.Add(-time.Minute)), goodSample(now.Add(-time.Minute))}}
	}
	tests := []struct {
		name string
		// offsets of the bad batches from t0
		batches   []time.Duration
		wantLogs  int
		wantLast  map[string]int64 // suppressed_batches, rejected_total of the last record
		otherSrv  bool
		wantOther int
	}{
		{"single batch", []time.Duration{0}, 1, map[string]int64{"suppressed_batches": 0, "rejected_total": 1}, false, 0},
		{"many batches inside the window", []time.Duration{0, time.Second, 10 * time.Second, 59 * time.Second}, 1,
			map[string]int64{"suppressed_batches": 0, "rejected_total": 1}, false, 0},
		{"new record after the window carries the suppressed counts", []time.Duration{0, time.Second, 2 * time.Second, time.Minute}, 2,
			map[string]int64{"suppressed_batches": 2, "rejected_total": 3}, false, 0},
		{"other servers have their own window", []time.Duration{0, time.Second}, 1,
			map[string]int64{"suppressed_batches": 0, "rejected_total": 1}, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordHandler{}
			in := NewIngester(noDB{}, nil, DefaultConfig(), slog.New(rec))
			id := uuid.New()
			for _, off := range tt.batches {
				now := t0.Add(off)
				in.now = func() time.Time { return now }
				if _, err := in.Ingest(context.Background(), id, bad(now)); !errors.Is(err, errNoDB) {
					t.Fatalf("ingest: %v", err)
				}
			}
			if tt.otherSrv {
				in.now = func() time.Time { return t0 }
				if _, err := in.Ingest(context.Background(), uuid.New(), bad(t0)); !errors.Is(err, errNoDB) {
					t.Fatalf("ingest: %v", err)
				}
			}
			logs := rec.matching("metrics samples rejected")
			if len(logs) != tt.wantLogs+tt.wantOther {
				t.Fatalf("%d records, want %d: %v", len(logs), tt.wantLogs+tt.wantOther, logs)
			}
			last := logs[tt.wantLogs-1]
			for k, want := range tt.wantLast {
				if got := last[k]; got != want {
					t.Errorf("%s = %v (%T), want %d", k, got, got, want)
				}
			}
		})
	}
}
