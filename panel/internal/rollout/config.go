package rollout

import (
	"errors"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is a JSON duration string ("30s").
type Duration = jobs.Duration

// Config is the "rollout" section of the panel configuration. Missing fields
// keep the DefaultConfig values.
type Config struct {
	// MaxServers limits the servers of one rollout.
	MaxServers int `json:"max_servers"`
	// DefaultBatchSize applies when a strategy has batch_size 0.
	DefaultBatchSize int `json:"default_batch_size"`
	MaxBatchSize     int `json:"max_batch_size"`
	// MaxPauseBetween bounds strategy.pause_between_seconds.
	MaxPauseBetween Duration `json:"max_pause_between"`
	// MaxHealthWait bounds strategy.health_check.wait_seconds.
	MaxHealthWait Duration `json:"max_health_wait"`
	// HealthPollInterval is how often an unhealthy batch is checked again
	// while waiting.
	HealthPollInterval Duration `json:"health_poll_interval"`
	// MaxHealthUnits bounds health_check.units_active.
	MaxHealthUnits int `json:"max_health_units"`
	// MetricsMaxAge: the CPU health check only uses samples younger than this.
	MetricsMaxAge Duration `json:"metrics_max_age"`
	// ActionTimeout bounds one direct agent action (unit restart, status).
	ActionTimeout Duration `json:"action_timeout"`
	// StepTimeout bounds one step including delegated jobs (updates, reboot).
	StepTimeout Duration `json:"step_timeout"`
	// ChildPollInterval is how often the state of a delegated job is read.
	ChildPollInterval Duration `json:"child_poll_interval"`
	// WatchPollInterval is how often WatchRollout re-reads the database
	// (changes made by other panel instances).
	WatchPollInterval Duration `json:"watch_poll_interval"`
	// RecoveryInterval is how often orphaned workflows (active without a
	// runner job) get a new runner job.
	RecoveryInterval Duration `json:"recovery_interval"`
	// RunnerMaxAttempts is the max_attempts of the runner job (each crash
	// recovery consumes one attempt).
	RunnerMaxAttempts int `json:"runner_max_attempts"`
	// RebootRequiresAdmin: rollouts that reboot (action reboot, or updates with
	// a reboot policy other than never) need the admin role and a fresh second
	// factor.
	RebootRequiresAdmin bool `json:"reboot_requires_admin"`
	// MaxRebootDelay bounds the reboot delay.
	MaxRebootDelay Duration `json:"max_reboot_delay"`
	// MaxPackageNames bounds install_updates names (mode NAMES).
	MaxPackageNames int `json:"max_package_names"`
	// MaxItems bounds the item ids of a reconcile action.
	MaxItems int `json:"max_items"`
	// MaxNameLength bounds the display name.
	MaxNameLength int `json:"max_name_length"`
	// Retention is how long finished rollouts (succeeded, failed, aborted)
	// and their steps are kept; zero keeps them forever. Active rollouts are
	// never deleted. CleanupInterval is how often expired rollouts are
	// deleted, CleanupBatchSize bounds the rows of one delete statement.
	Retention        Duration `json:"retention"`
	CleanupInterval  Duration `json:"cleanup_interval"`
	CleanupBatchSize int      `json:"cleanup_batch_size"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		MaxServers:          500,
		DefaultBatchSize:    1,
		MaxBatchSize:        100,
		MaxPauseBetween:     Duration{Duration: time.Hour},
		MaxHealthWait:       Duration{Duration: 30 * time.Minute},
		HealthPollInterval:  Duration{Duration: 5 * time.Second},
		MaxHealthUnits:      16,
		MetricsMaxAge:       Duration{Duration: 2 * time.Minute},
		ActionTimeout:       Duration{Duration: 2 * time.Minute},
		StepTimeout:         Duration{Duration: 6 * time.Hour},
		ChildPollInterval:   Duration{Duration: 2 * time.Second},
		WatchPollInterval:   Duration{Duration: 2 * time.Second},
		RecoveryInterval:    Duration{Duration: time.Minute},
		RunnerMaxAttempts:   20,
		RebootRequiresAdmin: true,
		MaxRebootDelay:      Duration{Duration: time.Hour},
		MaxPackageNames:     500,
		MaxItems:            100,
		MaxNameLength:       100,
		Retention:           Duration{Duration: 180 * 24 * time.Hour},
		CleanupInterval:     Duration{Duration: time.Hour},
		CleanupBatchSize:    100,
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	check := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New(msg))
		}
	}
	check(c.MaxServers >= 1 && c.MaxServers <= 10000, "rollout.max_servers must be between 1 and 10000")
	check(c.MaxBatchSize >= 1 && c.MaxBatchSize <= c.MaxServers, "rollout.max_batch_size must be between 1 and max_servers")
	check(c.DefaultBatchSize >= 1 && c.DefaultBatchSize <= c.MaxBatchSize, "rollout.default_batch_size must be between 1 and max_batch_size")
	check(c.MaxPauseBetween.Duration >= 0 && c.MaxPauseBetween.Duration <= 24*time.Hour, "rollout.max_pause_between must be between 0 and 24h")
	check(c.MaxHealthWait.Duration >= 0 && c.MaxHealthWait.Duration <= 24*time.Hour, "rollout.max_health_wait must be between 0 and 24h")
	check(c.HealthPollInterval.Duration >= 100*time.Millisecond, "rollout.health_poll_interval must be at least 100ms")
	check(c.MaxHealthUnits >= 0 && c.MaxHealthUnits <= 64, "rollout.max_health_units must be between 0 and 64")
	check(c.MetricsMaxAge.Duration >= time.Second, "rollout.metrics_max_age must be at least 1s")
	check(c.ActionTimeout.Duration >= time.Second, "rollout.action_timeout must be at least 1s")
	check(c.StepTimeout.Duration >= c.ActionTimeout.Duration, "rollout.step_timeout must not be shorter than action_timeout")
	check(c.ChildPollInterval.Duration >= 50*time.Millisecond, "rollout.child_poll_interval must be at least 50ms")
	check(c.WatchPollInterval.Duration >= 100*time.Millisecond, "rollout.watch_poll_interval must be at least 100ms")
	check(c.RecoveryInterval.Duration >= 100*time.Millisecond, "rollout.recovery_interval must be at least 100ms")
	check(c.RunnerMaxAttempts >= 1 && c.RunnerMaxAttempts <= 100, "rollout.runner_max_attempts must be between 1 and 100")
	check(c.MaxRebootDelay.Duration >= 5*time.Second, "rollout.max_reboot_delay must be at least 5s")
	check(c.MaxPackageNames >= 1 && c.MaxPackageNames <= 500, "rollout.max_package_names must be between 1 and 500")
	check(c.MaxItems >= 1 && c.MaxItems <= 1000, "rollout.max_items must be between 1 and 1000")
	check(c.MaxNameLength >= 10 && c.MaxNameLength <= 500, "rollout.max_name_length must be between 10 and 500")
	check(c.Retention.Duration == 0 || c.Retention.Duration >= 24*time.Hour, "rollout.retention must be 0 (keep forever) or at least 24h")
	check(c.CleanupInterval.Duration >= time.Minute && c.CleanupInterval.Duration <= 24*time.Hour, "rollout.cleanup_interval must be between 1m and 24h")
	check(c.CleanupBatchSize >= 1 && c.CleanupBatchSize <= 10000, "rollout.cleanup_batch_size must be between 1 and 10000")
	return errors.Join(errs...)
}
