package playbooks

import (
	"errors"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is a JSON duration ("30m").
type Duration = jobs.Duration

// Config is the "playbooks" section of the panel configuration (JSON).
type Config struct {
	// PlanTTL: how long a plan can be run after PlanPlaybook.
	PlanTTL Duration `json:"plan_ttl"`
	// PlanRetention: expired plans are deleted after this time.
	PlanRetention Duration `json:"plan_retention"`
	// MaintenanceInterval: plan expiry and run status sync.
	MaintenanceInterval Duration `json:"maintenance_interval"`
	// MaxPlaybooks bounds the number of user defined playbooks.
	MaxPlaybooks int `json:"max_playbooks"`
	// MaxServers bounds the servers of one plan.
	MaxServers int `json:"max_servers"`
	// ActionTimeout bounds one agent action of a step.
	ActionTimeout Duration `json:"action_timeout"`
	// MaxResultBytes bounds the stored result of one step.
	MaxResultBytes int `json:"max_result_bytes"`
	// MaxDefinitionBytes, MaxSteps, MaxParameters bound a definition.
	MaxDefinitionBytes int `json:"max_definition_bytes"`
	MaxSteps           int `json:"max_steps"`
	MaxParameters      int `json:"max_parameters"`
	// FirewallRollbackAfter is the default rollback timer of firewall steps.
	FirewallRollbackAfter Duration `json:"firewall_rollback_after"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	lim := DefaultLimits()
	return Config{
		PlanTTL:               Duration{Duration: 30 * time.Minute},
		PlanRetention:         Duration{Duration: 24 * time.Hour},
		MaintenanceInterval:   Duration{Duration: time.Minute},
		MaxPlaybooks:          200,
		MaxServers:            500,
		ActionTimeout:         Duration{Duration: 5 * time.Minute},
		MaxResultBytes:        16 << 10,
		MaxDefinitionBytes:    lim.MaxDefinitionBytes,
		MaxSteps:              lim.MaxSteps,
		MaxParameters:         lim.MaxParameters,
		FirewallRollbackAfter: Duration{Duration: 60 * time.Second},
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	switch {
	case c.PlanTTL.Duration < time.Minute || c.PlanTTL.Duration > 24*time.Hour:
		return errors.New("playbooks.plan_ttl must be between 1m and 24h")
	case c.PlanRetention.Duration < 0:
		return errors.New("playbooks.plan_retention must not be negative")
	case c.MaintenanceInterval.Duration < time.Second:
		return errors.New("playbooks.maintenance_interval must be at least 1s")
	case c.MaxPlaybooks < 1:
		return errors.New("playbooks.max_playbooks must be positive")
	case c.MaxServers < 1:
		return errors.New("playbooks.max_servers must be positive")
	case c.ActionTimeout.Duration < 5*time.Second:
		return errors.New("playbooks.action_timeout must be at least 5s")
	case c.MaxResultBytes < 1024:
		return errors.New("playbooks.max_result_bytes must be at least 1024")
	case c.MaxDefinitionBytes < 1024 || c.MaxDefinitionBytes > 4<<20:
		return errors.New("playbooks.max_definition_bytes must be between 1024 and 4194304")
	case c.MaxSteps < 1 || c.MaxSteps > 256:
		return errors.New("playbooks.max_steps must be between 1 and 256")
	case c.MaxParameters < 0 || c.MaxParameters > 128:
		return errors.New("playbooks.max_parameters must be between 0 and 128")
	case c.FirewallRollbackAfter.Duration < 10*time.Second || c.FirewallRollbackAfter.Duration > time.Hour:
		return errors.New("playbooks.firewall_rollback_after must be between 10s and 1h")
	}
	return nil
}

// Limits returns the definition limits of the configuration.
func (c Config) Limits() Limits {
	l := DefaultLimits()
	l.MaxDefinitionBytes, l.MaxSteps, l.MaxParameters = c.MaxDefinitionBytes, c.MaxSteps, c.MaxParameters
	return l
}
