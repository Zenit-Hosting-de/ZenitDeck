package serviceunits

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Parameter limits; they mirror the agent's validation (agent/internal/systemd
// and agent/internal/journal) so that invalid requests fail early with
// InvalidArgument. The agent validates again (SECURITY.md 4.3).
const (
	MaxUnitNameLen = 256
	MaxPatterns    = 32
	MaxStates      = 16
	MaxGrepLen     = 256
	MaxCursorLen   = 1024
	MaxPriority    = 7
)

var (
	// prefix[@instance].suffix; the first character never looks like an option.
	unitNameRe = regexp.MustCompile(`^[A-Za-z0-9_:][A-Za-z0-9_:.\\-]*(@[A-Za-z0-9_:.\\-]*)?\.(service|socket|timer|target|mount|path)$`)
	patternRe  = regexp.MustCompile(`^[A-Za-z0-9_:*?\[][A-Za-z0-9_:.\\@*?\[\]!-]*$`)
	stateRe    = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)
	cursorRe   = regexp.MustCompile(`^[A-Za-z0-9=;_]+$`)
)

// ValidateUnitName checks a full unit name such as "nginx.service" or
// "getty@tty1.service".
func ValidateUnitName(name string) error {
	if name == "" {
		return errors.New("unit name is required")
	}
	if len(name) > MaxUnitNameLen {
		return fmt.Errorf("unit name longer than %d characters", MaxUnitNameLen)
	}
	if !unitNameRe.MatchString(name) {
		return errors.New("invalid unit name (allowed types: .service .socket .timer .target .mount .path)")
	}
	return nil
}

// ValidatePatterns checks ListUnits glob patterns.
func ValidatePatterns(patterns []string) error {
	if len(patterns) > MaxPatterns {
		return fmt.Errorf("at most %d patterns", MaxPatterns)
	}
	for _, p := range patterns {
		if p == "" || len(p) > MaxUnitNameLen || !patternRe.MatchString(p) {
			return fmt.Errorf("invalid pattern %q", truncate(p, 64))
		}
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("invalid pattern %q", truncate(p, 64))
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
			return fmt.Errorf("invalid state %q", truncate(s, 64))
		}
	}
	return nil
}

// ValidateOperation checks a ControlUnit operation.
func ValidateOperation(op agentv1.UnitOperation) error {
	if op == agentv1.UnitOperation_UNIT_OPERATION_UNSPECIFIED {
		return errors.New("operation is required")
	}
	if _, ok := agentv1.UnitOperation_name[int32(op)]; !ok {
		return errors.New("unknown operation")
	}
	return nil
}

// validateJournalFilter checks the parameters shared by query and follow.
func validateJournalFilter(unit string, maxPrio *uint32, grep string) error {
	if unit != "" {
		if err := ValidateUnitName(unit); err != nil {
			return err
		}
	}
	if maxPrio != nil && *maxPrio > MaxPriority {
		return fmt.Errorf("max_priority must be between 0 and %d", MaxPriority)
	}
	if len(grep) > MaxGrepLen {
		return fmt.Errorf("grep longer than %d bytes", MaxGrepLen)
	}
	if !utf8.ValidString(grep) {
		return errors.New("grep is not valid UTF-8")
	}
	for _, r := range grep {
		if unicode.IsControl(r) {
			return errors.New("grep contains control characters")
		}
	}
	return nil
}

// validateCursor checks a journal cursor.
func validateCursor(c string) error {
	if c != "" && (len(c) > MaxCursorLen || !cursorRe.MatchString(c)) {
		return errors.New("invalid cursor")
	}
	return nil
}

// validateRange checks optional since/until timestamps.
func validateRange(since, until *timestamppb.Timestamp) error {
	if since != nil {
		if err := since.CheckValid(); err != nil {
			return errors.New("invalid since")
		}
	}
	if until != nil {
		if err := until.CheckValid(); err != nil {
			return errors.New("invalid until")
		}
	}
	if since != nil && until != nil && until.AsTime().Before(since.AsTime()) {
		return errors.New("until is before since")
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
