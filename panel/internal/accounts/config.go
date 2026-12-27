package accounts

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is a JSON duration string ("30s").
type Duration = jobs.Duration

// Config is the "accounts" section of the panel configuration. Missing
// fields keep the DefaultConfig values (the panel decodes into the defaults).
type Config struct {
	// AllowedKeyTypes lists the accepted SSH public key types.
	AllowedKeyTypes []string `json:"allowed_key_types"`
	// MinRSABits is the minimum modulus size of ssh-rsa keys (if allowed).
	MinRSABits int `json:"min_rsa_bits"`
	// MaxKeysPerUser bounds the effective keys of one (server, unix user).
	MaxKeysPerUser int `json:"max_keys_per_user"`
	// MaxInlineKeys bounds the inline keys of one SetAuthorizedKeys call.
	MaxInlineKeys int `json:"max_inline_keys"`
	// MaxListAssignments bounds ListAssignments results.
	MaxListAssignments int `json:"max_list_assignments"`

	// ProtectedUsers cannot be created, modified, locked or deleted and get no
	// managed sudo rule or SSH keys through ZenitDeck (aligned with the agent's
	// checkTarget policy; "root" is always protected).
	ProtectedUsers []string `json:"protected_users"`
	// ProtectedGroups cannot be added to or removed from.
	ProtectedGroups []string `json:"protected_groups"`
	// AllowedShells are the accepted login shells (absolute paths).
	AllowedShells []string `json:"allowed_shells"`
	// MinUID / MaxUID bound a fixed uid in CreateServerUser.
	MinUID uint32 `json:"min_uid"`
	MaxUID uint32 `json:"max_uid"`
	// MaxGroupsPerUser bounds group lists in requests.
	MaxGroupsPerUser int `json:"max_groups_per_user"`

	// ActionTimeout bounds read-only agent round trips and key pushes.
	ActionTimeout Duration `json:"action_timeout"`
	// UserChangeTimeout bounds create/modify/delete user and sudo changes
	// (removing a large home directory can take a while).
	UserChangeTimeout Duration `json:"user_change_timeout"`
	// SyncTimeout bounds a whole sync job.
	SyncTimeout Duration `json:"sync_timeout"`
	// SyncConcurrency is the number of servers a sync job pushes to in parallel.
	SyncConcurrency int `json:"sync_concurrency"`
	// AutoSync starts a sync job after assignment and key changes (the
	// request can opt out with no_sync).
	AutoSync bool `json:"auto_sync"`
	// ExpirySweepInterval is how often expired keys are looked for.
	ExpirySweepInterval Duration `json:"expiry_sweep_interval"`
	// MaxExpiredPerSweep bounds the keys handled by one sweep.
	MaxExpiredPerSweep int `json:"max_expired_per_sweep"`

	// FreshMFAWindow is how recent the second factor must be for user
	// management (SECURITY.md 4.5: at most 10 minutes).
	FreshMFAWindow Duration `json:"fresh_mfa_window"`
	// FreshMFAForUserChanges requires a fresh second factor for create,
	// modify and sudo changes too (delete always requires it).
	FreshMFAForUserChanges bool `json:"fresh_mfa_for_user_changes"`
}

