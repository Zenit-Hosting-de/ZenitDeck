package systemd

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Limits for parameters coming from the panel.
const (
	MaxUnitNameLen = 256
	MaxPatterns    = 32
	MaxStates      = 16
)

// AllowedSuffixes are the unit types the panel may see and control.
var AllowedSuffixes = []string{".service", ".socket", ".timer", ".target", ".mount", ".path"}

var (
	// prefix[@instance].suffix; systemd escapes other characters as \xNN in
	// instances and mount/path unit names, so a backslash is allowed there.
	// The first character must not be '-' or '.' (never looks like an option).
	unitNameRe = regexp.MustCompile(`^[A-Za-z0-9_:][A-Za-z0-9_:.\\-]*(@[A-Za-z0-9_:.\\-]*)?\.(service|socket|timer|target|mount|path)$`)
	// Glob patterns additionally allow * ? [ ] !.
	patternRe = regexp.MustCompile(`^[A-Za-z0-9_:*?\[][A-Za-z0-9_:.\\@*?\[\]!-]*$`)
	stateRe   = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)
)

// ValidateUnitName checks a full unit name (templates with instance allowed,
// e.g. "getty@tty1.service"; bare templates "foo@.service" are accepted too,
// systemd rejects starting them).
func ValidateUnitName(name string) error {
	if name == "" {
		return errors.New("empty unit name")
	}
	if len(name) > MaxUnitNameLen {
		return fmt.Errorf("unit name longer than %d characters", MaxUnitNameLen)
	}
	if !unitNameRe.MatchString(name) {
		return fmt.Errorf("invalid unit name %q (allowed types: %s)", name, strings.Join(AllowedSuffixes, " "))
	}
	return nil
}

// HasAllowedSuffix reports whether name ends in one of AllowedSuffixes.
func HasAllowedSuffix(name string) bool {
	for _, s := range AllowedSuffixes {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// blockedTargets are systemd target units that power off, reboot, halt, sleep
// or drop the host into a rescue/emergency shell. Control operations on these
// targets are always refused regardless of protected_units.
var blockedTargets = map[string]struct{}{
	"poweroff.target":               {},
	"halt.target":                   {},
	"reboot.target":                 {},
	"kexec.target":                  {},
	"rescue.target":                 {},
	"emergency.target":              {},
	"ctrl-alt-del.target":           {},
	"shutdown.target":               {},
	"exit.target":                   {},
	"suspend.target":                {},
	"hibernate.target":              {},
	"hybrid-sleep.target":           {},
	"suspend-then-hibernate.target": {},
	"sleep.target":                  {},
}

// blockedServices are backing systemd service units that power off, reboot,
// halt, sleep or drop the host into a rescue/emergency shell. Control
// operations on these units are always refused regardless of protected_units.
var blockedServices = map[string]struct{}{
	"systemd-poweroff.service":               {},
	"systemd-halt.service":                   {},
	"systemd-reboot.service":                 {},
	"systemd-kexec.service":                  {},
	"systemd-soft-reboot.service":            {},
	"systemd-suspend.service":                {},
	"systemd-hibernate.service":              {},
	"systemd-hybrid-sleep.service":           {},
	"systemd-suspend-then-hibernate.service": {},
	"rescue.service":                         {},
	"emergency.service":                      {},
}

// IsBlockedTarget reports whether name refers to a dangerous systemd target or
// backing service unit that must never be controlled through the agent.
// Comparison is case-insensitive and treats bare names without a suffix as
// ".target" (or ".service" when matching a blocked service name).
func IsBlockedTarget(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	if !strings.Contains(n, ".") {
		if _, ok := blockedServices[n+".service"]; ok {
			return true
		}
		n += ".target"
	}
	if _, ok := blockedTargets[n]; ok {
		return true
	}
	_, ok := blockedServices[n]
	return ok
}

func isTargetOrServiceUnit(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return strings.HasSuffix(n, ".target") || strings.HasSuffix(n, ".service")
}

// ValidatePatterns checks ListUnits glob patterns.
func ValidatePatterns(patterns []string) error {
	if len(patterns) > MaxPatterns {
		return fmt.Errorf("at most %d patterns", MaxPatterns)
	}
	for _, p := range patterns {
		if p == "" || len(p) > MaxUnitNameLen || !patternRe.MatchString(p) {
			return fmt.Errorf("invalid pattern %q", p)
		}
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("invalid pattern %q: %w", p, err)
		}
	}
	return nil
}

// ValidateStates checks ListUnits state filters.
func ValidateStates(states []string) error {
	if len(states) > MaxStates {
		return fmt.Errorf("at most %d states", MaxStates)
	}
	for _, s := range states {
		if !stateRe.MatchString(s) {
			return fmt.Errorf("invalid state %q", s)
		}
	}
	return nil
}
