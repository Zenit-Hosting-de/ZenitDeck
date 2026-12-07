package gameservers

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Config is the "gameservers" section of the panel configuration (JSON).
// Missing fields get the defaults of DefaultConfig (ApplyDefaults).
type Config struct {
	// Enabled switches the gameserver API and the console endpoint on.
	Enabled bool `json:"enabled"`
	// TemplateDir holds additional template JSON files (absolute path; the
	// same files must be installed on the agents, gameservers.template_dir).
	TemplateDir string `json:"template_dir"`
	// ActionTimeout bounds short agent actions (status, start/stop, settings,
	// console commands).
	ActionTimeout jobs.Duration `json:"action_timeout"`
	// InstallTimeout bounds an install / update / uninstall on the agent
	// (also the timeout of the job kinds). Must not be shorter than the
	// agent's gameservers.install_timeout_seconds.
	InstallTimeout jobs.Duration `json:"install_timeout"`
	// MaxInstancesPerServer limits the instances per server (the agent has
	// its own limit gameservers.max_instances).
	MaxInstancesPerServer int `json:"max_instances_per_server"`
	// RefreshConcurrency bounds parallel agent status queries of
	// ListInstances(refresh).
	RefreshConcurrency int `json:"refresh_concurrency"`

	UpdateCheck UpdateCheckConfig `json:"update_check"`
	Console     ConsoleConfig     `json:"console"`
}

// UpdateCheckConfig configures the gameservers.update_check job.
type UpdateCheckConfig struct {
	// Disabled switches the periodic check off (CheckGameUpdates still
	// works on demand).
	Disabled bool `json:"disabled"`
	// Interval of the periodic check.
	Interval jobs.Duration `json:"interval"`
	// Timeout bounds one job run.
	Timeout jobs.Duration `json:"timeout"`
}

