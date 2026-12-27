package pkgmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Pacman is the backend for Arch Linux.
//
// "pacman -Sy" on its own is never run because a later "pacman -S foo" would
// then perform a partial upgrade, which Arch does not support. Like
// checkupdates (pacman-contrib), the sync databases are refreshed into a
// private copy (Config.Pacman.DBPath, with "local" symlinked to the real
// local database) and "pacman -Qu --dbpath <copy>" lists the updates.
// checkupdates itself is used for the refresh when it and fakeroot are
// installed (CHECKUPDATES_DB points to the same copy).
//
// Security information comes from arch-audit (if installed). Only full
// upgrades ("pacman -Syu") are supported; MODE_SECURITY and MODE_NAMES fail
// with ErrUnsupported.
type Pacman struct {
	Sys *System
	Cfg Config
}

// Name implements Manager.
func (p *Pacman) Name() string { return NamePacman }

const pacmanLocalDB = "/var/lib/pacman/local"

func (p *Pacman) dbPath() string { return p.Cfg.Pacman.DBPath }

// prepareDB creates the private database directory with the local symlink.
func (p *Pacman) prepareDB() error {
	dir := p.Sys.path(p.dbPath())
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	link := filepath.Join(dir, "local")
	target := p.Sys.path(pacmanLocalDB)
	if cur, err := os.Readlink(link); err == nil {
		if cur == target {
			return nil
		}
		if err := os.Remove(link); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		// "local" exists but is not a symlink: never write into a real db.
		return fmt.Errorf("%s exists and is not a symlink", link)
	}
	return os.Symlink(target, link)
}

