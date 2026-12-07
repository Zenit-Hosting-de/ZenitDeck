package terminal

import (
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/terminal/termconfig"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var (
	shellPathRe = regexp.MustCompile(`^/[A-Za-z0-9._+/-]{1,255}$`)
	envKeyRe    = regexp.MustCompile(`^(TERM|LANG|LC_[A-Z]{1,32})$`)
)

// MaxEnv bounds the number of TerminalOpen.env entries.
const MaxEnv = 16

// LoginUser returns the effective login user of t.
func LoginUser(t *agentv1.TerminalOpen) string {
	if t.GetLoginUser() == "" {
		return DefaultLoginUser
	}
	return t.GetLoginUser()
}

// ValidateOpen checks the TerminalOpen parameters that need no account
// database: dimensions, user name syntax and allowlist, shell syntax, env.
func ValidateOpen(t *agentv1.TerminalOpen, allowedUsers []string) error {
	if t == nil {
		return errors.New("missing terminal_open")
	}
	var errs []error
	if t.GetCols() > MaxDimension || t.GetRows() > MaxDimension {
		errs = append(errs, fmt.Errorf("cols/rows must be at most %d", MaxDimension))
	}
	user := LoginUser(t)
	switch {
	case !termconfig.ValidUserName(user):
		errs = append(errs, fmt.Errorf("login_user %q is not a valid user name", user))
	case !slices.Contains(allowedUsers, user):
		errs = append(errs, fmt.Errorf("login_user %q is not allowed by the local policy", user))
	}
	if s := t.GetShell(); s != "" && !shellPathRe.MatchString(s) {
		errs = append(errs, fmt.Errorf("shell %q is not a valid absolute path", s))
	}
	if len(t.GetEnv()) > MaxEnv {
		errs = append(errs, fmt.Errorf("at most %d env entries", MaxEnv))
	}
	keys := make([]string, 0, len(t.GetEnv()))
	for k := range t.GetEnv() {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !envKeyRe.MatchString(k) {
			errs = append(errs, fmt.Errorf("env %q not allowed (only TERM, LANG, LC_*)", k))
			continue
		}
		if !termconfig.ValidEnvValue(t.GetEnv()[k]) {
			errs = append(errs, fmt.Errorf("env %s: invalid value", k))
		}
	}
	return errors.Join(errs...)
}

// dims returns the effective window size of t.
func dims(t *agentv1.TerminalOpen) (cols, rows uint16) {
	cols, rows = DefaultCols, DefaultRows
	if t.GetCols() > 0 {
		cols = uint16(t.GetCols()) //nolint:gosec // bounded by ValidateOpen
	}
	if t.GetRows() > 0 {
		rows = uint16(t.GetRows()) //nolint:gosec // bounded by ValidateOpen
	}
	return cols, rows
}

// validResize reports whether a StreamResize is within bounds.
func validResize(r *agentv1.StreamResize) bool {
	return r.GetCols() >= 1 && r.GetCols() <= MaxDimension && r.GetRows() >= 1 && r.GetRows() <= MaxDimension
}
