package pkgmgr

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// DNF is the backend for the RHEL family (Rocky, Alma, RHEL, CentOS Stream)
// and Fedora. It supports dnf 4 and dnf 5.
//
//   - Refresh: dnf --refresh makecache
//   - ListUpgrades: "dnf -q check-update" (exit 100 = updates available,
//     0 = none, other = error), installed versions from rpm, security and
//     severity from "dnf -q updateinfo list --security" (dnf 4 and dnf 5
//     table format).
//   - Upgrade: dnf -y upgrade | upgrade-minimal --security | upgrade <names>
//   - RebootStatus: "needs-restarting -r" (or "dnf needs-restarting -r"),
//     exit 1 = reboot required, plus the kernel check.
type DNF struct {
	Sys *System
	Cfg Config

	mu          sync.Mutex
	lastRefresh time.Time
}

// Name implements Manager.
func (d *DNF) Name() string { return NameDNF }

// Refresh implements Manager.
func (d *DNF) Refresh(ctx context.Context) error {
	res, err := d.Sys.run(ctx, "dnf", []string{"-y", "-q", "--refresh", "makecache"}, nil, nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("dnf makecache exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	d.mu.Lock()
	d.lastRefresh = d.Sys.now()
	d.mu.Unlock()
	return nil
}

// ListUpgrades implements Manager.
func (d *DNF) ListUpgrades(ctx context.Context, securityOnly bool) (*UpgradeList, error) {
	res, err := d.Sys.run(ctx, "dnf", []string{"-q", "check-update"}, nil, nil)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 && res.ExitCode != 100 {
		return nil, fmt.Errorf("dnf check-update exited with status %d: %s", res.ExitCode, lastLine(res.Stderr+"\n"+res.Stdout))
	}
	ups := ParseDNFCheckUpdate(res.Stdout)

	secInfo := true
	sec, err := d.Sys.run(ctx, "dnf", []string{"-q", "updateinfo", "list", "--security"}, nil, nil)
	if err != nil {
		return nil, err
	}
	if sec.ExitCode != 0 {
		secInfo = false
	} else {
		ApplyDNFAdvisories(ups, ParseDNFUpdateInfo(sec.Stdout))
	}

	if len(ups) > 0 {
		q, err := d.Sys.run(ctx, "rpm", []string{"-qa", "--qf", `%{NAME}.%{ARCH} %|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\n`}, nil, nil)
		if err != nil {
			return nil, err
		}
		if q.ExitCode == 0 {
			ApplyRPMInstalled(ups, ParseRPMQuery(q.Stdout))
		}
	}
	sortUpgrades(ups)
	if securityOnly {
		ups = filterSecurity(ups)
	}
	return &UpgradeList{Upgrades: ups, RefreshedAt: d.refreshedAt(), Manager: NameDNF, SecurityInfoAvailable: secInfo}, nil
}

func (d *DNF) refreshedAt() time.Time {
	d.mu.Lock()
	t := d.lastRefresh
	d.mu.Unlock()
	for _, p := range []string{"/var/cache/dnf/last_makecache", "/var/cache/dnf", "/var/cache/libdnf5"} {
		if fi, err := d.Sys.Stat(p); err == nil && fi.ModTime().After(t) {
			t = fi.ModTime()
		}
	}
	return t
}

// Upgrade implements Manager.
func (d *DNF) Upgrade(ctx context.Context, mode Mode, names []string, autoremove bool, progress func(string)) (*Report, error) {
	if mode == ModeNames {
		if err := ValidateStateNames(NameDNF, names); err != nil {
			return nil, err
		}
	}
	f := upgradeFlow{
		tool:   "dnf",
		list:   d.ListUpgrades,
		reboot: d.RebootStatus,
		run: func(ctx context.Context, targets []string, onLine func(string)) (Result, error) {
			var args []string
			switch mode {
			case ModeAll:
				args = []string{"-y", "upgrade"}
			case ModeSecurity:
				if len(targets) == 0 {
					onLine("no security updates available")
					return Result{}, nil
				}
				if d.Cfg.DNF.SecurityMinimal {
					args = []string{"-y", "upgrade-minimal", "--security"}
				} else {
					args = []string{"-y", "upgrade", "--security"}
				}
			case ModeNames:
				args = append([]string{"-y", "upgrade"}, names...)
			default:
				return Result{}, fmt.Errorf("unknown mode %v", mode)
			}
			return d.Sys.runIsolated(ctx, "dnf", args, nil, onLine)
		},
		autoremove: func(ctx context.Context, onLine func(string)) (Result, error) {
			return d.Sys.runIsolated(ctx, "dnf", []string{"-y", "autoremove"}, nil, onLine)
		},
	}
	return f.do(ctx, mode, names, autoremove, progress)
}

// RebootStatus implements Manager.
func (d *DNF) RebootStatus(ctx context.Context) (*RebootInfo, error) {
	ri := &RebootInfo{}
	var res Result
	var err error
	ran := false
	if d.Sys.Has("needs-restarting") {
		res, err = d.Sys.run(ctx, "needs-restarting", []string{"-r"}, nil, nil)
		ran = err == nil
	}
	if !ran || (res.ExitCode != 0 && res.ExitCode != 1) {
		res, err = d.Sys.run(ctx, "dnf", []string{"-q", "needs-restarting", "-r"}, nil, nil)
		ran = err == nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if ran {
		if required, reasons, ok := ParseNeedsRestarting(res.ExitCode, res.Stdout); ok {
			ri.Required = required
			ri.Reasons = reasons
		}
	}
	return mergeReboot(ri, d.Sys.KernelStatus()), nil
}

// ParseNeedsRestarting interprets "needs-restarting -r". ok is false if the
// command is unavailable (e.g. plugin not installed).
func ParseNeedsRestarting(exit int, out string) (required bool, reasons []string, ok bool) {
	switch exit {
	case 0:
		return false, nil, true
	case 1:
		if !strings.Contains(out, "Reboot is required") && !strings.Contains(out, "have been updated") {
			return false, nil, false
		}
		var pkgs []string
		for _, l := range lines(out) {
			if p, found := strings.CutPrefix(strings.TrimSpace(l), "* "); found {
				pkgs = append(pkgs, strings.TrimSpace(p))
			}
		}
		if len(pkgs) > 0 {
			return true, []string{"updated since boot: " + strings.Join(pkgs, ", ")}, true
		}
		return true, []string{"core libraries or services have been updated since boot"}, true
	}
	return false, nil, false
}

// ParseDNFCheckUpdate parses "dnf -q check-update" (dnf 4 and dnf 5),
// including lines wrapped after a long package name.
func ParseDNFCheckUpdate(out string) []Upgrade {
	var ups []Upgrade
	var carry []string
	for _, l := range lines(out) {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "Obsoleting") {
			break
		}
		if strings.HasPrefix(t, "Last metadata expiration") || strings.HasPrefix(t, "Security:") ||
			strings.HasPrefix(t, "Updating and loading") || strings.HasPrefix(t, "Repositories loaded") {
			continue
		}
		f := slices.Concat(carry, strings.Fields(t))
		carry = nil
		if len(f) < 3 {
			carry = f
			continue
		}
		if len(f) != 3 {
			continue
		}
		name, arch, ok := splitNameArch(f[0])
		if !ok {
			continue
		}
		ups = append(ups, Upgrade{Name: name, Arch: arch, CandidateVersion: f[1], Repository: f[2]})
	}
	return ups
}

func splitNameArch(s string) (string, string, bool) {
	i := strings.LastIndexByte(s, '.')
	if i <= 0 || i == len(s)-1 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// Advisory is one security advisory entry for a package.
type Advisory struct {
	ID       string
	Severity string
	Name     string
	Arch     string
	Version  string // version-release (with epoch if given)
}

// ParseDNFUpdateInfo parses "dnf -q updateinfo list --security" of dnf 4
// ("RLSA-2024:1234 Important/Sec. pkg-1.0-1.el9.x86_64") and dnf 5 (table
// "Name Type Severity Package Issued").
func ParseDNFUpdateInfo(out string) []Advisory {
	var adv []Advisory
	for _, l := range lines(out) {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		var id, sev, nevra string
		switch {
		case f[0] == "Name" && len(f) >= 4 && f[1] == "Type":
			continue // dnf 5 header
		case len(f) >= 4 && (f[1] == "security" || f[1] == "Security"):
			id, sev, nevra = f[0], f[2], f[3]
		case strings.HasSuffix(f[1], "/Sec.") || f[1] == "Sec.":
			id, nevra = f[0], f[2]
			sev, _, _ = strings.Cut(f[1], "/")
			if sev == "Sec." {
				sev = ""
			}
		default:
			continue
		}
		name, arch, ver, ok := ParseNEVRA(nevra)
		if !ok {
			continue
		}
		if strings.EqualFold(sev, "None") || strings.EqualFold(sev, "Unknown") {
			sev = ""
		}
		adv = append(adv, Advisory{ID: id, Severity: sev, Name: name, Arch: arch, Version: ver})
	}
	return adv
}

// ParseNEVRA splits "name-[epoch:]version-release.arch".
func ParseNEVRA(s string) (name, arch, version string, ok bool) {
	rest, arch, ok := splitNameArch(s)
	if !ok {
		return "", "", "", false
	}
	i := strings.LastIndexByte(rest, '-')
	if i <= 0 {
		return "", "", "", false
	}
	j := strings.LastIndexByte(rest[:i], '-')
	if j <= 0 {
		return "", "", "", false
	}
	return rest[:j], arch, rest[j+1:], true
}

// ApplyDNFAdvisories marks upgrades covered by an advisory as security
// updates with the highest severity found.
func ApplyDNFAdvisories(ups []Upgrade, adv []Advisory) {
	type k struct{ n, a string }
	m := map[k]string{}
	has := map[k]bool{}
	for _, a := range adv {
		key := k{a.Name, a.Arch}
		has[key] = true
		m[key] = maxSeverity(m[key], a.Severity)
	}
	for i := range ups {
		key := k{ups[i].Name, ups[i].Arch}
		if has[key] {
			ups[i].Security = true
			ups[i].Severity = m[key]
		}
	}
}

// ParseRPMQuery parses "NAME.ARCH [EPOCH:]VERSION-RELEASE" lines. For
// packages installed in several versions (kernels) the newest is kept.
func ParseRPMQuery(out string) map[string]string {
	m := map[string]string{}
	for _, l := range lines(out) {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		if old, ok := m[f[0]]; !ok || CompareVersions(f[1], old) > 0 {
			m[f[0]] = f[1]
		}
	}
	return m
}

// ApplyRPMInstalled fills CurrentVersion from the rpm query.
func ApplyRPMInstalled(ups []Upgrade, installed map[string]string) {
	for i := range ups {
		if v, ok := installed[ups[i].Name+"."+ups[i].Arch]; ok {
			ups[i].CurrentVersion = v
		}
	}
}
