package accounts

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// unixNameRe is the portable user/group name syntax accepted by ZenitDeck
// (useradd's default NAME_REGEX without the trailing '$' for machine accounts).
var unixNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// shellRe matches an absolute path of plain path segments.
var shellRe = regexp.MustCompile(`^(/[A-Za-z0-9._+-]+)+$`)

// ErrProtected is returned for users and groups protected by the configuration.
var ErrProtected = errors.New("protected by the panel configuration")

// MaxGECOSBytes bounds the GECOS comment.
const MaxGECOSBytes = 128

// ValidateUnixName checks a user or group name.
func ValidateUnixName(name string) error {
	if !unixNameRe.MatchString(name) {
		return fmt.Errorf("invalid name %q: must match ^[a-z_][a-z0-9_-]{0,31}$", truncate(name, 40))
	}
	return nil
}

// ValidateShell checks that shell is one of the allowed shells (empty = default).
func (c Config) ValidateShell(shell string) error {
	if shell == "" {
		return nil
	}
	if !slices.Contains(c.AllowedShells, shell) {
		return fmt.Errorf("shell %q is not allowed", truncate(shell, 64))
	}
	return nil
}

// ValidateGECOS checks a GECOS comment: printable, no ':' (passwd field
// separator), no control characters, at most MaxGECOSBytes.
func ValidateGECOS(s string) error {
	if len(s) > MaxGECOSBytes {
		return fmt.Errorf("comment longer than %d bytes", MaxGECOSBytes)
	}
	if !utf8.ValidString(s) {
		return errors.New("comment is not valid UTF-8")
	}
	for _, r := range s {
		if r == ':' || !unicode.IsPrint(r) {
			return errors.New("comment must be printable text without ':'")
		}
	}
	if strings.TrimSpace(s) != s {
		return errors.New("comment must not start or end with blanks")
	}
	return nil
}

// ValidateGroups checks a group list: valid names, no duplicates, no
// protected groups, at most MaxGroupsPerUser entries.
func (c Config) ValidateGroups(groups []string) error {
	if len(groups) > c.MaxGroupsPerUser {
		return fmt.Errorf("at most %d groups allowed", c.MaxGroupsPerUser)
	}
	seen := make(map[string]bool, len(groups))
	for _, g := range groups {
		if err := ValidateUnixName(g); err != nil {
			return err
		}
		if seen[g] {
			return fmt.Errorf("group %q listed twice", g)
		}
		seen[g] = true
		if c.IsProtectedGroup(g) {
			return fmt.Errorf("membership of group %q cannot be managed through ZenitDeck: %w", g, ErrProtected)
		}
	}
	return nil
}

// ValidateCreateUser checks a create request.
func (c Config) ValidateCreateUser(s CreateUserSpec) error {
	if err := ValidateUnixName(s.Name); err != nil {
		return err
	}
	if c.IsProtectedUser(s.Name) {
		return fmt.Errorf("user %q is %w", s.Name, ErrProtected)
	}
	if s.UID != nil && (*s.UID < c.MinUID || *s.UID > c.MaxUID) {
		return fmt.Errorf("uid must be between %d and %d", c.MinUID, c.MaxUID)
	}
	if err := c.ValidateShell(s.Shell); err != nil {
		return err
	}
	if err := ValidateGECOS(s.Comment); err != nil {
		return err
	}
	if err := c.ValidateGroups(s.Groups); err != nil {
		return err
	}
	if !s.Sudo.Valid() {
		return errors.New("invalid sudo mode")
	}
	return nil
}

// ValidateModifyUser checks a modify request.
func (c Config) ValidateModifyUser(s ModifyUserSpec) error {
	if err := ValidateUnixName(s.Name); err != nil {
		return err
	}
	if c.IsProtectedUser(s.Name) {
		return fmt.Errorf("user %q is %w", s.Name, ErrProtected)
	}
	if s.Shell != nil {
		if *s.Shell == "" {
			return errors.New("shell must not be empty")
		}
		if err := c.ValidateShell(*s.Shell); err != nil {
			return err
		}
	}
	if s.Comment != nil {
		if err := ValidateGECOS(*s.Comment); err != nil {
			return err
		}
	}
	if err := c.ValidateGroups(s.AddGroups); err != nil {
		return err
	}
	if err := c.ValidateGroups(s.RemoveGroups); err != nil {
		return err
	}
	for _, g := range s.AddGroups {
		if slices.Contains(s.RemoveGroups, g) {
			return fmt.Errorf("group %q is both added and removed", g)
		}
	}
	if s.Shell == nil && s.Comment == nil && s.Locked == nil && len(s.AddGroups) == 0 && len(s.RemoveGroups) == 0 {
		return errors.New("nothing to change")
	}
	return nil
}
