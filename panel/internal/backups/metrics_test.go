package backups

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

func TestMetricsRegisteredAndPreinitialised(t *testing.T) {
	m := NewMetrics()
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.Collectors()...)

	// Every fixed label combination exists before anything happened.
	if n := testutil.CollectAndCount(m.runsFinished); n != len(runKinds)*len(runStatuses) {
		t.Fatalf("runs_finished series = %d", n)
	}
	if n := testutil.CollectAndCount(m.ticks); n != 2 {
		t.Fatalf("ticks series = %d", n)
	}
	if n := testutil.CollectAndCount(m.scheduledSkipped); n != 2 {
		t.Fatalf("skipped series = %d", n)
	}

	now := time.Unix(1_800_000_000, 0)
	m.tick(nil, now)
	m.tick(errors.New("db down"), now.Add(time.Minute))
	m.runFinished(RunBackup, StatusSucceeded)
	m.runFinished(RunRestoreTest, StatusFailed)
	m.skipped(RunBackup)
	m.jobError(RunBackup)

	tests := []struct {
		name string
		c    prometheus.Collector
		want float64
	}{
		{"tick ok", m.ticks.WithLabelValues(TickOK), 1},
		{"tick error", m.ticks.WithLabelValues(TickError), 1},
		{"last success (not moved by the failed tick)", m.lastSuccess, float64(now.Unix())},
		{"backup succeeded", m.runsFinished.WithLabelValues(RunBackup, StatusSucceeded), 1},
		{"backup failed", m.runsFinished.WithLabelValues(RunBackup, StatusFailed), 0},
		{"restore test failed", m.runsFinished.WithLabelValues(RunRestoreTest, StatusFailed), 1},
		{"skipped backup", m.scheduledSkipped.WithLabelValues(RunBackup), 1},
		{"skipped restore test", m.scheduledSkipped.WithLabelValues(RunRestoreTest), 0},
		{"job error", m.jobErrors.WithLabelValues(RunBackup), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if v := testutil.ToFloat64(tt.c); v != tt.want {
				t.Fatalf("value = %v, want %v", v, tt.want)
			}
		})
	}
	const want = `
# HELP zenitdeck_backup_scheduler_ticks_total Backup scheduler ticks by result (ok, error).
# TYPE zenitdeck_backup_scheduler_ticks_total counter
zenitdeck_backup_scheduler_ticks_total{result="error"} 1
zenitdeck_backup_scheduler_ticks_total{result="ok"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "zenitdeck_backup_scheduler_ticks_total"); err != nil {
		t.Fatal(err)
	}

	// A nil *Metrics records nothing and does not panic.
	var none *Metrics
	none.tick(nil, now)
	none.runFinished(RunBackup, StatusFailed)
	none.skipped(RunBackup)
	none.jobError(RunBackup)
}

func TestJobOverdue(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		schedule string
		tz       string
		last     time.Time
		factor   float64
		want     bool
	}{
		{"daily, backed up this morning", "0 3 * * *", "UTC", now.Add(-9 * time.Hour), 2, false},
		{"daily, last success 3 days ago", "0 3 * * *", "UTC", now.Add(-72 * time.Hour), 2, true},
		{"daily, 47h old with factor 2", "0 3 * * *", "UTC", now.Add(-47 * time.Hour), 2, false},
		{"daily, 47h old with factor 1", "0 3 * * *", "UTC", now.Add(-47 * time.Hour), 1, true},
		{"every 30 minutes, 2 hours ago", "*/30 * * * *", "UTC", now.Add(-2 * time.Hour), 2, true},
		{"weekly, 8 days ago", "0 5 * * 0", "Europe/Berlin", now.Add(-8 * 24 * time.Hour), 2, false},
		{"invalid schedule is never overdue", "bogus", "UTC", now.Add(-1000 * time.Hour), 2, false},
		{"invalid time zone is never overdue", "0 3 * * *", "Mars/Base", now.Add(-1000 * time.Hour), 2, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := sqlc.ListScheduledBackupJobsLastSuccessRow{Name: "j", Schedule: tt.schedule, Timezone: tt.tz, LastSuccessAt: tt.last}
			if got := jobOverdue(r, now, tt.factor); got != tt.want {
				t.Fatalf("overdue = %v, want %v", got, tt.want)
			}
		})
	}
}
