package backups

import (
	"errors"
	"fmt"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Config is the "backups" section of the panel configuration (JSON). Missing
// fields get the defaults of DefaultConfig (ApplyDefaults).
type Config struct {
	// Enabled switches the backup API and the scheduler on.
	Enabled bool `json:"enabled"`
	// ActionTimeout bounds quick agent actions (detect, list snapshots).
	ActionTimeout jobs.Duration `json:"action_timeout"`
	// BackupTimeout / RestoreTimeout / RestoreTestTimeout bound one run on one
	// server (also the job kind timeouts).
	BackupTimeout      jobs.Duration `json:"backup_timeout"`
	RestoreTimeout     jobs.Duration `json:"restore_timeout"`
	RestoreTestTimeout jobs.Duration `json:"restore_test_timeout"`
	// PruneTimeout bounds the retention run after a backup.
	PruneTimeout jobs.Duration `json:"prune_timeout"`
	// SchedulerInterval is how often due schedules are checked.
	SchedulerInterval jobs.Duration `json:"scheduler_interval"`
	// SchedulerBatch bounds the jobs claimed per tick.
	SchedulerBatch int `json:"scheduler_batch"`
	// MinScheduleInterval rejects schedules that fire more often.
	MinScheduleInterval jobs.Duration `json:"min_schedule_interval"`
	// MaxSources / MaxPatterns bound a job (the agent has its own limits).
	MaxSources  int `json:"max_sources"`
	MaxPatterns int `json:"max_patterns"`
	// MaxServersPerJob bounds the servers of a cluster job per run.
	MaxServersPerJob int `json:"max_servers_per_job"`
	// AllowHTTPEndpoints permits http:// S3 endpoints (the agent must allow
	// them as well).
	AllowHTTPEndpoints bool `json:"allow_http_endpoints"`
	// DefaultTimezone for jobs without one.
	DefaultTimezone string `json:"default_timezone"`
	// RestoreTestDatabases: restore tests restore database sources into a
	// temporary database (created and dropped with the source credentials,
	// which then need CREATE DATABASE rights). Off: only the dump checksum
	// is verified.
	RestoreTestDatabases bool `json:"restore_test_databases"`
	// SnapshotListLimit bounds ListSnapshots.
	SnapshotListLimit int `json:"snapshot_list_limit"`
	// OverdueFactor: an enabled scheduled job counts as overdue
	// (zenitdeck_backup_jobs_overdue) when its last successful backup is
	// older than this multiple of its schedule interval.
	OverdueFactor float64 `json:"overdue_factor"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:              true,
		ActionTimeout:        jobs.Duration{Duration: 2 * time.Minute},
		BackupTimeout:        jobs.Duration{Duration: 12 * time.Hour},
		RestoreTimeout:       jobs.Duration{Duration: 12 * time.Hour},
		RestoreTestTimeout:   jobs.Duration{Duration: 6 * time.Hour},
		PruneTimeout:         jobs.Duration{Duration: time.Hour},
		SchedulerInterval:    jobs.Duration{Duration: time.Minute},
		SchedulerBatch:       100,
		MinScheduleInterval:  jobs.Duration{Duration: 15 * time.Minute},
		MaxSources:           32,
		MaxPatterns:          64,
		MaxServersPerJob:     100,
		DefaultTimezone:      "UTC",
		RestoreTestDatabases: true,
		SnapshotListLimit:    500,
		OverdueFactor:        2,
	}
}

// ApplyDefaults fills zero values.
func (c *Config) ApplyDefaults() {
	d := DefaultConfig()
	for _, p := range []struct{ v, d *jobs.Duration }{
		{&c.ActionTimeout, &d.ActionTimeout}, {&c.BackupTimeout, &d.BackupTimeout},
		{&c.RestoreTimeout, &d.RestoreTimeout}, {&c.RestoreTestTimeout, &d.RestoreTestTimeout},
		{&c.PruneTimeout, &d.PruneTimeout}, {&c.SchedulerInterval, &d.SchedulerInterval},
		{&c.MinScheduleInterval, &d.MinScheduleInterval},
	} {
		if p.v.Duration == 0 {
			*p.v = *p.d
		}
	}
	for _, p := range []struct{ v, d *int }{
		{&c.SchedulerBatch, &d.SchedulerBatch}, {&c.MaxSources, &d.MaxSources}, {&c.MaxPatterns, &d.MaxPatterns},
		{&c.MaxServersPerJob, &d.MaxServersPerJob}, {&c.SnapshotListLimit, &d.SnapshotListLimit},
	} {
		if *p.v == 0 {
			*p.v = *p.d
		}
	}
	if c.DefaultTimezone == "" {
		c.DefaultTimezone = d.DefaultTimezone
	}
	if c.OverdueFactor == 0 {
		c.OverdueFactor = d.OverdueFactor
	}
}

// Validate checks the configuration (after ApplyDefaults).
func (c Config) Validate() error {
	var errs []error
	dur := func(name string, d jobs.Duration, lo, hi time.Duration) {
		if d.Duration < lo || d.Duration > hi {
			errs = append(errs, fmt.Errorf("backups.%s must be between %s and %s", name, lo, hi))
		}
	}
	dur("action_timeout", c.ActionTimeout, 5*time.Second, 30*time.Minute)
	dur("backup_timeout", c.BackupTimeout, time.Minute, 7*24*time.Hour)
	dur("restore_timeout", c.RestoreTimeout, time.Minute, 7*24*time.Hour)
	dur("restore_test_timeout", c.RestoreTestTimeout, time.Minute, 7*24*time.Hour)
	dur("prune_timeout", c.PruneTimeout, time.Minute, 24*time.Hour)
	dur("scheduler_interval", c.SchedulerInterval, 5*time.Second, time.Hour)
	dur("min_schedule_interval", c.MinScheduleInterval, time.Minute, 7*24*time.Hour)
	rng := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("backups.%s must be between %d and %d", name, lo, hi))
		}
	}
	rng("scheduler_batch", c.SchedulerBatch, 1, 10000)
	rng("max_sources", c.MaxSources, 1, 1000)
	rng("max_patterns", c.MaxPatterns, 1, 10000)
	rng("max_servers_per_job", c.MaxServersPerJob, 1, 10000)
	rng("snapshot_list_limit", c.SnapshotListLimit, 1, 100000)
	if c.OverdueFactor < 1 || c.OverdueFactor > 100 {
		errs = append(errs, errors.New("backups.overdue_factor must be between 1 and 100"))
	}
	if _, err := time.LoadLocation(c.DefaultTimezone); err != nil {
		errs = append(errs, fmt.Errorf("backups.default_timezone: %w", err))
	}
	return errors.Join(errs...)
}
