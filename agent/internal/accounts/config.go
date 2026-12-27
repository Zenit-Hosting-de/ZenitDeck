// Package accounts manages local Linux users, groups, sudo rights (managed
// sudoers drop-ins) and ZenitDeck-managed SSH keys in authorized_keys
// (Phase 1 step 8, docs/ARCHITECTURE.md 2.2 module "users").
//
// All external programs (useradd, usermod, userdel, groupadd, groupdel,
// chage, passwd, visudo) are started with argument arrays and absolute paths,
// never through a shell (SECURITY.md 4.3). Every parameter coming from the
// panel is validated strictly before anything is executed.
package accounts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// Config is the "accounts" section of agent.json. Whether user actions are
// allowed at all is controlled by policy.users; this section only narrows
// what they may do. The panel cannot change it.
//
//	"accounts": {
//	  "distro": "auto",
//	  "commands": {"useradd": "/usr/sbin/useradd"},
//	  "protected_users": ["root"],
//	  "protected_groups": ["root", "sudo", "wheel", "adm", "admin"],
//	  "deny_member_groups": ["root", "sudo", "wheel", "admin", "adm", "shadow", "disk", "docker", "lxd", "kvm", "libvirt"],
//	  "allow_system_accounts": false,
//	  "service_user": "",
//	  "home_roots": ["/home"],
//	  "default_shell": "/bin/bash",
//	  "extra_shells": ["/usr/sbin/nologin", "/sbin/nologin", "/bin/false", "/usr/bin/false"],
//	  "sudoers_dir": "/etc/sudoers.d",
//	  "lock_expires_account": true,
//	  "ssh_dir": ".ssh",
//	  "authorized_keys_file": "authorized_keys",
//	  "allowed_key_types": ["ssh-ed25519", "ecdsa-sha2-nistp256", ...],
//	  "min_rsa_bits": 3072,
//	  "max_keys": 100,
//	  "max_authorized_keys_bytes": 1048576,
//	  "allow_command_option": false,
//	  "command_timeout_seconds": 60
//	}
type Config struct {
	// Distro selects the default command paths: "auto" (from
	// /etc/os-release), "debian", "rhel" or "arch".
	Distro string `json:"distro"`
	// Commands overrides the absolute path of single programs. Keys:
	// useradd, usermod, userdel, groupadd, groupdel, chage, passwd, visudo,
	// restorecon.
	Commands map[string]string `json:"commands,omitempty"`
	// ProtectedUsers can never be changed, deleted or get keys/sudo through
	// ZenitDeck. root and every account with uid 0 are always protected.
	ProtectedUsers []string `json:"protected_users"`
	// ProtectedGroups can never be deleted.
	ProtectedGroups []string `json:"protected_groups"`
	// DenyMemberGroups can never be assigned as primary or supplementary
	// group (they grant root-equivalent access outside the sudo management).
	DenyMemberGroups []string `json:"deny_member_groups"`
	// AllowSystemAccounts permits changing system accounts and groups (ids
	// outside the regular range of /etc/login.defs) when the action sets its
	// explicit "system" flag. Default false.
	AllowSystemAccounts bool `json:"allow_system_accounts"`
	// ServiceUser is the agent's own service user, if it does not run as
	// root; it is protected like root.
	ServiceUser string `json:"service_user,omitempty"`
	// HomeRoots are the directories new home directories may be created in.
	HomeRoots []string `json:"home_roots"`
	// DefaultShell is used by CreateUser when no shell is given. Debian's
	// useradd would otherwise default to /bin/sh.
	DefaultShell string `json:"default_shell"`
	// ExtraShells are accepted in addition to the entries of /etc/shells.
	ExtraShells []string `json:"extra_shells"`
	// SudoersDir is the drop-in directory of sudo (must be included by
	// /etc/sudoers via @includedir/#includedir).
	SudoersDir string `json:"sudoers_dir"`
	// LockExpiresAccount additionally expires the account on lock
	// (chage -E 0) because a locked password does not stop SSH key logins.
	LockExpiresAccount bool `json:"lock_expires_account"`
	// SSHDir and AuthorizedKeysFile locate the key file below the home
	// directory (must match sshd's AuthorizedKeysFile). Single path
	// components only.
	SSHDir             string `json:"ssh_dir"`
	AuthorizedKeysFile string `json:"authorized_keys_file"`
	// AllowedKeyTypes are the accepted SSH public key algorithms.
	AllowedKeyTypes []string `json:"allowed_key_types"`
	// MinRSABits is the minimum modulus size of ssh-rsa keys.
	MinRSABits int `json:"min_rsa_bits"`
	// MaxKeys bounds the managed keys per user.
	MaxKeys int `json:"max_keys"`
	// MaxAuthorizedKeysBytes bounds the size of an authorized_keys file the
	// agent reads.
	MaxAuthorizedKeysBytes int `json:"max_authorized_keys_bytes"`
	// AllowCommandOption permits the command= option on managed keys.
	AllowCommandOption bool `json:"allow_command_option"`
	// CommandTimeoutSeconds bounds each external program.
	CommandTimeoutSeconds int `json:"command_timeout_seconds"`
}

