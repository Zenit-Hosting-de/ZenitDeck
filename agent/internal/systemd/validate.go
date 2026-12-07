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
