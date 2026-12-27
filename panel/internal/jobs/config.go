package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Config configures the job engine. It is meant to be embedded into the panel
// configuration as "jobs": {...}; missing fields keep DefaultConfig values.
type Config struct {
	// Concurrency is the number of worker goroutines of this panel instance.
	Concurrency int `json:"concurrency"`
	// PollInterval is the fallback polling interval when no NOTIFY arrives
	// (e.g. the LISTEN connection is down).
	PollInterval Duration `json:"poll_interval"`
	// LeaseDuration is how long a claimed job stays locked without renewal. The
	// worker renews it every LeaseDuration/3 while the handler runs. After a
	// crash, the job is recovered once the lease has expired.
	LeaseDuration Duration `json:"lease_duration"`
	// RecoveryInterval is how often expired leases are recovered and finished
	// jobs are cleaned up.
	RecoveryInterval Duration `json:"recovery_interval"`
	// Retention is how long finished top-level jobs (and their events) are kept.
	Retention Duration `json:"retention"`
	// RetryBackoffBase and RetryBackoffMax bound the exponential backoff
	// (base * 2^(attempt-1), ±20 % jitter) between attempts of retryable errors.
	RetryBackoffBase Duration `json:"retry_backoff_base"`
	RetryBackoffMax  Duration `json:"retry_backoff_max"`
	// DefaultMaxAttempts applies to kinds registered without MaxAttempts.
	DefaultMaxAttempts int `json:"default_max_attempts"`
	// MaxEventsPerJob bounds the stored progress/log events of one job; further
	// output is dropped (state events are always stored).
	MaxEventsPerJob int `json:"max_events_per_job"`
	// MaxMessageLength truncates event messages (bytes).
	MaxMessageLength int `json:"max_message_length"`
	// MaxPayloadBytes rejects larger job payloads at Enqueue.
	MaxPayloadBytes int `json:"max_payload_bytes"`
	// WatchPollInterval is how often a watcher re-reads the database, which
	// delivers events written by other panel instances.
	WatchPollInterval Duration `json:"watch_poll_interval"`
	// ShutdownGrace is how long running handlers may continue after the engine
	// was asked to stop before their context is canceled.
	ShutdownGrace Duration `json:"shutdown_grace"`
	// NotifyChannel is the PostgreSQL LISTEN/NOTIFY channel.
	NotifyChannel string `json:"notify_channel"`
	// InstanceID identifies this panel instance in jobs.locked_by. Empty picks
	// "<hostname>-<random>".
	InstanceID string `json:"instance_id"`
	// MetricsQueryTimeout bounds the database query behind the
	// zenitdeck_jobs_queued metric (run once per scrape).
	MetricsQueryTimeout Duration `json:"metrics_query_timeout"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		Concurrency:        4,
		PollInterval:       Duration{10 * time.Second},
		LeaseDuration:      Duration{60 * time.Second},
		RecoveryInterval:   Duration{30 * time.Second},
		Retention:          Duration{30 * 24 * time.Hour},
		RetryBackoffBase:   Duration{10 * time.Second},
		RetryBackoffMax:    Duration{10 * time.Minute},
		DefaultMaxAttempts: 1,
		MaxEventsPerJob:    5000,
		MaxMessageLength:   2000,
		MaxPayloadBytes:    64 << 10,
		WatchPollInterval:  Duration{2 * time.Second},
		ShutdownGrace:      Duration{20 * time.Second},
		NotifyChannel:      "zenitdeck_jobs",

		MetricsQueryTimeout: Duration{2 * time.Second},
	}
}

var channelRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if c.Concurrency < 1 || c.Concurrency > 256 {
		errs = append(errs, errors.New("jobs.concurrency must be between 1 and 256"))
	}
	if c.PollInterval.Duration < 100*time.Millisecond {
		errs = append(errs, errors.New("jobs.poll_interval must be at least 100ms"))
	}
	if c.LeaseDuration.Duration < time.Second {
		errs = append(errs, errors.New("jobs.lease_duration must be at least 1s"))
	}
	if c.RecoveryInterval.Duration < 100*time.Millisecond {
		errs = append(errs, errors.New("jobs.recovery_interval must be at least 100ms"))
	}
	if c.Retention.Duration < time.Hour {
		errs = append(errs, errors.New("jobs.retention must be at least 1h"))
	}
	if c.RetryBackoffBase.Duration <= 0 || c.RetryBackoffMax.Duration < c.RetryBackoffBase.Duration {
		errs = append(errs, errors.New("jobs.retry_backoff_base must be positive and not larger than retry_backoff_max"))
	}
	if c.DefaultMaxAttempts < 1 || c.DefaultMaxAttempts > 100 {
		errs = append(errs, errors.New("jobs.default_max_attempts must be between 1 and 100"))
	}
	if c.MaxEventsPerJob < 10 {
		errs = append(errs, errors.New("jobs.max_events_per_job must be at least 10"))
	}
	if c.MaxMessageLength < 80 || c.MaxMessageLength > 1<<20 {
		errs = append(errs, errors.New("jobs.max_message_length must be between 80 and 1048576"))
	}
	if c.MaxPayloadBytes < 1024 || c.MaxPayloadBytes > 16<<20 {
		errs = append(errs, errors.New("jobs.max_payload_bytes must be between 1024 and 16777216"))
	}
	if c.WatchPollInterval.Duration < 100*time.Millisecond {
		errs = append(errs, errors.New("jobs.watch_poll_interval must be at least 100ms"))
	}
	if c.ShutdownGrace.Duration < 0 {
		errs = append(errs, errors.New("jobs.shutdown_grace must not be negative"))
	}
	if !channelRe.MatchString(c.NotifyChannel) {
		errs = append(errs, fmt.Errorf("jobs.notify_channel %q is not a valid identifier", c.NotifyChannel))
	}
	if len(c.InstanceID) > 128 {
		errs = append(errs, errors.New("jobs.instance_id must be at most 128 characters"))
	} else if !textutil.IsClean(c.InstanceID) {
		errs = append(errs, errors.New("jobs.instance_id must be valid UTF-8 without NUL"))
	}
	if c.MetricsQueryTimeout.Duration < 100*time.Millisecond || c.MetricsQueryTimeout.Duration > time.Minute {
		errs = append(errs, errors.New("jobs.metrics_query_timeout must be between 100ms and 1m"))
	}
	return errors.Join(errs...)
}

// Duration is a time.Duration written as a Go duration string in JSON ("15m").
type Duration struct{ time.Duration }

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"15m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}