// ConsoleConfig configures console commands and the live console WebSocket.
type ConsoleConfig struct {
	// MinRole for SendConsoleCommand and the live console ("operator" or
	// "admin").
	MinRole string `json:"min_role"`
	// MaxCommandBytes limits one command (the agent enforces its own
	// gameservers.max_command_bytes, default 512).
	MaxCommandBytes int `json:"max_command_bytes"`
	// TicketTTL is the validity of a console ticket.
	TicketTTL         jobs.Duration `json:"ticket_ttl"`
	MaxTickets        int           `json:"max_tickets"`
	MaxTicketsPerUser int           `json:"max_tickets_per_user"`
	// TailDefault / TailMax: journal lines replayed before following.
	TailDefault uint32 `json:"tail_default"`
	TailMax     uint32 `json:"tail_max"`
	// IdleTimeout (no input and no output) and MaxDuration end a console.
	IdleTimeout jobs.Duration `json:"idle_timeout"`
	MaxDuration jobs.Duration `json:"max_duration"`
	// MaxMessageBytes is the read limit of client WebSocket messages.
	MaxMessageBytes int `json:"max_message_bytes"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:               true,
		ActionTimeout:         jobs.Duration{Duration: time.Minute},
		InstallTimeout:        jobs.Duration{Duration: 70 * time.Minute},
		MaxInstancesPerServer: 32,
		RefreshConcurrency:    8,
		UpdateCheck: UpdateCheckConfig{
			Interval: jobs.Duration{Duration: 6 * time.Hour},
			Timeout:  jobs.Duration{Duration: time.Hour},
		},
		Console: ConsoleConfig{
			MinRole:           "operator",
			MaxCommandBytes:   512,
			TicketTTL:         jobs.Duration{Duration: 30 * time.Second},
			MaxTickets:        1000,
			MaxTicketsPerUser: 10,
			TailDefault:       200,
			TailMax:           1000,
			IdleTimeout:       jobs.Duration{Duration: 2 * time.Hour},
			MaxDuration:       jobs.Duration{Duration: 12 * time.Hour},
			MaxMessageBytes:   16 * 1024,
		},
	}
}

// ApplyDefaults fills zero values with the defaults.
func (c *Config) ApplyDefaults() {
	d := DefaultConfig()
	setDur(&c.UpdateCheck.Interval, d.UpdateCheck.Interval)
	setDur(&c.ActionTimeout, d.ActionTimeout)
	setDur(&c.InstallTimeout, d.InstallTimeout)
	setInt(&c.MaxInstancesPerServer, d.MaxInstancesPerServer)
	setInt(&c.RefreshConcurrency, d.RefreshConcurrency)
	setDur(&c.UpdateCheck.Timeout, d.UpdateCheck.Timeout)
	cc, dc := &c.Console, d.Console
	if cc.MinRole == "" {
		cc.MinRole = dc.MinRole
	}
	setInt(&cc.MaxCommandBytes, dc.MaxCommandBytes)
	setDur(&cc.TicketTTL, dc.TicketTTL)
	setInt(&cc.MaxTickets, dc.MaxTickets)
	setInt(&cc.MaxTicketsPerUser, dc.MaxTicketsPerUser)
	if cc.TailDefault == 0 {
		cc.TailDefault = dc.TailDefault
	}
	if cc.TailMax == 0 {
		cc.TailMax = dc.TailMax
	}
	setDur(&cc.IdleTimeout, dc.IdleTimeout)
	setDur(&cc.MaxDuration, dc.MaxDuration)
	setInt(&cc.MaxMessageBytes, dc.MaxMessageBytes)
}

func setDur(d *jobs.Duration, def jobs.Duration) {
	if d.Duration == 0 {
		*d = def
	}
}

func setInt(v *int, def int) {
	if *v == 0 {
		*v = def
	}
}

// Validate checks the configuration (after ApplyDefaults).
func (c Config) Validate() error {
	var errs []error
	pos := func(name string, d jobs.Duration, maxD time.Duration) {
		if d.Duration <= 0 || d.Duration > maxD {
			errs = append(errs, fmt.Errorf("gameservers.%s must be between 0 and %s", name, maxD))
		}
	}
	pos("action_timeout", c.ActionTimeout, 10*time.Minute)
	pos("install_timeout", c.InstallTimeout, 25*time.Hour)
	pos("update_check.timeout", c.UpdateCheck.Timeout, 12*time.Hour)
	pos("console.ticket_ttl", c.Console.TicketTTL, 5*time.Minute)
	pos("console.idle_timeout", c.Console.IdleTimeout, 48*time.Hour)
	pos("console.max_duration", c.Console.MaxDuration, 7*24*time.Hour)
	if c.UpdateCheck.Interval.Duration < 10*time.Minute || c.UpdateCheck.Interval.Duration > 30*24*time.Hour {
		errs = append(errs, errors.New("gameservers.update_check.interval must be between 10m and 720h"))
	}
	rng := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("gameservers.%s must be between %d and %d", name, lo, hi))
		}
	}
	rng("max_instances_per_server", c.MaxInstancesPerServer, 1, 1000)
	rng("refresh_concurrency", c.RefreshConcurrency, 1, 128)
	rng("console.max_command_bytes", c.Console.MaxCommandBytes, 16, 4096)
	rng("console.max_tickets", c.Console.MaxTickets, 1, 100000)
	rng("console.max_tickets_per_user", c.Console.MaxTicketsPerUser, 1, 1000)
	rng("console.tail_max", int(c.Console.TailMax), 1, 1000)
	rng("console.tail_default", int(c.Console.TailDefault), 0, int(c.Console.TailMax))
	rng("console.max_message_bytes", c.Console.MaxMessageBytes, 1024, 1<<20)
	if _, err := c.ConsoleMinRole(); err != nil {
		errs = append(errs, err)
	}
	if c.TemplateDir != "" && (!filepath.IsAbs(c.TemplateDir) || filepath.Clean(c.TemplateDir) != c.TemplateDir) {
		errs = append(errs, errors.New("gameservers.template_dir must be a clean absolute path"))
	}
	return errors.Join(errs...)
}

// ConsoleMinRole returns console.min_role as auth.Role.
func (c Config) ConsoleMinRole() (auth.Role, error) {
	switch c.Console.MinRole {
	case "operator":
		return auth.RoleOperator, nil
	case "admin":
		return auth.RoleAdmin, nil
	}
	return auth.RoleNone, fmt.Errorf("gameservers.console.min_role must be \"operator\" or \"admin\", got %q", c.Console.MinRole)
}
