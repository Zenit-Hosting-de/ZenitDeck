// Package terminal implements the web terminal on the agent (Phase 1 step 7,
// docs/ARCHITECTURE.md 3.5, docs/SECURITY.md 4.3): an interactive login shell
// in a PTY, authorized by a signed TerminalOpen action and served over a data
// stream with purpose STREAM_PURPOSE_TERMINAL.
//
// Two handlers are provided:
//
//   - ActionHandler is registered with the actions.Dispatcher under
//     "terminal_open". It gives the verification pipeline the policy
//     capability ("terminal") and the parameter validation. Sent as a plain
//     action, execution fails (stream only).
//   - StreamHandler is registered with the streams.Manager for
//     STREAM_PURPOSE_TERMINAL. It resolves the login user again (the account
//     database may have changed), starts the shell and pumps data.
//
// Security properties:
//
//   - login_user must be in the local policy allowlist (policy.terminal_users,
//     default ["root"]) and exist in /etc/passwd; the shell must be listed in
//     /etc/shells. The panel cannot change the allowlist.
//   - The shell runs with the user's uid, primary gid and supplementary
//     groups (from /etc/group), in a new session with the PTY as controlling
//     terminal, with a minimal environment (HOME, USER, LOGNAME, SHELL, PATH,
//     TERM and the validated LANG/LC_* values). No command line is ever built
//     from request data.
//   - Sessions end on shell exit, panel close, idle timeout (no input from
//     the panel) or maximum duration. The whole process group gets SIGHUP and,
//     after a grace period, SIGKILL.
//
// Recording (asciicast) and auditing happen on the panel.
package terminal

import "github.com/zenit-hosting-de/zenitdeck/agent/internal/terminal/termconfig"

// Config is the "terminal" part of the agent's services configuration
// (agent.json "services.terminal"); see package termconfig.
type Config = termconfig.Config

// Defaults (see package termconfig).
const (
	DefaultTerm               = termconfig.DefaultTerm
	DefaultIdleTimeoutSeconds = termconfig.DefaultIdleTimeoutSeconds
	DefaultMaxDurationSeconds = termconfig.DefaultMaxDurationSeconds
	DefaultKillGraceSeconds   = termconfig.DefaultKillGraceSeconds
	DefaultOutputChunkBytes   = termconfig.DefaultOutputChunkBytes
	DefaultFlushMillis        = termconfig.DefaultFlushMillis
	DefaultPath               = termconfig.DefaultPath
	DefaultPasswdFile         = termconfig.DefaultPasswdFile
	DefaultGroupFile          = termconfig.DefaultGroupFile
	DefaultShellsFile         = termconfig.DefaultShellsFile
	DefaultProcDir            = termconfig.DefaultProcDir
	DefaultLoginUser          = termconfig.DefaultLoginUser
	DefaultCols               = termconfig.DefaultCols
	DefaultRows               = termconfig.DefaultRows
	MaxDimension              = termconfig.MaxDimension
)

// DefaultAllowedUsers is the default of policy.terminal_users.
func DefaultAllowedUsers() []string { return termconfig.DefaultAllowedUsers() }

// ValidateAllowedUsers checks the policy allowlist (policy.terminal_users).
// An empty list is valid and denies every terminal.
func ValidateAllowedUsers(users []string) error { return termconfig.ValidateAllowedUsers(users) }
