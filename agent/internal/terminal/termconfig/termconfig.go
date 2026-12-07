// Package termconfig holds the configuration of the agent web terminal
// (agent.json "services.terminal" and policy.terminal_users). It is separate
// from package terminal so that the agent configuration package can embed it
// without an import cycle (terminal imports config for its capability).
package termconfig

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"
)

// Config is the "terminal" part of the agent's services configuration
// (agent.json "services.terminal"). Zero values take the defaults.
type Config struct {
	// IdleTimeoutSeconds ends a session without input from the panel
	// (keystrokes or resize) for this long.
	IdleTimeoutSeconds int `json:"idle_timeout_seconds,omitempty"`
	// MaxDurationSeconds ends every session after this long.
	MaxDurationSeconds int `json:"max_duration_seconds,omitempty"`
	// KillGraceSeconds is the time between SIGHUP and SIGKILL to the
	// session's process group on close.
	KillGraceSeconds int `json:"kill_grace_seconds,omitempty"`
	// OutputChunkBytes is the maximum size of one StreamData frame.
	OutputChunkBytes int `json:"output_chunk_bytes,omitempty"`
	// FlushMillis is how long PTY output is collected before it is sent.
	FlushMillis int `json:"flush_millis,omitempty"`
	// Path is the PATH of the shell.
	Path string `json:"path,omitempty"`
	// DefaultTerm is TERM if the request does not set it.
	DefaultTerm string `json:"default_term,omitempty"`
	// PasswdFile, GroupFile and ShellsFile are the account databases
	// (overridable for tests).
	PasswdFile string `json:"passwd_file,omitempty"`
	GroupFile  string `json:"group_file,omitempty"`
	ShellsFile string `json:"shells_file,omitempty"`
	// ProcDir is the proc file system, used to find all processes of a
	// terminal session when it is closed.
	ProcDir string `json:"proc_dir,omitempty"`
}

// Defaults.
const (
	DefaultIdleTimeoutSeconds = 900
	DefaultMaxDurationSeconds = 4 * 3600
	DefaultKillGraceSeconds   = 2
	DefaultOutputChunkBytes   = 32 * 1024
	DefaultFlushMillis        = 20
	DefaultPath               = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	DefaultTerm               = "xterm-256color"
	DefaultPasswdFile         = "/etc/passwd"
	DefaultGroupFile          = "/etc/group"
	DefaultShellsFile         = "/etc/shells"
	DefaultProcDir            = "/proc"
	// DefaultLoginUser is used when TerminalOpen.login_user is empty.
	DefaultLoginUser = "root"
	// DefaultCols and DefaultRows are used when TerminalOpen.cols/rows are 0.
	DefaultCols = 80
	DefaultRows = 24
	// MaxDimension bounds cols and rows.
	MaxDimension = 1000
)

// DefaultAllowedUsers is the default of policy.terminal_users.
func DefaultAllowedUsers() []string { return []string{DefaultLoginUser} }

// WithDefaults fills zero values with defaults.
func (c Config) WithDefaults() Config {
	setInt := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	setStr := func(v *string, d string) {
		if *v == "" {
			*v = d
		}
	}
	setInt(&c.IdleTimeoutSeconds, DefaultIdleTimeoutSeconds)
	setInt(&c.MaxDurationSeconds, DefaultMaxDurationSeconds)
	setInt(&c.KillGraceSeconds, DefaultKillGraceSeconds)
	setInt(&c.OutputChunkBytes, DefaultOutputChunkBytes)
	setInt(&c.FlushMillis, DefaultFlushMillis)
	setStr(&c.Path, DefaultPath)
	setStr(&c.DefaultTerm, DefaultTerm)
	setStr(&c.PasswdFile, DefaultPasswdFile)
	setStr(&c.GroupFile, DefaultGroupFile)
	setStr(&c.ShellsFile, DefaultShellsFile)
	setStr(&c.ProcDir, DefaultProcDir)
	return c
}

// Validate checks the configuration (after WithDefaults).
func (c Config) Validate() error {
	var errs []error
	if c.IdleTimeoutSeconds < 10 || c.IdleTimeoutSeconds > 86400 {
		errs = append(errs, errors.New("idle_timeout_seconds: must be between 10 and 86400"))
	}
	if c.MaxDurationSeconds < 60 || c.MaxDurationSeconds > 7*86400 {
		errs = append(errs, errors.New("max_duration_seconds: must be between 60 and 604800"))
	}
	if c.KillGraceSeconds < 1 || c.KillGraceSeconds > 60 {
		errs = append(errs, errors.New("kill_grace_seconds: must be between 1 and 60"))
	}
	if c.OutputChunkBytes < 1024 || c.OutputChunkBytes > 1024*1024 {
		errs = append(errs, errors.New("output_chunk_bytes: must be between 1024 and 1048576"))
	}
	if c.FlushMillis < 1 || c.FlushMillis > 1000 {
		errs = append(errs, errors.New("flush_millis: must be between 1 and 1000"))
	}
	if !pathListRe.MatchString(c.Path) {
		errs = append(errs, errors.New("path: must be a colon separated list of absolute paths"))
	}
	if !envValueRe.MatchString(c.DefaultTerm) {
		errs = append(errs, errors.New("default_term: invalid value"))
	}
	for name, p := range map[string]string{"passwd_file": c.PasswdFile, "group_file": c.GroupFile, "shells_file": c.ShellsFile, "proc_dir": c.ProcDir} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			errs = append(errs, errors.New(name+": must be an absolute, clean path"))
		}
	}
	return errors.Join(errs...)
}

// IdleTimeout returns idle_timeout_seconds as a duration.
func (c Config) IdleTimeout() time.Duration { return time.Duration(c.IdleTimeoutSeconds) * time.Second }

// MaxDuration returns max_duration_seconds as a duration.
func (c Config) MaxDuration() time.Duration { return time.Duration(c.MaxDurationSeconds) * time.Second }

// KillGrace returns kill_grace_seconds as a duration.
func (c Config) KillGrace() time.Duration { return time.Duration(c.KillGraceSeconds) * time.Second }

// FlushDelay returns flush_millis as a duration.
func (c Config) FlushDelay() time.Duration { return time.Duration(c.FlushMillis) * time.Millisecond }

var (
	// userNameRe follows the useradd defaults (NAME_REGEX) without the
	// trailing "$" for machine accounts.
	userNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	envValueRe = regexp.MustCompile(`^[A-Za-z0-9._@:+=-]{1,128}$`)
	pathListRe = regexp.MustCompile(`^/[A-Za-z0-9._/-]*(:/[A-Za-z0-9._/-]*)*$`)
)

// ValidUserName reports whether s is a valid local user name.
func ValidUserName(s string) bool { return userNameRe.MatchString(s) }

// ValidEnvValue reports whether s is an allowed TERM/LANG/LC_* value.
func ValidEnvValue(s string) bool { return envValueRe.MatchString(s) }

// ValidateAllowedUsers checks the policy allowlist (policy.terminal_users).
// An empty list is valid and denies every terminal.
func ValidateAllowedUsers(users []string) error {
	var errs []error
	for i, u := range users {
		if !userNameRe.MatchString(u) {
			errs = append(errs, fmt.Errorf("policy.terminal_users[%d]: %q is not a valid user name", i, u))
		}
	}
	return errors.Join(errs...)
}