// Supported distributions.
const (
	DistroAuto   = "auto"
	DistroDebian = "debian"
	DistroRHEL   = "rhel"
	DistroArch   = "arch"
)

// Program keys of Config.Commands.
const (
	CmdUseradd  = "useradd"
	CmdUsermod  = "usermod"
	CmdUserdel  = "userdel"
	CmdGroupadd = "groupadd"
	CmdGroupdel = "groupdel"
	CmdChage    = "chage"
	CmdPasswd   = "passwd"
	CmdVisudo   = "visudo"
	// CmdRestorecon is optional: when present and SELinux is enabled, the
	// SSH directory and key file are relabeled after writing (RHEL).
	CmdRestorecon = "restorecon"
)

var programs = []string{CmdUseradd, CmdUsermod, CmdUserdel, CmdGroupadd, CmdGroupdel, CmdChage, CmdPasswd, CmdVisudo, CmdRestorecon}

// Key types.
const (
	KeyTypeED25519   = "ssh-ed25519"
	KeyTypeECDSA256  = "ecdsa-sha2-nistp256"
	KeyTypeECDSA384  = "ecdsa-sha2-nistp384"
	KeyTypeECDSA521  = "ecdsa-sha2-nistp521"
	KeyTypeRSA       = "ssh-rsa"
	KeyTypeSKED25519 = "sk-ssh-ed25519@openssh.com"
	KeyTypeSKECDSA   = "sk-ecdsa-sha2-nistp256@openssh.com"
)

var knownKeyTypes = []string{KeyTypeED25519, KeyTypeECDSA256, KeyTypeECDSA384, KeyTypeECDSA521, KeyTypeRSA, KeyTypeSKED25519, KeyTypeSKECDSA}

// Defaults and limits.
const (
	DefaultMinRSABits             = 3072
	DefaultMaxKeys                = 100
	DefaultMaxAuthorizedKeysBytes = 1 << 20
	DefaultCommandTimeoutSeconds  = 60
	MaxMaxKeys                    = 1000
	MaxAuthorizedKeysBytesLimit   = 16 << 20
)

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		Distro:              DistroAuto,
		ProtectedUsers:      []string{"root"},
		ProtectedGroups:     []string{"root", "sudo", "wheel", "adm", "admin"},
		DenyMemberGroups:    []string{"root", "sudo", "wheel", "admin", "adm", "shadow", "disk", "docker", "lxd", "kvm", "libvirt"},
		AllowSystemAccounts: false,
		HomeRoots:           []string{"/home"},
		DefaultShell:        "/bin/bash",
		ExtraShells:         []string{"/usr/sbin/nologin", "/sbin/nologin", "/bin/false", "/usr/bin/false"},
		SudoersDir:          "/etc/sudoers.d",
		LockExpiresAccount:  true,
		SSHDir:              ".ssh",
		AuthorizedKeysFile:  "authorized_keys",
		AllowedKeyTypes: []string{KeyTypeED25519, KeyTypeECDSA256, KeyTypeECDSA384, KeyTypeECDSA521,
			KeyTypeRSA, KeyTypeSKED25519, KeyTypeSKECDSA},
		MinRSABits:             DefaultMinRSABits,
		MaxKeys:                DefaultMaxKeys,
		MaxAuthorizedKeysBytes: DefaultMaxAuthorizedKeysBytes,
		AllowCommandOption:     false,
		CommandTimeoutSeconds:  DefaultCommandTimeoutSeconds,
	}
}