// Key types known to the validator.
var knownKeyTypes = []string{
	"ssh-ed25519",
	"sk-ssh-ed25519@openssh.com",
	"ecdsa-sha2-nistp256",
	"ecdsa-sha2-nistp384",
	"ecdsa-sha2-nistp521",
	"sk-ecdsa-sha2-nistp256@openssh.com",
	"ssh-rsa",
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		AllowedKeyTypes: []string{
			"ssh-ed25519", "sk-ssh-ed25519@openssh.com",
			"ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
			"sk-ecdsa-sha2-nistp256@openssh.com", "ssh-rsa",
		},
		MinRSABits:         3072,
		MaxKeysPerUser:     100,
		MaxInlineKeys:      20,
		MaxListAssignments: 2000,
		ProtectedUsers:     []string{"root"},
		ProtectedGroups:    []string{"root"},
		AllowedShells: []string{
			"/bin/bash", "/usr/bin/bash", "/bin/sh", "/usr/bin/sh", "/bin/zsh", "/usr/bin/zsh",
			"/usr/bin/fish", "/usr/sbin/nologin", "/sbin/nologin", "/bin/false", "/usr/bin/false",
		},
		MinUID:                 1000,
		MaxUID:                 60000,
		MaxGroupsPerUser:       32,
		ActionTimeout:          Duration{Duration: 30 * time.Second},
		UserChangeTimeout:      Duration{Duration: 5 * time.Minute},
		SyncTimeout:            Duration{Duration: 30 * time.Minute},
		SyncConcurrency:        8,
		AutoSync:               true,
		ExpirySweepInterval:    Duration{Duration: time.Minute},
		MaxExpiredPerSweep:     100,
		FreshMFAWindow:         Duration{Duration: 10 * time.Minute},
		FreshMFAForUserChanges: true,
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if len(c.AllowedKeyTypes) == 0 {
		errs = append(errs, errors.New("accounts.allowed_key_types must not be empty"))
	}
	for _, t := range c.AllowedKeyTypes {
		if !slices.Contains(knownKeyTypes, t) {
			errs = append(errs, fmt.Errorf("accounts.allowed_key_types: unsupported type %q", t))
		}
	}
	if c.MinRSABits < 2048 || c.MinRSABits > 16384 {
		errs = append(errs, errors.New("accounts.min_rsa_bits must be between 2048 and 16384"))
	}
	if c.MaxKeysPerUser < 1 || c.MaxKeysPerUser > 1000 {
		errs = append(errs, errors.New("accounts.max_keys_per_user must be between 1 and 1000"))
	}
	if c.MaxInlineKeys < 0 || c.MaxInlineKeys > c.MaxKeysPerUser {
		errs = append(errs, errors.New("accounts.max_inline_keys must be between 0 and max_keys_per_user"))
	}
	if c.MaxListAssignments < 10 || c.MaxListAssignments > 100000 {
		errs = append(errs, errors.New("accounts.max_list_assignments must be between 10 and 100000"))
	}
	for _, u := range c.ProtectedUsers {
		if ValidateUnixName(u) != nil {
			errs = append(errs, fmt.Errorf("accounts.protected_users: invalid name %q", u))
		}
	}
	for _, g := range c.ProtectedGroups {
		if ValidateUnixName(g) != nil {
			errs = append(errs, fmt.Errorf("accounts.protected_groups: invalid name %q", g))
		}
	}
	if len(c.AllowedShells) == 0 {
		errs = append(errs, errors.New("accounts.allowed_shells must not be empty"))
	}
	for _, s := range c.AllowedShells {
		if !validShellPath(s) {
			errs = append(errs, fmt.Errorf("accounts.allowed_shells: invalid path %q", s))
		}
	}
	if c.MinUID < 1 || c.MaxUID < c.MinUID || c.MaxUID > 4294967294 {
		errs = append(errs, errors.New("accounts.min_uid/max_uid must satisfy 1 <= min_uid <= max_uid"))
	}
	if c.MaxGroupsPerUser < 1 || c.MaxGroupsPerUser > 256 {
		errs = append(errs, errors.New("accounts.max_groups_per_user must be between 1 and 256"))
	}
	if c.ActionTimeout.Duration < time.Second || c.ActionTimeout.Duration > 10*time.Minute {
		errs = append(errs, errors.New("accounts.action_timeout must be between 1s and 10m"))
	}
	if c.UserChangeTimeout.Duration < time.Second || c.UserChangeTimeout.Duration > time.Hour {
		errs = append(errs, errors.New("accounts.user_change_timeout must be between 1s and 1h"))
	}
	if c.SyncTimeout.Duration < time.Minute || c.SyncTimeout.Duration > 24*time.Hour {
		errs = append(errs, errors.New("accounts.sync_timeout must be between 1m and 24h"))
	}
	if c.SyncConcurrency < 1 || c.SyncConcurrency > 128 {
		errs = append(errs, errors.New("accounts.sync_concurrency must be between 1 and 128"))
	}
	if c.ExpirySweepInterval.Duration < 10*time.Second || c.ExpirySweepInterval.Duration > 24*time.Hour {
		errs = append(errs, errors.New("accounts.expiry_sweep_interval must be between 10s and 24h"))
	}
	if c.MaxExpiredPerSweep < 1 || c.MaxExpiredPerSweep > 10000 {
		errs = append(errs, errors.New("accounts.max_expired_per_sweep must be between 1 and 10000"))
	}
	if c.FreshMFAWindow.Duration < time.Minute || c.FreshMFAWindow.Duration > 10*time.Minute {
		errs = append(errs, errors.New("accounts.fresh_mfa_window must be between 1m and 10m"))
	}
	return errors.Join(errs...)
}

// IsProtectedUser reports whether name is protected ("root" or in ProtectedUsers,
// matching the agent's checkTarget protection rule).
func (c Config) IsProtectedUser(name string) bool {
	return name == "root" || slices.Contains(c.ProtectedUsers, name)
}

// IsProtectedGroup reports whether name is in ProtectedGroups.
func (c Config) IsProtectedGroup(name string) bool { return slices.Contains(c.ProtectedGroups, name) }

// validShellPath accepts absolute paths of plain segments (no "." or "..").
func validShellPath(s string) bool {
	if !shellRe.MatchString(s) || len(s) > 256 {
		return false
	}
	for _, seg := range strings.Split(s[1:], "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
