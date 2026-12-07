package journal

import (
	"errors"
	"path/filepath"
	"time"
)

// Config is the "journal" part of the agent's services configuration
// (agent.json "services.journal"). Zero values take the defaults.
type Config struct {
	// JournalctlPath is the absolute path of journalctl.
	JournalctlPath string `json:"journalctl_path,omitempty"`
	// DefaultLimit is used when a query has limit 0.
	DefaultLimit int `json:"default_limit,omitempty"`
	// MaxLimit caps JournalQuery.limit (<= 5000).
	MaxLimit int `json:"max_limit,omitempty"`
	// GrepScanLimit is how many entries are scanned at most for a query with
	// a grep filter (the filter runs in Go, so journalctl is asked for more).
	GrepScanLimit int `json:"grep_scan_limit,omitempty"`
	// QueryTimeoutSeconds bounds a single query.
	QueryTimeoutSeconds int `json:"query_timeout_seconds,omitempty"`
	// FollowMaxLinesPerSecond is the line rate limit in follow mode; lines
	// beyond it are dropped and counted.
	FollowMaxLinesPerSecond int `json:"follow_max_lines_per_second,omitempty"`
	// FollowBatchMaxEntries / FollowBatchIntervalMs: a follow batch is sent
	// when it holds this many entries or this much time has passed.
	FollowBatchMaxEntries int `json:"follow_batch_max_entries,omitempty"`
	FollowBatchIntervalMs int `json:"follow_batch_interval_ms,omitempty"`
	// MaxBacklog caps JournalFollow.backlog (<= 1000).
	MaxBacklog int `json:"max_backlog,omitempty"`
}

// Defaults and hard limits.
const (
	DefaultJournalctlPath          = "/usr/bin/journalctl"
	DefaultDefaultLimit            = 500
	HardMaxLimit                   = 5000
	DefaultGrepScanLimit           = 50000
	DefaultQueryTimeoutSeconds     = 30
	DefaultFollowMaxLinesPerSecond = 200
	DefaultFollowBatchMaxEntries   = 100
	DefaultFollowBatchIntervalMs   = 250
	HardMaxBacklog                 = 1000
	MaxGrepLen                     = 256
	MaxMessageBytes                = 16 << 10
	MaxCursorLen                   = 1024
	// maxLineBytes bounds a single JSON line read from journalctl; longer
	// lines are skipped.
	maxLineBytes = 1 << 20
)

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		JournalctlPath:          DefaultJournalctlPath,
		DefaultLimit:            DefaultDefaultLimit,
		MaxLimit:                HardMaxLimit,
		GrepScanLimit:           DefaultGrepScanLimit,
		QueryTimeoutSeconds:     DefaultQueryTimeoutSeconds,
		FollowMaxLinesPerSecond: DefaultFollowMaxLinesPerSecond,
		FollowBatchMaxEntries:   DefaultFollowBatchMaxEntries,
		FollowBatchIntervalMs:   DefaultFollowBatchIntervalMs,
		MaxBacklog:              HardMaxBacklog,
	}
}

// WithDefaults fills zero values with defaults.
func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	set := func(v *int, def int) {
		if *v == 0 {
			*v = def
		}
	}
	if c.JournalctlPath == "" {
		c.JournalctlPath = d.JournalctlPath
	}
	set(&c.DefaultLimit, d.DefaultLimit)
	set(&c.MaxLimit, d.MaxLimit)
	set(&c.GrepScanLimit, d.GrepScanLimit)
	set(&c.QueryTimeoutSeconds, d.QueryTimeoutSeconds)
	set(&c.FollowMaxLinesPerSecond, d.FollowMaxLinesPerSecond)
	set(&c.FollowBatchMaxEntries, d.FollowBatchMaxEntries)
	set(&c.FollowBatchIntervalMs, d.FollowBatchIntervalMs)
	set(&c.MaxBacklog, d.MaxBacklog)
	return c
}

// Validate checks the configuration (after WithDefaults).
func (c Config) Validate() error {
	var errs []error
	check := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New(msg))
		}
	}
	check(filepath.IsAbs(c.JournalctlPath) && filepath.Clean(c.JournalctlPath) == c.JournalctlPath, "journalctl_path: must be an absolute, clean path")
	check(c.MaxLimit >= 1 && c.MaxLimit <= HardMaxLimit, "max_limit: must be between 1 and 5000")
	check(c.DefaultLimit >= 1 && c.DefaultLimit <= c.MaxLimit, "default_limit: must be between 1 and max_limit")
	check(c.GrepScanLimit >= c.MaxLimit && c.GrepScanLimit <= 1_000_000, "grep_scan_limit: must be between max_limit and 1000000")
	check(c.QueryTimeoutSeconds >= 1 && c.QueryTimeoutSeconds <= 600, "query_timeout_seconds: must be between 1 and 600")
	check(c.FollowMaxLinesPerSecond >= 1 && c.FollowMaxLinesPerSecond <= 100000, "follow_max_lines_per_second: must be between 1 and 100000")
	check(c.FollowBatchMaxEntries >= 1 && c.FollowBatchMaxEntries <= 1000, "follow_batch_max_entries: must be between 1 and 1000")
	check(c.FollowBatchIntervalMs >= 10 && c.FollowBatchIntervalMs <= 10000, "follow_batch_interval_ms: must be between 10 and 10000")
	check(c.MaxBacklog >= 0 && c.MaxBacklog <= HardMaxBacklog, "max_backlog: must be between 0 and 1000")
	return errors.Join(errs...)
}

func (c Config) queryTimeout() time.Duration {
	return time.Duration(c.QueryTimeoutSeconds) * time.Second
}

func (c Config) batchInterval() time.Duration {
	return time.Duration(c.FollowBatchIntervalMs) * time.Millisecond
}
