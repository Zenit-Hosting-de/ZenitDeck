package pkgmgr

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// Config is the "packages" section of agent.json. Whether package actions
// are allowed at all is controlled by policy.packages.
//
//	"packages": {
//	  "manager": "auto",
//	  "exec_mode": "auto",
//	  "exec_timeout_minutes": 60,
//	  "max_exec_timeout_minutes": 240,
//	  "query_timeout_minutes": 10,
//	  "progress_interval_ms": 1000,
//	  "reboot_method": "auto",
//	  "reboot_check_interval_seconds": 900,
//	  "apt": {"full_upgrade": true, "use_unattended_upgrade": true, "lock_timeout_seconds": 120, "needrestart_mode": "l"},
//	  "dnf": {"security_minimal": true},
//	  "pacman": {"db_path": "/var/lib/zenitdeck/pacman-db"}
//	}
type Config struct {
	// Manager is "auto" (detect from /etc/os-release and binaries), "apt",
	// "dnf", "pacman" or "none" (package actions disabled).
	Manager string `json:"manager"`
	// ExecMode is "auto" (systemd-run when running as a systemd service),
	// "direct" or "systemd-run": how package manager commands are started.
	// systemd-run escapes the agent unit's sandbox (ProtectKernelModules),
	// which kernel package installation needs.
	ExecMode string `json:"exec_mode"`
	// ExecTimeoutMinutes is the default execution timeout of upgrades. The
	// signed envelope's expires_at only limits acceptance, not runtime.
	ExecTimeoutMinutes int `json:"exec_timeout_minutes"`
	// MaxExecTimeoutMinutes caps a timeout requested by the panel.
	MaxExecTimeoutMinutes int `json:"max_exec_timeout_minutes"`
	// QueryTimeoutMinutes bounds refresh, list and reboot-status operations.
	QueryTimeoutMinutes int `json:"query_timeout_minutes"`
	// ProgressIntervalMS is the minimum interval between two progress
	// messages; output lines in between are batched.
	ProgressIntervalMS int `json:"progress_interval_ms"`
	// RebootMethod is "auto" (systemd-run if present, else timer),
	// "systemd-run" (transient systemd timer, survives an agent restart) or
	// "timer" (in-process timer, then systemctl reboot).
	RebootMethod string `json:"reboot_method"`
	// RebootCheckIntervalSeconds is the interval at which the agent checks
	// whether a reboot is required and reports changes as reboot_required /
	// reboot_not_required events (only with policy.packages).
	RebootCheckIntervalSeconds int          `json:"reboot_check_interval_seconds"`
	APT                        APTConfig    `json:"apt"`
	DNF                        DNFConfig    `json:"dnf"`
	Pacman                     PacmanConfig `json:"pacman"`
}

// APTConfig configures the apt backend.
type APTConfig struct {
	// FullUpgrade uses "apt-get dist-upgrade" for mode ALL (installs new
	// dependencies such as new kernel ABI packages and may remove packages);
	// false uses "apt-get upgrade --with-new-pkgs".
	FullUpgrade bool `json:"full_upgrade"`
	// UseUnattendedUpgrade runs unattended-upgrade for mode SECURITY when it
	// is installed (it honors its own allowed-origins configuration).
	// Otherwise the security package names are upgraded explicitly.
	UseUnattendedUpgrade bool `json:"use_unattended_upgrade"`
	// LockTimeoutSeconds lets apt wait for the dpkg lock (DPkg::Lock::Timeout).
	LockTimeoutSeconds int `json:"lock_timeout_seconds"`
	// NeedrestartMode is passed as NEEDRESTART_MODE (Ubuntu's needrestart
	// hook): "l" only lists services using outdated libraries, "a" restarts
	// them automatically.
	NeedrestartMode string `json:"needrestart_mode"`
}

// DNFConfig configures the dnf backend.
type DNFConfig struct {
	// SecurityMinimal uses "dnf upgrade-minimal --security" for mode
	// SECURITY (smallest version fixing the advisories); false uses
	// "dnf upgrade --security".
	SecurityMinimal bool `json:"security_minimal"`
}

// PacmanConfig configures the pacman backend.
type PacmanConfig struct {
	// DBPath is the private copy of the sync databases (like checkupdates'
	// CHECKUPDATES_DB). The system databases are never synced on their own
	// because that would lead to partial upgrades.
	DBPath string `json:"db_path"`
}

// Defaults.
const (
	DefaultExecTimeoutMinutes    = 60
	DefaultMaxExecTimeoutMinutes = 240
	DefaultQueryTimeoutMinutes   = 10
	DefaultProgressIntervalMS    = 1000
	DefaultRebootCheckSeconds    = 900
	MinRebootCheckSeconds        = 60
	MaxRebootCheckSeconds        = 86400
	DefaultAPTLockTimeoutSeconds = 120
	DefaultPacmanDBPath          = "/var/lib/zenitdeck/pacman-db"
)

