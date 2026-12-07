package updates

import (
	"errors"
	"fmt"
	"time"
	"unicode"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is the JSON duration type shared with the job engine ("15m").
type Duration = jobs.Duration

// Config configures package updates. It is meant to be embedded into the panel
// configuration as "updates": {...}; missing fields keep DefaultConfig values.
type Config struct {
	// PeriodicRefresh enables the background refresh of all online servers.
	PeriodicRefresh bool `json:"periodic_refresh"`
	// RefreshInterval is the target age of the cached update state.
	RefreshInterval Duration `json:"refresh_interval"`
	// RefreshCheckInterval is how often the scheduler looks for due servers.
	RefreshCheckInterval Duration `json:"refresh_check_interval"`
	// RefreshStagger spreads the refresh jobs of one scheduler run randomly over
	// this window, so that not all servers hit their mirrors at once.
	RefreshStagger Duration `json:"refresh_stagger"`
	// MaxRefreshesPerCheck bounds the jobs enqueued per scheduler run.
	MaxRefreshesPerCheck int `json:"max_refreshes_per_check"`

	// RefreshTimeout bounds the metadata refresh on the agent.
	RefreshTimeout Duration `json:"refresh_timeout"`
	// UpgradeTimeout is the execution timeout requested from the agent for an
	// upgrade (the agent caps it at its own maximum).
	UpgradeTimeout Duration `json:"upgrade_timeout"`
	// ActionTimeout bounds short agent actions (list, reboot status, reboot).
	ActionTimeout Duration `json:"action_timeout"`

	// BusyRetryDelay and BusyMaxAttempts: install/reboot jobs that find another
	// package operation running on the server wait and retry.
	BusyRetryDelay  Duration `json:"busy_retry_delay"`
	BusyMaxAttempts int      `json:"busy_max_attempts"`

	// RebootDelay is the delay used when a reboot is triggered by an install job
	// or requested with delay_seconds = 0.
	RebootDelay Duration `json:"reboot_delay"`
	// MaxRebootDelay bounds delay_seconds of RebootServer (agent maximum 1h).
	MaxRebootDelay Duration `json:"max_reboot_delay"`
	// RebootMessage is the wall message shown on the server.
	RebootMessage string `json:"reboot_message"`
	// ReconnectTimeout is how long to wait for the agent after a reboot
	// (counted from the scheduled reboot time).
	ReconnectTimeout Duration `json:"reconnect_timeout"`
	// ReconnectPollInterval is the polling interval of the reconnect check.
	ReconnectPollInterval Duration `json:"reconnect_poll_interval"`
	// HookTimeout bounds each pre/post reboot hook.
	HookTimeout Duration `json:"hook_timeout"`

	// MaxScheduleAhead bounds schedule_at of InstallUpdates.
	MaxScheduleAhead Duration `json:"max_schedule_ahead"`
	// ScheduleSkew tolerates schedule_at slightly in the past (client clocks).
	ScheduleSkew Duration `json:"schedule_skew"`
	// MaxNames bounds the package names of INSTALL_MODE_NAMES (agent max 500).
	MaxNames int `json:"max_names"`
	// MaxStoredUpdates bounds the stored package list per server.
	MaxStoredUpdates int `json:"max_stored_updates"`
	// MaxServersPerRequest bounds server_ids of ListUpdates.
	MaxServersPerRequest int `json:"max_servers_per_request"`
	// InstallRebootRequiresAdmin: InstallUpdates with a reboot policy other
	// than NEVER requires the admin role and a fresh second factor, like
	// RebootServer. Disable to let operators schedule reboots with updates.
	InstallRebootRequiresAdmin bool `json:"install_reboot_requires_admin"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		PeriodicRefresh:            true,
		RefreshInterval:            Duration{Duration: 6 * time.Hour},
		RefreshCheckInterval:       Duration{Duration: 5 * time.Minute},
		RefreshStagger:             Duration{Duration: 10 * time.Minute},
		MaxRefreshesPerCheck:       200,
		RefreshTimeout:             Duration{Duration: 10 * time.Minute},
		UpgradeTimeout:             Duration{Duration: 2 * time.Hour},
		ActionTimeout:              Duration{Duration: 2 * time.Minute},
		BusyRetryDelay:             Duration{Duration: time.Minute},
		BusyMaxAttempts:            30,
		RebootDelay:                Duration{Duration: 10 * time.Second},
		MaxRebootDelay:             Duration{Duration: time.Hour},
		RebootMessage:              "ZenitDeck: system reboot",
		ReconnectTimeout:           Duration{Duration: 15 * time.Minute},
		ReconnectPollInterval:      Duration{Duration: 5 * time.Second},
		HookTimeout:                Duration{Duration: 30 * time.Minute},
		MaxScheduleAhead:           Duration{Duration: 90 * 24 * time.Hour},
		ScheduleSkew:               Duration{Duration: 2 * time.Minute},
		MaxNames:                   500,
		MaxStoredUpdates:           5000,
		MaxServersPerRequest:       1000,
		InstallRebootRequiresAdmin: true,
	}
}

// Agent limits (packages.proto).
const (
	agentMinRebootDelay = 5 * time.Second
	agentMaxRebootDelay = time.Hour
	agentMaxNames       = 500
	maxRebootMessage    = 200
)

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	pos := func(name string, d Duration, minimum time.Duration) {
		if d.Duration < minimum {
			errs = append(errs, fmt.Errorf("updates.%s must be at least %s", name, minimum))
		}
	}
	pos("refresh_interval", c.RefreshInterval, 5*time.Minute)
	pos("refresh_check_interval", c.RefreshCheckInterval, time.Second)
	if c.RefreshStagger.Duration < 0 || c.RefreshStagger.Duration > c.RefreshInterval.Duration {
		errs = append(errs, errors.New("updates.refresh_stagger must be between 0 and refresh_interval"))
	}
	if c.MaxRefreshesPerCheck < 1 {
		errs = append(errs, errors.New("updates.max_refreshes_per_check must be positive"))
	}
	pos("refresh_timeout", c.RefreshTimeout, 10*time.Second)
	pos("upgrade_timeout", c.UpgradeTimeout, time.Minute)
	pos("action_timeout", c.ActionTimeout, time.Second)
	pos("busy_retry_delay", c.BusyRetryDelay, time.Second)
	if c.BusyMaxAttempts < 1 || c.BusyMaxAttempts > 100 {
		errs = append(errs, errors.New("updates.busy_max_attempts must be between 1 and 100"))
	}
	if c.RebootDelay.Duration < agentMinRebootDelay || c.RebootDelay.Duration > c.MaxRebootDelay.Duration {
		errs = append(errs, fmt.Errorf("updates.reboot_delay must be between %s and max_reboot_delay", agentMinRebootDelay))
	}
	if c.MaxRebootDelay.Duration > agentMaxRebootDelay {
		errs = append(errs, fmt.Errorf("updates.max_reboot_delay must not exceed %s", agentMaxRebootDelay))
	}
	if len(c.RebootMessage) > maxRebootMessage {
		errs = append(errs, fmt.Errorf("updates.reboot_message must be at most %d characters", maxRebootMessage))
	}
	for _, r := range c.RebootMessage {
		if !unicode.IsPrint(r) {
			errs = append(errs, errors.New("updates.reboot_message must only contain printable characters"))
			break
		}
	}
	pos("reconnect_timeout", c.ReconnectTimeout, 30*time.Second)
	pos("reconnect_poll_interval", c.ReconnectPollInterval, 10*time.Millisecond)
	pos("hook_timeout", c.HookTimeout, time.Second)
	pos("max_schedule_ahead", c.MaxScheduleAhead, time.Hour)
	if c.ScheduleSkew.Duration < 0 || c.ScheduleSkew.Duration > time.Hour {
		errs = append(errs, errors.New("updates.schedule_skew must be between 0 and 1h"))
	}
	if c.MaxNames < 1 || c.MaxNames > agentMaxNames {
		errs = append(errs, fmt.Errorf("updates.max_names must be between 1 and %d", agentMaxNames))
	}
	if c.MaxStoredUpdates < 1 || c.MaxStoredUpdates > 100000 {
		errs = append(errs, errors.New("updates.max_stored_updates must be between 1 and 100000"))
	}
	if c.MaxServersPerRequest < 1 {
		errs = append(errs, errors.New("updates.max_servers_per_request must be positive"))
	}
	return errors.Join(errs...)
}

// rebootWait is the longest a job waits around a reboot: the reboot delay,
// the reconnect of the agent and the reboot hooks before and after.
func (c Config) rebootWait() time.Duration {
	return c.ReconnectTimeout.Duration + c.MaxRebootDelay.Duration + 2*c.HookTimeout.Duration
}

// InstallJobTimeout is the timeout of an updates.install job (upgrade, the
// agent actions around it and an optional reboot).
func (c Config) InstallJobTimeout() time.Duration {
	return c.UpgradeTimeout.Duration + 4*c.ActionTimeout.Duration + c.rebootWait()
}

// RebootJobTimeout is the timeout of an updates.reboot job.
func (c Config) RebootJobTimeout() time.Duration {
	return 4*c.ActionTimeout.Duration + c.rebootWait()
}
