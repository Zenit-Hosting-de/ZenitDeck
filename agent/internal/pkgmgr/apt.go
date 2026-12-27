package pkgmgr

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APT is the backend for Debian and Ubuntu.
//
//   - Refresh: apt-get update
//   - ListUpgrades: "apt list --upgradable" plus the simulation
//     "apt-get -s dist-upgrade" (Inst lines) for the origin of each candidate
//     and for packages that would be newly installed (e.g. new kernel ABI
//     packages). A candidate is a security update if one of its suites ends
//     in "-security" or its origin label is "Debian-Security".
//   - Upgrade: apt-get with --force-confdef/--force-confold,
//     DEBIAN_FRONTEND=noninteractive. Security only: unattended-upgrade if
//     installed (and enabled in the config), otherwise
//     "apt-get install --only-upgrade <security packages>".
//   - RebootStatus: /run/reboot-required(.pkgs) plus the kernel check.
type APT struct {
	Sys *System
	Cfg Config

	mu          sync.Mutex
	lastRefresh time.Time
}

// Name implements Manager.
func (a *APT) Name() string { return NameAPT }

func (a *APT) env() []string {
	return []string{
		"DEBIAN_FRONTEND=noninteractive",
		"APT_LISTCHANGES_FRONTEND=none",
		"NEEDRESTART_MODE=" + a.Cfg.APT.NeedrestartMode,
	}
}

// opts are the common apt-get options of state changing commands.
func (a *APT) opts() []string {
	return []string{
		"-y", "-q",
		"-o", "Dpkg::Options::=--force-confdef",
		"-o", "Dpkg::Options::=--force-confold",
		"-o", "Dpkg::Use-Pty=0",
		"-o", "DPkg::Lock::Timeout=" + strconv.Itoa(a.Cfg.APT.LockTimeoutSeconds),
	}
}