// ParseConfig decodes the "accounts" section (raw JSON object) on top of the
// defaults and validates it. Unknown fields are rejected. nil or empty input
// yields the defaults.
func ParseConfig(raw []byte) (Config, error) {
	cfg := DefaultConfig()
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return cfg, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse accounts config: %w", err)
	}
	if dec.More() {
		return Config{}, errors.New("parse accounts config: trailing data")
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func absClean(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }

func singleComponent(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\x00") && len(s) <= 255
}

// Validate checks the configuration. Field names in errors are relative to
// the "accounts" section.
func (c Config) Validate() error {
	var errs []error
	add := func(field string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("accounts.%s: %w", field, err))
		}
	}
	switch c.Distro {
	case DistroAuto, DistroDebian, DistroRHEL, DistroArch:
	default:
		add("distro", fmt.Errorf("unknown distro %q (auto, debian, rhel, arch)", c.Distro))
	}
	for k, p := range c.Commands {
		if !slices.Contains(programs, k) {
			add("commands", fmt.Errorf("unknown program %q", k))
			continue
		}
		if !absClean(p) {
			add("commands."+k, fmt.Errorf("%q must be an absolute, clean path", p))
		}
	}
	for field, names := range map[string][]string{
		"protected_users": c.ProtectedUsers, "protected_groups": c.ProtectedGroups, "deny_member_groups": c.DenyMemberGroups,
	} {
		for i, n := range names {
			add(fmt.Sprintf("%s[%d]", field, i), ValidateName(n))
		}
	}
	if c.ServiceUser != "" {
		add("service_user", ValidateName(c.ServiceUser))
	}
	if len(c.HomeRoots) == 0 {
		add("home_roots", errors.New("at least one directory required"))
	}
	for i, r := range c.HomeRoots {
		if !absClean(r) || r == "/" {
			add(fmt.Sprintf("home_roots[%d]", i), fmt.Errorf("%q must be an absolute, clean path other than /", r))
		}
	}
	if !absClean(c.DefaultShell) {
		add("default_shell", fmt.Errorf("%q must be an absolute, clean path", c.DefaultShell))
	}
	for i, s := range c.ExtraShells {
		if !absClean(s) {
			add(fmt.Sprintf("extra_shells[%d]", i), fmt.Errorf("%q must be an absolute, clean path", s))
		}
	}
	if !absClean(c.SudoersDir) || c.SudoersDir == "/" {
		add("sudoers_dir", fmt.Errorf("%q must be an absolute, clean path", c.SudoersDir))
	}
	if !singleComponent(c.SSHDir) {
		add("ssh_dir", fmt.Errorf("%q must be a single path component", c.SSHDir))
	}
	if !singleComponent(c.AuthorizedKeysFile) {
		add("authorized_keys_file", fmt.Errorf("%q must be a single path component", c.AuthorizedKeysFile))
	}
	if len(c.AllowedKeyTypes) == 0 {
		add("allowed_key_types", errors.New("at least one key type required"))
	}
	for i, t := range c.AllowedKeyTypes {
		if !slices.Contains(knownKeyTypes, t) {
			add(fmt.Sprintf("allowed_key_types[%d]", i), fmt.Errorf("unsupported key type %q", t))
		}
	}
	if c.MinRSABits < 2048 || c.MinRSABits > 16384 {
		add("min_rsa_bits", errors.New("must be between 2048 and 16384"))
	}
	if c.MaxKeys < 1 || c.MaxKeys > MaxMaxKeys {
		add("max_keys", fmt.Errorf("must be between 1 and %d", MaxMaxKeys))
	}
	if c.MaxAuthorizedKeysBytes < 4096 || c.MaxAuthorizedKeysBytes > MaxAuthorizedKeysBytesLimit {
		add("max_authorized_keys_bytes", fmt.Errorf("must be between 4096 and %d", MaxAuthorizedKeysBytesLimit))
	}
	if c.CommandTimeoutSeconds < 1 || c.CommandTimeoutSeconds > 3600 {
		add("command_timeout_seconds", errors.New("must be between 1 and 3600"))
	}
	return errors.Join(errs...)
}
