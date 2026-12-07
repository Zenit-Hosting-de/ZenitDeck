package terminal

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakePurger hands out deletions from a fixed pool of expired sessions.
type fakePurger struct {
	expired int64
	failAt  int // call number (1-based) that fails; 0 never
	calls   int
	limits  []int
	cutoffs []time.Time
}

func (f *fakePurger) DeleteEndedSessions(_ context.Context, before time.Time, limit int) (int64, error) {
	f.calls++
	f.limits = append(f.limits, limit)
	f.cutoffs = append(f.cutoffs, before)
	if f.calls == f.failAt {
		return 0, errors.New("db down")
	}
	n := min(f.expired, int64(limit))
	f.expired -= n
	return n, nil
}

func TestCleanupRecordings(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		retention time.Duration
		batch     int
		expired   int64
		failAt    int
		wantN     int64
		wantCalls int
		wantErr   bool
		wantAudit bool
	}{
		{name: "retention off", retention: 0, batch: 10, expired: 50, wantN: 0, wantCalls: 0},
		{name: "nothing expired", retention: 24 * time.Hour, batch: 10, expired: 0, wantN: 0, wantCalls: 1},
		{name: "single partial batch", retention: 24 * time.Hour, batch: 10, expired: 7, wantN: 7, wantCalls: 1, wantAudit: true},
		{name: "several batches", retention: 24 * time.Hour, batch: 10, expired: 25, wantN: 25, wantCalls: 3, wantAudit: true},
		{name: "exact multiple needs an empty last batch", retention: 24 * time.Hour, batch: 10, expired: 20, wantN: 20, wantCalls: 3, wantAudit: true},
		{name: "error after progress still audits", retention: 24 * time.Hour, batch: 10, expired: 25, failAt: 2, wantN: 10, wantCalls: 2, wantErr: true, wantAudit: true},
		{name: "error at once", retention: 24 * time.Hour, batch: 10, expired: 25, failAt: 1, wantN: 0, wantCalls: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.RecordingRetention = Duration{Duration: tt.retention}
			cfg.CleanupBatchSize = tt.batch
			p := &fakePurger{expired: tt.expired, failAt: tt.failAt}
			a := &memAudit{}
			n, err := CleanupRecordings(context.Background(), RetentionOptions{Config: cfg, Store: p, Audit: a, Now: func() time.Time { return now }})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if n != tt.wantN || p.calls != tt.wantCalls {
				t.Fatalf("deleted %d in %d calls, want %d in %d", n, p.calls, tt.wantN, tt.wantCalls)
			}
			for i := range p.calls {
				if p.limits[i] != tt.batch || !p.cutoffs[i].Equal(now.Add(-tt.retention)) {
					t.Fatalf("call %d: limit %d cutoff %v", i, p.limits[i], p.cutoffs[i])
				}
			}
			entries := a.find("terminal.recordings.cleanup")
			if tt.wantAudit != (len(entries) == 1) || len(entries) > 1 {
				t.Fatalf("audit entries = %+v", entries)
			}
			if tt.wantAudit && entries[0].Details["deleted"] != tt.wantN {
				t.Fatalf("audit details = %+v", entries[0].Details)
			}
		})
	}
}

func TestRunRecordingCleanupDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RecordingRetention = Duration{}
	p := &fakePurger{expired: 5}
	done := make(chan struct{})
	go func() {
		RunRecordingCleanup(context.Background(), RetentionOptions{Config: cfg, Store: p})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup loop did not return with retention off")
	}
	if p.calls != 0 {
		t.Fatalf("calls = %d", p.calls)
	}
}

// signalPurger reports each call on a channel.
type signalPurger struct{ called chan struct{} }

func (s signalPurger) DeleteEndedSessions(context.Context, time.Time, int) (int64, error) {
	select {
	case s.called <- struct{}{}:
	default:
	}
	return 0, nil
}

func TestRunRecordingCleanupStops(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CleanupInterval = Duration{Duration: time.Hour}
	p := signalPurger{called: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunRecordingCleanup(ctx, RetentionOptions{Config: cfg, Store: p})
		close(done)
	}()
	// The first run happens at once, not after an interval.
	select {
	case <-p.called:
	case <-time.After(5 * time.Second):
		t.Fatal("first cleanup did not run")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
}
