// Package serviceunits implements the ServiceUnitService Connect handler:
// listing and controlling systemd units and reading/following the journal of a
// server through its node agent (Phase 1 step 3).
//
// Authorization (auth policy table in api/policy.go):
//
//	ListUnits, GetUnit, QueryJournal, FollowJournal  readonly
//	ControlUnit                                      operator
//
// ControlUnit and FollowJournal (on open) are written to the audit log with
// their result.
package serviceunits

import (
	"errors"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
)

// Duration is the JSON duration type ("30s") shared with the streams package.
type Duration = streams.Duration

// Config configures the handler. It is meant to be embedded into the panel
// configuration as "service_units": {...}.
type Config struct {
	// ActionTimeout bounds ListUnits, GetUnit and QueryJournal round trips.
	ActionTimeout Duration `json:"action_timeout"`
	// ControlTimeout bounds ControlUnit. It should exceed the agent's systemd
	// job timeout (job_timeout_seconds, default 90 s).
	ControlTimeout Duration `json:"control_timeout"`
	// JournalDefaultLimit is used when QueryJournal.limit is 0.
	JournalDefaultLimit uint32 `json:"journal_default_limit"`
	// JournalMaxLimit rejects larger QueryJournal limits (agent maximum: 5000).
	JournalMaxLimit uint32 `json:"journal_max_limit"`
	// FollowMaxBacklog rejects larger FollowJournal backlogs (agent maximum: 1000).
	FollowMaxBacklog uint32 `json:"follow_max_backlog"`
	// AuthorizationTTL is the validity of the signed journal_follow action that
	// authorizes a log stream (at most 60 s, SECURITY.md 4.2).
	AuthorizationTTL Duration `json:"authorization_ttl"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		ActionTimeout:       Duration{Duration: 30 * time.Second},
		ControlTimeout:      Duration{Duration: 2 * time.Minute},
		JournalDefaultLimit: 500,
		JournalMaxLimit:     5000,
		FollowMaxBacklog:    1000,
		AuthorizationTTL:    Duration{Duration: 60 * time.Second},
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if c.ActionTimeout.Duration < time.Second || c.ActionTimeout.Duration > 10*time.Minute {
		errs = append(errs, errors.New("service_units.action_timeout must be between 1s and 10m"))
	}
	if c.ControlTimeout.Duration < time.Second || c.ControlTimeout.Duration > 20*time.Minute {
		errs = append(errs, errors.New("service_units.control_timeout must be between 1s and 20m"))
	}
	if c.JournalMaxLimit < 1 || c.JournalMaxLimit > 5000 {
		errs = append(errs, errors.New("service_units.journal_max_limit must be between 1 and 5000"))
	}
	if c.JournalDefaultLimit < 1 || c.JournalDefaultLimit > c.JournalMaxLimit {
		errs = append(errs, errors.New("service_units.journal_default_limit must be between 1 and journal_max_limit"))
	}
	if c.FollowMaxBacklog > 1000 {
		errs = append(errs, errors.New("service_units.follow_max_backlog must be at most 1000"))
	}
	if c.AuthorizationTTL.Duration < 5*time.Second || c.AuthorizationTTL.Duration > streams.MaxAuthorizationTTL {
		errs = append(errs, errors.New("service_units.authorization_ttl must be between 5s and 60s"))
	}
	return errors.Join(errs...)
}
