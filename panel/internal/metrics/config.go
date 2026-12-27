// Package metrics implements ingestion, live fan-out, retention and queries of
// server metrics (CPU, memory, disks, network, load, uptime). Data is stored in
// PostgreSQL; with TimescaleDB the raw tables are hypertables with continuous
// aggregates (1 min, 1 h), without it plain tables and views are used and the
// panel deletes expired rows itself. See migrations/00002_metrics.sql.
package metrics

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Config configures the metrics subsystem. It is meant to be embedded into the
// panel configuration as "metrics": {...}.
type Config struct {
	// RetentionRaw is how long raw samples (every 10 s) are kept.
	RetentionRaw Duration `json:"retention_raw"`
	// Retention1m is how long the 1 minute aggregate is kept (TimescaleDB only).
	Retention1m Duration `json:"retention_1m"`
	// Retention1h is how long the 1 hour aggregates are kept (TimescaleDB only).
	Retention1h Duration `json:"retention_1h"`
	// CompressAfter compresses raw chunks older than this (TimescaleDB only).
	// Zero disables compression.
	CompressAfter Duration `json:"compress_after"`
	// CleanupInterval is how often expired rows are deleted when TimescaleDB is
	// not available.
	CleanupInterval Duration `json:"cleanup_interval"`

	// IngestTimeout bounds storing one MetricsBatch of an agent.
	IngestTimeout Duration `json:"ingest_timeout"`
	// MaxSamplesPerBatch rejects larger MetricsBatch messages entirely.
	MaxSamplesPerBatch int `json:"max_samples_per_batch"`
	// MaxBatchBytes rejects larger MetricsBatch messages (encoded size)
	// entirely, well below the 8 MiB message limit of the gateway.
	MaxBatchBytes int `json:"max_batch_bytes"`
	// IngestRowsPerMinute and IngestBurstRows are the per server budget for
	// stored rows (one per sample plus one per disk and interface), a token
	// bucket. Batches beyond the budget are rejected, so a compromised agent
	// cannot fill the database. The burst must hold one full batch.
	IngestRowsPerMinute int `json:"ingest_rows_per_minute"`
	IngestBurstRows     int `json:"ingest_burst_rows"`
	// MinSampleSpacing drops samples of a batch that are closer in time than
	// this to the previous accepted sample.
	MinSampleSpacing Duration `json:"min_sample_spacing"`
	// MaxDisks and MaxInterfaces reject samples with more entries.
	MaxDisks      int `json:"max_disks"`
	MaxInterfaces int `json:"max_interfaces"`
	// MaxFutureSkew rejects samples whose time is further in the future.
	MaxFutureSkew Duration `json:"max_future_skew"`
	// MaxSampleAge rejects older samples. It should be the agent buffer window
	// (buffer_max_minutes) plus some slack.
	MaxSampleAge Duration `json:"max_sample_age"`

	// LatestMaxAge bounds how old a "latest" sample may be to be returned.
	LatestMaxAge Duration `json:"latest_max_age"`
	// MaxPoints is the target number of points per series when the step is chosen
	// automatically. An explicit step is raised so that at most 4*MaxPoints are returned.
	MaxPoints int `json:"max_points"`
	// MaxServersPerRequest bounds server_ids in GetLatest / WatchLatest.
	MaxServersPerRequest int `json:"max_servers_per_request"`
	// SubscriberBuffer is the per WatchLatest stream queue; updates for slow
	// subscribers are dropped when it is full.
	SubscriberBuffer int `json:"subscriber_buffer"`
	// RejectedLogInterval bounds the log records about rejected samples to one
	// per server and interval; each record carries the suppressed counts.
	RejectedLogInterval Duration `json:"rejected_log_interval"`
}

// DefaultConfig returns the defaults from docs/ARCHITECTURE.md.
func DefaultConfig() Config {
	return Config{
		RetentionRaw:       Duration{7 * day},
		Retention1m:        Duration{30 * day},
		Retention1h:        Duration{400 * day},
		CompressAfter:      Duration{7 * day},
		CleanupInterval:    Duration{time.Hour},
		IngestTimeout:      Duration{10 * time.Second},
		MaxSamplesPerBatch: 720, // two hours of 10 s samples
		MaxBatchBytes:      4 << 20,
		// About four times the rows of a 10 s interval with 64 disks and
		// 64 interfaces (129 rows per sample); the burst holds one full batch.
		IngestRowsPerMinute:  3000,
		IngestBurstRows:      100000,
		MinSampleSpacing:     Duration{time.Second},
		MaxDisks:             64,
		MaxInterfaces:        64,
		MaxFutureSkew:        Duration{5 * time.Minute},
		MaxSampleAge:         Duration{75 * time.Minute}, // buffer_max_minutes 60 + 15 min slack
		LatestMaxAge:         Duration{24 * time.Hour},
		MaxPoints:            500,
		MaxServersPerRequest: 1000,
		SubscriberBuffer:     64,
		RejectedLogInterval:  Duration{time.Minute},
	}
}

const day = 24 * time.Hour

