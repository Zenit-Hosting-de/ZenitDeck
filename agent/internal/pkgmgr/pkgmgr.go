// Package pkgmgr lists and installs operating system package updates and
// detects whether a reboot is required (docs/ARCHITECTURE.md 2.2, module
// "pkg"). Backends exist for apt (Debian, Ubuntu), dnf (RHEL family, Fedora)
// and pacman (Arch Linux).
//
// All external programs are started with argument arrays through a Runner
// (never through a shell), with a fixed PATH and LANG=C. Package names coming
// from the panel are validated with ValidName (SECURITY.md 4.3).
//
// Only one package operation runs at a time per agent: Exclusive wraps a
// Manager and returns ErrBusy for concurrent calls. The same Guard also blocks
// scheduling a reboot while an upgrade is running.
package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Backend names.
const (
	NameAPT    = "apt"
	NameDNF    = "dnf"
	NamePacman = "pacman"
)

// Errors returned by the managers.
var (
	// ErrBusy is returned while another package operation is running.
	ErrBusy = errors.New("busy: another package operation is running")
	// ErrUnsupported is returned for operations a backend cannot perform
	// safely (e.g. partial upgrades on Arch Linux).
	ErrUnsupported = errors.New("operation not supported by this package manager")
	// ErrNoManager is returned when no supported package manager was found.
	ErrNoManager = errors.New("no supported package manager found")
	// ErrInvalidName is returned for package names failing ValidName.
	ErrInvalidName = errors.New("invalid package name")
)

// Mode selects what Upgrade installs.
type Mode int

// Upgrade modes.
const (
	ModeAll Mode = iota + 1
	ModeSecurity
	ModeNames
)

func (m Mode) String() string {
	switch m {
	case ModeAll:
		return "all"
	case ModeSecurity:
		return "security"
	case ModeNames:
		return "names"
	}
	return fmt.Sprintf("mode(%d)", int(m))
}

// Upgrade is one available package update.
type Upgrade struct {
	Name             string
	Arch             string
	CurrentVersion   string // empty for packages that would be newly installed
	CandidateVersion string
	Repository       string
	Security         bool
	Severity         string
}

// UpgradeList is the result of ListUpgrades.
type UpgradeList struct {
	Upgrades []Upgrade
	// RefreshedAt is the time of the last metadata refresh (zero if unknown).
	RefreshedAt time.Time
	Manager     string
	// SecurityInfoAvailable is false when the backend cannot classify
	// security updates (all Security flags are false then).
	SecurityInfoAvailable bool
}

// Report is the result of Upgrade.
type Report struct {
	// Upgraded are targeted packages that are no longer pending afterwards.
	Upgraded []string
	// Failed are targeted packages still pending afterwards (or all targets
	// if the package manager failed before installing anything).
	Failed []string
	// LogTail is the last part of the output (at most MaxLogTail bytes).
	LogTail string
	// ExitCode of the main package manager command.
	ExitCode       int
	RebootRequired bool
}

// RebootInfo describes whether a reboot is required.
type RebootInfo struct {
	Required        bool
	Reasons         []string
	RunningKernel   string
	InstalledKernel string
}

// Manager is a package manager backend.
type Manager interface {
	// Name returns NameAPT, NameDNF or NamePacman.
	Name() string
	// Refresh updates the package metadata.
	Refresh(ctx context.Context) error
	// ListUpgrades lists the available updates from the cached metadata.
	ListUpgrades(ctx context.Context, securityOnly bool) (*UpgradeList, error)
	// Upgrade installs updates. progress receives the output line by line
	// (stdout and stderr); it may be nil. A Report is returned whenever the
	// package manager ran, also together with a non-nil error.
	Upgrade(ctx context.Context, mode Mode, names []string, autoremove bool, progress func(line string)) (*Report, error)
	// RebootStatus reports whether a reboot is required.
	RebootStatus(ctx context.Context) (*RebootInfo, error)
}

// MaxNames bounds the number of names in a ModeNames upgrade.
const MaxNames = 500

// MaxLogTail is the maximum size of Report.LogTail.
const MaxLogTail = 64 << 10

// nameRe accepts Debian, RPM and pacman package names, optionally with an
// apt architecture qualifier ("libc6:amd64"). Names must not start with '-'
// (no option injection) and contain no glob, version/release pin, or path
// characters.
var nameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+@-]{0,127}(:[a-z0-9][a-z0-9-]{0,31})?$`)

// hasTrailingModifier reports whether base ends with an apt-get action
// modifier ('-' or '+'). Literal C++ package suffixes ending in "++" preceded
// by an alphanumeric character (e.g. g++, gcc-c++, clang++) are permitted,
// while single trailing '-' / '+' modifiers and runs like "pkg-++" or "pkg+++"
// are rejected.
func hasTrailingModifier(base string) bool {
	if strings.HasSuffix(base, "-") {
		return true
	}
	if strings.HasSuffix(base, "+") {
		return len(base) < 3 || !strings.HasSuffix(base, "++") || !isAlnum(base[len(base)-3])
	}
	return false
}

// ValidName reports whether s is an acceptable package name. It also rejects
// trailing '-' or '+' modifiers on either the base name or architecture
// qualifier (apt-get treats them as remove/install instructions), except for
// literal "++" suffixes preceded by an alphanumeric character.
func ValidName(s string) bool {
	if !nameRe.MatchString(s) {
		return false
	}
	base, arch, hasArch := strings.Cut(s, ":")
	if hasTrailingModifier(base) {
		return false
	}
	if hasArch && strings.HasSuffix(arch, "-") {
		return false
	}
	return true
}

// ValidateNames checks a ModeNames name list: 1..MaxNames valid, unique names.
func ValidateNames(names []string) error {
	if len(names) == 0 {
		return errors.New("no package names given")
	}
	if len(names) > MaxNames {
		return fmt.Errorf("too many package names (%d > %d)", len(names), MaxNames)
	}
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if !ValidName(n) {
			return fmt.Errorf("%w: %q", ErrInvalidName, n)
		}
		if seen[n] {
			return fmt.Errorf("duplicate package name %q", n)
		}
		seen[n] = true
	}
	return nil
}

// baseName strips an apt architecture qualifier.
func baseName(n string) string {
	for i := 0; i < len(n); i++ {
		if n[i] == ':' {
			return n[:i]
		}
	}
	return n
}
