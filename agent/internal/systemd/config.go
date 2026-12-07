package systemd

import (
	"errors"
	"fmt"
	"time"
)

// Config is the "systemd" part of the agent's services configuration
// (agent.json "services.systemd"). All fields are optional; zero values take
// the defaults from DefaultConfig.
type Config struct {
	// ProtectedUnits may not be stopped, restarted or disabled through the
	// panel. Defaults to the agent's own unit; the agent is restarted only by
	// the self-update path. Entries must be valid unit names.
	ProtectedUnits []string `json:"protected_units,omitempty"`
	// JobTimeoutSeconds bounds how long start/stop/restart/reload wait for the
	// systemd job result (1..900).
	JobTimeoutSeconds int `json:"job_timeout_seconds,omitempty"`
	// FailedPollSeconds is the poll interval of WatchFailed (1..3600).
	FailedPollSeconds int `json:"failed_poll_seconds,omitempty"`
}

// Defaults.
const (
	AgentUnit                = "zenitdeck-agent.service"
	DefaultJobTimeoutSeconds = 90
	DefaultFailedPollSeconds = 10
)

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		ProtectedUnits:    []string{AgentUnit},
		JobTimeoutSeconds: DefaultJobTimeoutSeconds,
		FailedPollSeconds: DefaultFailedPollSeconds,
	}
}

// WithDefaults fills zero values with defaults. A missing (nil)
// protected_units list gets the default; an explicitly empty list in the
// configuration file disables the protection (the administrator's choice).
func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	if c.ProtectedUnits == nil {
		c.ProtectedUnits = d.ProtectedUnits
	}
	if c.JobTimeoutSeconds == 0 {
		c.JobTimeoutSeconds = d.JobTimeoutSeconds
	}
	if c.FailedPollSeconds == 0 {
		c.FailedPollSeconds = d.FailedPollSeconds
	}
	return c
}

// Validate checks the configuration (after WithDefaults).
func (c Config) Validate() error {
	var errs []error
	for i, u := range c.ProtectedUnits {
		if err := ValidateUnitName(u); err != nil {
			errs = append(errs, fmt.Errorf("protected_units[%d]: %w", i, err))
		}
	}
	if c.JobTimeoutSeconds < 1 || c.JobTimeoutSeconds > 900 {
		errs = append(errs, errors.New("job_timeout_seconds: must be between 1 and 900"))
	}
	if c.FailedPollSeconds < 1 || c.FailedPollSeconds > 3600 {
		errs = append(errs, errors.New("failed_poll_seconds: must be between 1 and 3600"))
	}
	return errors.Join(errs...)
}

func (c Config) jobTimeout() time.Duration { return time.Duration(c.JobTimeoutSeconds) * time.Second }