// Refresh implements Manager.
func (a *APT) Refresh(ctx context.Context) error {
	args := append([]string{"-q", "-o", "DPkg::Lock::Timeout=" + strconv.Itoa(a.Cfg.APT.LockTimeoutSeconds)}, "update")
	res, err := a.Sys.run(ctx, "apt-get", args, a.env(), nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("apt-get update exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	a.mu.Lock()
	a.lastRefresh = a.Sys.now()
	a.mu.Unlock()
	return nil
}

func (a *APT) simulateArgs() []string {
	cmd := []string{"dist-upgrade"}
	if !a.Cfg.APT.FullUpgrade {
		cmd = []string{"upgrade", "--with-new-pkgs"}
	}
	return append([]string{"-s", "-q", "-o", "Debug::NoLocking=1"}, cmd...)
}

// ListUpgrades implements Manager.
func (a *APT) ListUpgrades(ctx context.Context, securityOnly bool) (*UpgradeList, error) {
	res, err := a.Sys.run(ctx, "apt", []string{"list", "--upgradable"}, a.env(), nil)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("apt list exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	listed := ParseAptList(res.Stdout)
	sim, err := a.Sys.run(ctx, "apt-get", a.simulateArgs(), a.env(), nil)
	if err != nil {
		return nil, err
	}
	if sim.ExitCode != 0 {
		return nil, fmt.Errorf("apt-get -s exited with status %d: %s", sim.ExitCode, lastLine(sim.Stderr))
	}
	ups := MergeAptSimulation(listed, ParseAptSimulation(sim.Stdout))
	if securityOnly {
		ups = filterSecurity(ups)
	}
	return &UpgradeList{Upgrades: ups, RefreshedAt: a.refreshedAt(), Manager: NameAPT, SecurityInfoAvailable: true}, nil
}

// refreshedAt combines the in-memory refresh time with the timestamps apt
// leaves behind (update-success-stamp of APT::Periodic, lists directory).
func (a *APT) refreshedAt() time.Time {
	a.mu.Lock()
	t := a.lastRefresh
	a.mu.Unlock()
	for _, p := range []string{"/var/lib/apt/periodic/update-success-stamp", "/var/lib/apt/lists"} {
		if fi, err := a.Sys.Stat(p); err == nil && fi.ModTime().After(t) {
			t = fi.ModTime()
		}
	}
	return t
}

// Upgrade implements Manager.
func (a *APT) Upgrade(ctx context.Context, mode Mode, names []string, autoremove bool, progress func(string)) (*Report, error) {
	if mode == ModeNames {
		if err := ValidateStateNames(NameAPT, names); err != nil {
			return nil, err
		}
	}
	f := upgradeFlow{
		tool:   "apt-get",
		list:   a.ListUpgrades,
		reboot: a.RebootStatus,
		run: func(ctx context.Context, targets []string, onLine func(string)) (Result, error) {
			switch mode {
			case ModeAll:
				cmd := []string{"dist-upgrade"}
				if !a.Cfg.APT.FullUpgrade {
					cmd = []string{"upgrade", "--with-new-pkgs"}
				}
				return a.Sys.runIsolated(ctx, "apt-get", append(a.opts(), cmd...), a.env(), onLine)
			case ModeSecurity:
				if len(targets) == 0 {
					onLine("no security updates available")
					return Result{}, nil
				}
				if a.Cfg.APT.UseUnattendedUpgrade && a.Sys.Has("unattended-upgrade") {
					return a.Sys.runIsolated(ctx, "unattended-upgrade", []string{"-v"}, a.env(), onLine)
				}
				return a.installOnlyUpgrade(ctx, targets, onLine)
			case ModeNames:
				return a.installOnlyUpgrade(ctx, names, onLine)
			}
			return Result{}, fmt.Errorf("unknown mode %v", mode)
		},
		autoremove: func(ctx context.Context, onLine func(string)) (Result, error) {
			return a.Sys.runIsolated(ctx, "apt-get", append(a.opts(), "autoremove"), a.env(), onLine)
		},
	}
	return f.do(ctx, mode, names, autoremove, progress)
}

// aptNameRe matches Debian binary package names (Debian Policy 5.6.1) with an
// optional lowercase multi-arch qualifier.
var aptNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{0,127}(?::[a-z0-9][a-z0-9-]{0,31})?$`)

// validAPTName reports whether s is a safe Debian package name for apt-get,
// rejecting leading '-', trailing '-' or '+' modifiers, '=', '/', whitespace,
// control characters, and malformed architecture qualifiers.
func validAPTName(s string) bool {
	if !ValidName(s) || !aptNameRe.MatchString(s) {
		return false
	}
	base, arch, hasArch := strings.Cut(s, ":")
	if strings.HasPrefix(base, "-") || strings.HasSuffix(base, "-") || strings.HasSuffix(base, "+") {
		return false
	}
	if hasArch && strings.HasSuffix(arch, "-") {
		return false
	}
	return true
}

func (a *APT) installOnlyUpgrade(ctx context.Context, names []string, onLine func(string)) (Result, error) {
	for _, n := range names {
		if !validAPTName(n) {
			return Result{}, fmt.Errorf("%w: %q", ErrInvalidName, n)
		}
	}
	args := append(a.opts(), "install", "--only-upgrade")
	args = append(args, names...)
	return a.Sys.runIsolated(ctx, "apt-get", args, a.env(), onLine)
}

// RebootStatus implements Manager.
func (a *APT) RebootStatus(ctx context.Context) (*RebootInfo, error) {
	ri := &RebootInfo{}
	for _, p := range []string{"/run/reboot-required", "/var/run/reboot-required"} {
		if !a.Sys.Exists(p) {
			continue
		}
		ri.Required = true
		pkgs, _ := a.Sys.ReadFile(p + ".pkgs")
		if l := uniqueLines(string(pkgs)); len(l) > 0 {
			ri.Reasons = append(ri.Reasons, "restart required by packages: "+strings.Join(l, ", "))
		} else {
			ri.Reasons = append(ri.Reasons, "system restart required ("+p+")")
		}
		break
	}
	return mergeReboot(ri, a.Sys.KernelStatus()), nil
}

func uniqueLines(s string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lines(s) {
		l = strings.TrimSpace(l)
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

// "name/suite[,suite] version arch [upgradable from: old]"
var aptListRe = regexp.MustCompile(`^([^/\s]+)/(\S+)\s+(\S+)\s+(\S+)(?:\s+\[upgradable from:\s*([^\]]+)\])?`)

// ParseAptList parses the output of "apt list --upgradable".
func ParseAptList(out string) []Upgrade {
	var ups []Upgrade
	for _, l := range lines(out) {
		m := aptListRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		u := Upgrade{Name: m[1], Repository: m[2], CandidateVersion: m[3], Arch: m[4], CurrentVersion: strings.TrimSpace(m[5])}
		for _, suite := range strings.Split(m[2], ",") {
			if strings.HasSuffix(suite, "-security") {
				u.Security = true
			}
		}
		ups = append(ups, u)
	}
	return ups
}

// AptSimEntry is one Inst line of an apt-get simulation.
type AptSimEntry struct {
	Name, Arch, Current, Candidate string
	Origins                        []string // "Debian-Security:12/oldstable-security"
	Security                       bool
}

// "Inst name [cur] (cand origin, origin [arch])"
var aptInstRe = regexp.MustCompile(`^Inst (\S+)(?: \[([^\]]*)\])? \((\S+) (.*?) ?\[([^\]]+)\]\)`)

// ParseAptSimulation parses the Inst lines of "apt-get -s dist-upgrade".
func ParseAptSimulation(out string) []AptSimEntry {
	var res []AptSimEntry
	for _, l := range lines(out) {
		m := aptInstRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		e := AptSimEntry{Name: baseName(m[1]), Current: m[2], Candidate: m[3], Arch: m[5]}
		for _, o := range strings.Split(m[4], ", ") {
			if o = strings.TrimSpace(o); o == "" {
				continue
			}
			e.Origins = append(e.Origins, o)
			label, archive, _ := strings.Cut(o, "/")
			if strings.HasSuffix(archive, "-security") || strings.HasPrefix(label, "Debian-Security:") {
				e.Security = true
			}
		}
		res = append(res, e)
	}
	return res
}

// MergeAptSimulation adds security information and newly installed packages
// from the simulation to the "apt list" entries.
func MergeAptSimulation(listed []Upgrade, sim []AptSimEntry) []Upgrade {
	key := func(n, a string) string { return n + "\x00" + a }
	idx := map[string]int{}
	out := append([]Upgrade(nil), listed...)
	for i, u := range out {
		idx[key(u.Name, u.Arch)] = i
	}
	for _, e := range sim {
		if i, ok := idx[key(e.Name, e.Arch)]; ok {
			out[i].Security = out[i].Security || e.Security
			continue
		}
		var archives []string
		for _, o := range e.Origins {
			if _, ar, ok := strings.Cut(o, "/"); ok {
				archives = append(archives, ar)
			}
		}
		out = append(out, Upgrade{
			Name: e.Name, Arch: e.Arch, CurrentVersion: e.Current, CandidateVersion: e.Candidate,
			Repository: strings.Join(archives, ","), Security: e.Security,
		})
		idx[key(e.Name, e.Arch)] = len(out) - 1
	}
	sortUpgrades(out)
	return out
}
