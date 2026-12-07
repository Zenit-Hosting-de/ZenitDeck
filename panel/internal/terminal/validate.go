package terminal

import (
	"errors"
	"regexp"
)

// Terminal size limits (same as the agent's TerminalOpen checks).
const (
	DefaultCols = 80
	DefaultRows = 24
	MaxSize     = 1000
)

var (
	// loginUserRE is the agent's rule for TerminalOpen.login_user.
	loginUserRE = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	// envValueRE: printable ASCII without spaces, at most 128 bytes.
	envValueRE = regexp.MustCompile(`^[!-~]{1,128}$`)
)

// ValidateLoginUser checks a login user name. Empty means the agent default.
func ValidateLoginUser(u string) error {
	if u == "" || loginUserRE.MatchString(u) {
		return nil
	}
	return errors.New("login_user must match [a-z_][a-z0-9_.-]{0,31}")
}

// NormalizeSize applies the defaults (0 -> 80x24) and checks the limits.
func NormalizeSize(cols, rows uint32) (uint32, uint32, error) {
	if cols == 0 {
		cols = DefaultCols
	}
	if rows == 0 {
		rows = DefaultRows
	}
	if cols > MaxSize || rows > MaxSize {
		return 0, 0, errors.New("cols and rows must be between 1 and 1000")
	}
	return cols, rows, nil
}

// validResize checks a resize request from the browser (no defaults).
func validResize(cols, rows uint32) bool {
	return cols >= 1 && cols <= MaxSize && rows >= 1 && rows <= MaxSize
}