// Refresh implements Manager.
func (p *Pacman) Refresh(ctx context.Context) error {
	if err := p.prepareDB(); err != nil {
		return fmt.Errorf("prepare database copy: %w", err)
	}
	if p.Sys.Has("checkupdates") && p.Sys.Has("fakeroot") {
		res, err := p.Sys.run(ctx, "checkupdates", nil, []string{"CHECKUPDATES_DB=" + p.dbPath()}, nil)
		if err != nil {
			return err
		}
		// 0 = updates available, 2 = no updates.
		if res.ExitCode == 0 || res.ExitCode == 2 {
			return nil
		}
		return fmt.Errorf("checkupdates exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	res, err := p.Sys.run(ctx, "pacman", []string{"-Sy", "--dbpath", p.dbPath(), "--logfile", "/dev/null", "--noconfirm"}, nil, nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("pacman -Sy (database copy) exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	return nil
}

// ListUpgrades implements Manager.
func (p *Pacman) ListUpgrades(ctx context.Context, securityOnly bool) (*UpgradeList, error) {
	if !p.Sys.Exists(filepath.Join(p.dbPath(), "sync")) {
		if err := p.Refresh(ctx); err != nil {
			return nil, err
		}
	}
	res, err := p.Sys.run(ctx, "pacman", []string{"-Qu", "--dbpath", p.dbPath()}, nil, nil)
	if err != nil {
		return nil, err
	}
	// pacman -Qu exits 1 without output when nothing is upgradable.
	if res.ExitCode != 0 && (res.ExitCode != 1 || strings.TrimSpace(res.Stdout+res.Stderr) != "") {
		return nil, fmt.Errorf("pacman -Qu exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	ups := ParsePacmanQu(res.Stdout)

	secInfo := false
	if p.Sys.Has("arch-audit") {
		a, err := p.Sys.run(ctx, "arch-audit", []string{"-u", "--json"}, nil, nil)
		if err != nil {
			return nil, err
		}
		if a.ExitCode == 0 {
			if avgs, perr := ParseArchAudit(a.Stdout); perr == nil {
				ApplyArchAudit(ups, avgs)
				secInfo = true
			}
		}
	}
	sortUpgrades(ups)
	if securityOnly {
		ups = filterSecurity(ups)
	}
	ul := &UpgradeList{Upgrades: ups, Manager: NamePacman, SecurityInfoAvailable: secInfo}
	if fi, err := p.Sys.Stat(filepath.Join(p.dbPath(), "sync")); err == nil {
		ul.RefreshedAt = fi.ModTime()
	}
	return ul, nil
}

// Upgrade implements Manager.
func (p *Pacman) Upgrade(ctx context.Context, mode Mode, names []string, autoremove bool, progress func(string)) (*Report, error) {
	switch mode {
	case ModeAll:
	case ModeSecurity, ModeNames:
		return nil, fmt.Errorf("%w: Arch Linux only supports full upgrades (partial upgrades are unsupported), use mode ALL", ErrUnsupported)
	default:
		return nil, fmt.Errorf("unknown mode %v", mode)
	}
	f := upgradeFlow{
		tool:   "pacman",
		list:   p.ListUpgrades,
		reboot: p.RebootStatus,
		run: func(ctx context.Context, _ []string, onLine func(string)) (Result, error) {
			return p.Sys.runIsolated(ctx, "pacman", []string{"-Syu", "--noconfirm", "--noprogressbar"}, nil, onLine)
		},
		autoremove: func(ctx context.Context, onLine func(string)) (Result, error) {
			q, err := p.Sys.run(ctx, "pacman", []string{"-Qdtq"}, nil, nil)
			if err != nil || q.ExitCode != 0 {
				return Result{}, err // exit 1: no orphans
			}
			var orphans []string
			for _, n := range lines(q.Stdout) {
				n = strings.TrimSpace(n)
				if !ValidName(n) {
					return Result{}, fmt.Errorf("%w: %q", ErrInvalidName, n)
				}
				orphans = append(orphans, n)
			}
			if len(orphans) == 0 {
				return Result{}, nil
			}
			return p.Sys.runIsolated(ctx, "pacman", append([]string{"-Rs", "--noconfirm", "--noprogressbar", "--"}, orphans...), nil, onLine)
		},
	}
	return f.do(ctx, mode, names, autoremove, progress)
}

// RebootStatus implements Manager (kernel check only).
func (p *Pacman) RebootStatus(context.Context) (*RebootInfo, error) {
	return mergeReboot(&RebootInfo{}, p.Sys.KernelStatus()), nil
}

// ParsePacmanQu parses "name old -> new" lines (pacman -Qu, checkupdates).
// Packages marked "[ignored]" are skipped.
func ParsePacmanQu(out string) []Upgrade {
	var ups []Upgrade
	for _, l := range lines(out) {
		f := strings.Fields(l)
		if len(f) < 4 || f[2] != "->" {
			continue
		}
		if len(f) > 4 && f[4] == "[ignored]" {
			continue
		}
		ups = append(ups, Upgrade{Name: f[0], CurrentVersion: f[1], CandidateVersion: f[3]})
	}
	return ups
}

// ArchAVG is one entry of "arch-audit --json".
type ArchAVG struct {
	Name     string   `json:"name"`
	Packages []string `json:"packages"`
	Status   string   `json:"status"`
	Type     string   `json:"type"`
	Severity string   `json:"severity"`
	Fixed    *string  `json:"fixed"`
	Issues   []string `json:"issues"`
}

// ParseArchAudit parses "arch-audit -u --json".
func ParseArchAudit(out string) ([]ArchAVG, error) {
	var avgs []ArchAVG
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(out), &avgs); err != nil {
		return nil, err
	}
	return avgs, nil
}

// ApplyArchAudit marks upgrades fixing an AVG as security updates. If the AVG
// names a fixed version, the candidate must be at least that version.
func ApplyArchAudit(ups []Upgrade, avgs []ArchAVG) {
	for i := range ups {
		for _, a := range avgs {
			hit := false
			for _, n := range a.Packages {
				if n == ups[i].Name {
					hit = true
				}
			}
			if !hit {
				continue
			}
			if a.Fixed != nil && *a.Fixed != "" && CompareVersions(ups[i].CandidateVersion, *a.Fixed) < 0 {
				continue
			}
			ups[i].Security = true
			ups[i].Severity = maxSeverity(ups[i].Severity, a.Severity)
		}
	}
}