// Reboot methods.
const (
	RebootAuto       = "auto"
	RebootSystemdRun = "systemd-run"
	RebootTimer      = "timer"
)

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		Manager:                    "auto",
		ExecMode:                   ExecAuto,
		ExecTimeoutMinutes:         DefaultExecTimeoutMinutes,
		MaxExecTimeoutMinutes:      DefaultMaxExecTimeoutMinutes,
		QueryTimeoutMinutes:        DefaultQueryTimeoutMinutes,
		ProgressIntervalMS:         DefaultProgressIntervalMS,
		RebootMethod:               RebootAuto,
		RebootCheckIntervalSeconds: DefaultRebootCheckSeconds,
		APT:                        APTConfig{FullUpgrade: true, UseUnattendedUpgrade: true, LockTimeoutSeconds: DefaultAPTLockTimeoutSeconds, NeedrestartMode: "l"},
		DNF:                        DNFConfig{SecurityMinimal: true},
		Pacman:                     PacmanConfig{DBPath: DefaultPacmanDBPath},
	}
}

// Validate checks the configuration. Field names in errors are relative to
// the "packages" section.
func (c Config) Validate() error {
	var errs []error
	add := func(field string, err error) { errs = append(errs, fmt.Errorf("packages.%s: %w", field, err)) }
	switch c.Manager {
	case "auto", NameAPT, NameDNF, NamePacman, "none":
	default:
		add("manager", fmt.Errorf("unknown manager %q (auto, apt, dnf, pacman, none)", c.Manager))
	}
	switch c.ExecMode {
	case ExecAuto, ExecDirect, ExecSystemdRun:
	default:
		add("exec_mode", fmt.Errorf("unknown mode %q (auto, direct, systemd-run)", c.ExecMode))
	}
	if c.ExecTimeoutMinutes < 1 || c.ExecTimeoutMinutes > 24*60 {
		add("exec_timeout_minutes", errors.New("must be between 1 and 1440"))
	}
	if c.MaxExecTimeoutMinutes < c.ExecTimeoutMinutes || c.MaxExecTimeoutMinutes > 24*60 {
		add("max_exec_timeout_minutes", errors.New("must be between exec_timeout_minutes and 1440"))
	}
	if c.QueryTimeoutMinutes < 1 || c.QueryTimeoutMinutes > 120 {
		add("query_timeout_minutes", errors.New("must be between 1 and 120"))
	}
	if c.ProgressIntervalMS < 100 || c.ProgressIntervalMS > 60000 {
		add("progress_interval_ms", errors.New("must be between 100 and 60000"))
	}
	switch c.RebootMethod {
	case RebootAuto, RebootSystemdRun, RebootTimer:
	default:
		add("reboot_method", fmt.Errorf("unknown method %q (auto, systemd-run, timer)", c.RebootMethod))
	}
	if c.RebootCheckIntervalSeconds < MinRebootCheckSeconds || c.RebootCheckIntervalSeconds > MaxRebootCheckSeconds {
		add("reboot_check_interval_seconds", fmt.Errorf("must be between %d and %d", MinRebootCheckSeconds, MaxRebootCheckSeconds))
	}
	if c.APT.LockTimeoutSeconds < 0 || c.APT.LockTimeoutSeconds > 3600 {
		add("apt.lock_timeout_seconds", errors.New("must be between 0 and 3600"))
	}
	if c.APT.NeedrestartMode != "l" && c.APT.NeedrestartMode != "a" {
		add("apt.needrestart_mode", errors.New(`must be "l" (list) or "a" (automatic restart)`))
	}
	if p := c.Pacman.DBPath; !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
		add("pacman.db_path", fmt.Errorf("%q must be an absolute, clean path", p))
	}
	return errors.Join(errs...)
}

// ExecTimeout returns the execution timeout for a requested value in seconds
// (0 = default), capped at MaxExecTimeoutMinutes.
func (c Config) ExecTimeout(requestedSeconds uint32) time.Duration {
	d := time.Duration(c.ExecTimeoutMinutes) * time.Minute
	if requestedSeconds > 0 {
		d = time.Duration(requestedSeconds) * time.Second
	}
	if limit := time.Duration(c.MaxExecTimeoutMinutes) * time.Minute; d > limit {
		d = limit
	}
	return d
}

// QueryTimeout returns the timeout of non-upgrade operations.
func (c Config) QueryTimeout() time.Duration {
	return time.Duration(c.QueryTimeoutMinutes) * time.Minute
}

// RebootCheckInterval returns the interval of the reboot status watcher.
func (c Config) RebootCheckInterval() time.Duration {
	return time.Duration(c.RebootCheckIntervalSeconds) * time.Second
}

// ProgressInterval returns the progress batching interval.
func (c Config) ProgressInterval() time.Duration {
	return time.Duration(c.ProgressIntervalMS) * time.Millisecond
}