// minRetentionRaw keeps the continuous aggregate refresh windows (up to 1 day,
// see the migration) inside raw retention; refreshing over dropped raw data
// would delete aggregated buckets.
const minRetentionRaw = 2 * day

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if c.RetentionRaw.Duration < minRetentionRaw {
		errs = append(errs, fmt.Errorf("metrics.retention_raw must be at least %s", Duration{minRetentionRaw}))
	}
	if c.Retention1m.Duration < c.RetentionRaw.Duration {
		errs = append(errs, errors.New("metrics.retention_1m must not be shorter than retention_raw"))
	}
	if c.Retention1h.Duration < c.Retention1m.Duration {
		errs = append(errs, errors.New("metrics.retention_1h must not be shorter than retention_1m"))
	}
	if c.CompressAfter.Duration < 0 {
		errs = append(errs, errors.New("metrics.compress_after must not be negative"))
	}
	if c.CleanupInterval.Duration < time.Minute {
		errs = append(errs, errors.New("metrics.cleanup_interval must be at least 1m"))
	}
	if c.IngestTimeout.Duration < time.Second {
		errs = append(errs, errors.New("metrics.ingest_timeout must be at least 1s"))
	}
	if c.MaxSamplesPerBatch < 1 || c.MaxSamplesPerBatch > 100000 {
		errs = append(errs, errors.New("metrics.max_samples_per_batch must be between 1 and 100000"))
	}
	if c.MaxBatchBytes < 64<<10 || c.MaxBatchBytes > 8<<20 {
		errs = append(errs, errors.New("metrics.max_batch_bytes must be between 65536 and 8388608"))
	}
	if c.IngestRowsPerMinute < 1 {
		errs = append(errs, errors.New("metrics.ingest_rows_per_minute must be positive"))
	}
	if c.MaxSamplesPerBatch >= 1 && c.MaxSamplesPerBatch <= 100000 &&
		c.MaxDisks >= 1 && c.MaxDisks <= 4096 &&
		c.MaxInterfaces >= 1 && c.MaxInterfaces <= 4096 {
		if full := c.MaxSamplesPerBatch * (1 + c.MaxDisks + c.MaxInterfaces); c.IngestBurstRows < full {
			errs = append(errs, fmt.Errorf("metrics.ingest_burst_rows must hold one full batch (max_samples_per_batch * (1 + max_disks + max_interfaces) = %d)", full))
		}
	}
	if c.MinSampleSpacing.Duration < 0 || c.MinSampleSpacing.Duration > time.Hour {
		errs = append(errs, errors.New("metrics.min_sample_spacing must be between 0 and 1h"))
	}
	if c.MaxDisks < 1 || c.MaxDisks > 4096 {
		errs = append(errs, errors.New("metrics.max_disks must be between 1 and 4096"))
	}
	if c.MaxInterfaces < 1 || c.MaxInterfaces > 4096 {
		errs = append(errs, errors.New("metrics.max_interfaces must be between 1 and 4096"))
	}
	if c.MaxFutureSkew.Duration < 0 {
		errs = append(errs, errors.New("metrics.max_future_skew must not be negative"))
	}
	if c.MaxSampleAge.Duration < time.Minute || c.MaxSampleAge.Duration > c.RetentionRaw.Duration {
		errs = append(errs, errors.New("metrics.max_sample_age must be between 1m and retention_raw"))
	}
	if c.LatestMaxAge.Duration < time.Minute {
		errs = append(errs, errors.New("metrics.latest_max_age must be at least 1m"))
	}
	if c.MaxPoints < 10 || c.MaxPoints > 10000 {
		errs = append(errs, errors.New("metrics.max_points must be between 10 and 10000"))
	}
	if c.MaxServersPerRequest < 1 {
		errs = append(errs, errors.New("metrics.max_servers_per_request must be positive"))
	}
	if c.SubscriberBuffer < 1 {
		errs = append(errs, errors.New("metrics.subscriber_buffer must be positive"))
	}
	if c.RejectedLogInterval.Duration < time.Second || c.RejectedLogInterval.Duration > day {
		errs = append(errs, errors.New("metrics.rejected_log_interval must be between 1s and 1d"))
	}
	return errors.Join(errs...)
}

// Duration is a time.Duration that is written as a string in JSON. Besides the
// units of time.ParseDuration it accepts whole days ("7d", "400d", "1d12h").
type Duration struct{ time.Duration }

// ParseDuration parses a duration with optional leading day component.
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty duration")
	}
	if i := strings.IndexByte(s, 'd'); i >= 0 {
		days, err := strconv.ParseUint(s[:i], 10, 16)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		d := time.Duration(days) * day
		if rest := s[i+1:]; rest != "" {
			r, err := time.ParseDuration(rest)
			if err != nil || r < 0 || r > math.MaxInt64-d {
				return 0, fmt.Errorf("invalid duration %q", s)
			}
			d += r
		}
		return d, nil
	}
	return time.ParseDuration(s)
}

// String formats whole days as "Nd" and everything else like time.Duration.
func (d Duration) String() string {
	if d.Duration > 0 && d.Duration%day == 0 {
		return strconv.FormatInt(int64(d.Duration/day), 10) + "d"
	}
	return d.Duration.String()
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"7d\" or \"15m\": %w", err)
	}
	v, err := ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}
