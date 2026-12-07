package drift

import (
	"errors"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is a JSON duration string ("30s").
type Duration = jobs.Duration

// Config is the "drift" section of the panel configuration. Missing fields
// keep the DefaultConfig values.
type Config struct {
	// ObserveTimeout bounds one read-only agent action (status, query).
	ObserveTimeout Duration `json:"observe_timeout"`
	// ApplyTimeout bounds one reconcile action (package installation can be slow).
	ApplyTimeout Duration `json:"apply_timeout"`
	// CheckTimeout bounds a whole drift.check job.
	CheckTimeout Duration `json:"check_timeout"`
	// Concurrency is the number of servers observed in parallel by one check.
	Concurrency int `json:"concurrency"`
	// MaxItemsPerCluster limits the configuration items of a cluster.
	MaxItemsPerCluster int `json:"max_items_per_cluster"`
	// MaxSpecBytes limits the JSON size of one item spec.
	MaxSpecBytes int `json:"max_spec_bytes"`
	// MaxSysctlKeys, MaxPackages and MaxNTPServers limit the item specs (the
	// agent enforces 500 / 500 / 10).
	MaxSysctlKeys int `json:"max_sysctl_keys"`
	MaxPackages   int `json:"max_packages"`
	MaxNTPServers int `json:"max_ntp_servers"`
	// CheckInterval enqueues a drift.check for every cluster with
	// configuration items whose newest drift report is older than this;
	// zero turns the periodic check off (manual checks only). Offline
	// servers and servers in maintenance are skipped by periodic checks.
	CheckInterval Duration `json:"check_interval"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		ObserveTimeout:     Duration{Duration: 30 * time.Second},
		ApplyTimeout:       Duration{Duration: 15 * time.Minute},
		CheckTimeout:       Duration{Duration: 30 * time.Minute},
		Concurrency:        8,
		MaxItemsPerCluster: 100,
		MaxSpecBytes:       64 << 10,
		MaxSysctlKeys:      200,
		MaxPackages:        200,
		MaxNTPServers:      10,
		CheckInterval:      Duration{Duration: 6 * time.Hour},
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if c.ObserveTimeout.Duration < time.Second || c.ObserveTimeout.Duration > 10*time.Minute {
		errs = append(errs, errors.New("drift.observe_timeout must be between 1s and 10m"))
	}
	if c.ApplyTimeout.Duration < 10*time.Second || c.ApplyTimeout.Duration > 6*time.Hour {
		errs = append(errs, errors.New("drift.apply_timeout must be between 10s and 6h"))
	}
	if c.CheckTimeout.Duration < time.Minute || c.CheckTimeout.Duration > 24*time.Hour {
		errs = append(errs, errors.New("drift.check_timeout must be between 1m and 24h"))
	}
	if c.Concurrency < 1 || c.Concurrency > 128 {
		errs = append(errs, errors.New("drift.concurrency must be between 1 and 128"))
	}
	if c.MaxItemsPerCluster < 1 || c.MaxItemsPerCluster > 1000 {
		errs = append(errs, errors.New("drift.max_items_per_cluster must be between 1 and 1000"))
	}
	if c.MaxSpecBytes < 1024 || c.MaxSpecBytes > 1<<20 {
		errs = append(errs, errors.New("drift.max_spec_bytes must be between 1024 and 1048576"))
	}
	if c.MaxSysctlKeys < 1 || c.MaxSysctlKeys > 500 {
		errs = append(errs, errors.New("drift.max_sysctl_keys must be between 1 and 500"))
	}
	if c.MaxPackages < 1 || c.MaxPackages > 500 {
		errs = append(errs, errors.New("drift.max_packages must be between 1 and 500"))
	}
	if c.MaxNTPServers < 1 || c.MaxNTPServers > 10 {
		errs = append(errs, errors.New("drift.max_ntp_servers must be between 1 and 10"))
	}
	if c.CheckInterval.Duration != 0 && (c.CheckInterval.Duration < 5*time.Minute || c.CheckInterval.Duration > 7*24*time.Hour) {
		errs = append(errs, errors.New("drift.check_interval must be 0 (off) or between 5m and 168h"))
	}
	return errors.Join(errs...)
}

// Limits returns the spec limits.
func (c Config) Limits() Limits {
	return Limits{MaxSysctlKeys: c.MaxSysctlKeys, MaxPackages: c.MaxPackages, MaxNTPServers: c.MaxNTPServers,
		PackagesTimeout: c.ApplyTimeout.Duration}
}
