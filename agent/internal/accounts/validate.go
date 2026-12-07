package accounts

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var nameRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// ValidateName checks a user or group name against ^[a-z_][a-z0-9_-]{0,31}$.
func ValidateName(n string) error {
	if !nameRe.MatchString(n) {
		return fmt.Errorf("invalid name %q (must match %s)", n, nameRe.String())
	}
	return nil
}

func validateNames(field string, names []string, limit int) error {
	if len(names) > limit {
		return fmt.Errorf("%s: at most %d entries", field, limit)
	}
	seen := map[string]bool{}
	for _, n := range names {
		if err := ValidateName(n); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		if seen[n] {
			return fmt.Errorf("%s: duplicate %q", field, n)
		}
		seen[n] = true
	}
	return nil
}

// MaxGroups bounds group lists in actions.
const MaxGroups = 64

// MaxCommentBytes bounds GECOS comments and key comments.
const MaxCommentBytes = 256

func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == ' ' || r == ' ' {
			return false
		}
	}
	return true
}

// ValidateComment checks a GECOS comment: printable UTF-8, no ':', at most
// MaxCommentBytes bytes.
func ValidateComment(c string) error {
	if len(c) > MaxCommentBytes {
		return fmt.Errorf("comment longer than %d bytes", MaxCommentBytes)
	}
	if !printable(c) || strings.Contains(c, ":") {
		return errors.New("comment must be printable and must not contain ':'")
	}
	return nil
}

// ValidateExpireDate checks "YYYY-MM-DD" ("" is valid and means no expiry).
func ValidateExpireDate(d string) error {
	if d == "" {
		return nil
	}
	t, err := time.Parse("2006-01-02", d)
	if err != nil || t.Format("2006-01-02") != d {
		return fmt.Errorf("invalid expire date %q (YYYY-MM-DD)", d)
	}
	if t.Year() < 1970 || t.Year() > 9999 {
		return fmt.Errorf("expire date %q out of range", d)
	}
	return nil
}

func validatePath(field, p string) error {
	if len(p) > 4096 || !filepath.IsAbs(p) || filepath.Clean(p) != p || !printable(p) ||
		strings.ContainsAny(p, ": \t,=\\\"'") {
		return fmt.Errorf("%s: %q must be an absolute, clean path without blanks or special characters", field, p)
	}
	return nil
}

// validateHome checks a home directory: absolute, clean and strictly below
// one of the configured home roots.
func validateHome(home string, roots []string) error {
	if err := validatePath("home", home); err != nil {
		return err
	}
	for _, r := range roots {
		if rel, err := filepath.Rel(r, home); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return nil
		}
	}
	return fmt.Errorf("home %q is not below an allowed home root (%s)", home, strings.Join(roots, ", "))
}

var sudoCmdRe = regexp.MustCompile(`^/[A-Za-z0-9/._+@=-]*( [A-Za-z0-9/._+@=-]+)*$`)

// Limits of SetSudo.commands.
const (
	MaxSudoCommands     = 64
	MaxSudoCommandBytes = 256
)

// ValidateSudoCommand checks one restricted sudo command: an absolute,
// clean program path followed by optional arguments, single spaces, and only
// characters without special meaning in sudoers (no wildcards, ',', ':',
// '\\', '"', '!', '#').
func ValidateSudoCommand(c string) error {
	if len(c) == 0 || len(c) > MaxSudoCommandBytes || !sudoCmdRe.MatchString(c) {
		return fmt.Errorf("invalid sudo command %q", c)
	}
	prog, _, _ := strings.Cut(c, " ")
	if filepath.Clean(prog) != prog || strings.HasSuffix(prog, "/") {
		return fmt.Errorf("invalid sudo command %q: program path must be clean", c)
	}
	return nil
}

// ValidateSudoCommands checks the command list of SetSudo.
func ValidateSudoCommands(cmds []string) error {
	if len(cmds) > MaxSudoCommands {
		return fmt.Errorf("at most %d sudo commands", MaxSudoCommands)
	}
	seen := map[string]bool{}
	for _, c := range cmds {
		if err := ValidateSudoCommand(c); err != nil {
			return err
		}
		if seen[c] {
			return fmt.Errorf("duplicate sudo command %q", c)
		}
		seen[c] = true
	}
	return nil
}
