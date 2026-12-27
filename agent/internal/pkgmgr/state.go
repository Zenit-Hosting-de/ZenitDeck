package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Package state (installed / absent) for the shared configuration of logical
// clusters (PackageStateAction). Kept in its own file so the upgrade backends
// stay untouched: StateBackend is implemented by small per-backend adapters
// that reuse the backends' option sets and the System runner.
//
//   - apt:    dpkg-query -W -f '${Package}\t${Architecture}\t${db:Status-Abbrev}\t${Version}\n' <names>
//     apt-get <opts> install -- <names> / apt-get <opts> remove -- <names>
//   - dnf:    rpm -q --qf '%{NAME}\t%{ARCH}\t%|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\n' <names>
//     dnf -y install <names> / dnf -y remove <names>
//   - pacman: pacman -Q <names>
//     pacman -S --needed --noconfirm --noprogressbar <names> / pacman -R --noconfirm --noprogressbar <names>
//
// pacman: the system sync database is never refreshed on its own (see
// Pacman), so "pacman -S" installs from the databases of the last full
// upgrade and never creates a partial upgrade.

// StateBackend queries and changes the installed state of packages.
type StateBackend interface {
	// Name returns NameAPT, NameDNF or NamePacman.
	Name() string
	// Installed returns name -> installed version for every requested name
	// ("" = not installed).
	Installed(ctx context.Context, names []string) (map[string]string, error)
	// Install installs names (already installed ones are left alone).
	Install(ctx context.Context, names []string, onLine func(string)) (Result, error)
	// Remove removes names (configuration files are kept).
	Remove(ctx context.Context, names []string, onLine func(string)) (Result, error)
}

// NewStateBackend returns the StateBackend for the backend called name.
func NewStateBackend(name string, sys *System, cfg Config) (StateBackend, error) {
	switch name {
	case NameAPT:
		return aptState{a: &APT{Sys: sys, Cfg: cfg}}, nil
	case NameDNF:
		return dnfState{sys: sys}, nil
	case NamePacman:
		return pacmanState{sys: sys}, nil
	}
	return nil, fmt.Errorf("unknown package manager %q", name)
}

// ValidateStateNames checks the names of a state query or change for
// backend: 1..MaxNames valid, unique names; APT names must satisfy
// validAPTName and the ":arch" qualifier is only accepted for apt.
func ValidateStateNames(backend string, names []string) error {
	if err := ValidateNames(names); err != nil {
		return err
	}
	for _, n := range names {
		if backend == NameAPT {
			if !validAPTName(n) {
				return fmt.Errorf("%w: %q", ErrInvalidName, n)
			}
			continue
		}
		if strings.Contains(n, ":") {
			return fmt.Errorf("%w: %q (architecture qualifiers are only supported by apt)", ErrInvalidName, n)
		}
	}
	return nil
}

// EnsureState installs and removes packages and checks the result: names
// that reached the desired state are reported in Upgraded, the others in
// Failed. A Report is returned whenever a package manager ran, also together
// with an error. progress receives the output lines (may be nil).
func EnsureState(ctx context.Context, b StateBackend, install, remove []string, progress func(string)) (*Report, error) {
	if len(install) == 0 && len(remove) == 0 {
		return nil, errors.New("nothing to install or remove")
	}
	for _, list := range [][]string{install, remove} {
		if len(list) > 0 {
			if err := ValidateStateNames(b.Name(), list); err != nil {
				return nil, err
			}
		}
	}
	inInstall := map[string]bool{}
	for _, n := range install {
		inInstall[baseName(n)] = true
	}
	for _, n := range remove {
		if inInstall[baseName(n)] {
			return nil, fmt.Errorf("package %q is both installed and removed", n)
		}
	}
	if len(install)+len(remove) > MaxNames {
		return nil, fmt.Errorf("too many package names (%d > %d)", len(install)+len(remove), MaxNames)
	}

	tail := &TailBuffer{Max: MaxLogTail}
	onLine := func(l string) {
		tail.Line(l)
		if progress != nil {
			progress(l)
		}
	}
	rep := &Report{}
	var runErr error
	// Install first, then remove; after a failed step the next one is
	// skipped (its packages are reported as failed).
	step := func(tool string, names []string, fn func(context.Context, []string, func(string)) (Result, error)) {
		if len(names) == 0 || runErr != nil {
			return
		}
		res, err := fn(ctx, names, onLine)
		if rep.ExitCode == 0 {
			rep.ExitCode = res.ExitCode
		}
		switch {
		case err != nil:
			runErr = fmt.Errorf("%s: %w", tool, err)
		case res.ExitCode != 0:
			runErr = fmt.Errorf("%s exited with status %d: %s", tool, res.ExitCode, lastLine(res.Stderr+"\n"+res.Stdout))
		}
	}
	step(b.Name()+" install", install, b.Install)
	step(b.Name()+" remove", remove, b.Remove)

	all := append(append([]string(nil), install...), remove...)
	state, qerr := b.Installed(ctx, all)
	if qerr != nil {
		onLine("querying the package state afterwards failed: " + qerr.Error())
		rep.Failed = sortedCopy(all)
	} else {
		for _, n := range install {
			if state[n] != "" {
				rep.Upgraded = append(rep.Upgraded, n)
			} else {
				rep.Failed = append(rep.Failed, n)
			}
		}
		for _, n := range remove {
			if state[n] == "" {
				rep.Upgraded = append(rep.Upgraded, n)
			} else {
				rep.Failed = append(rep.Failed, n)
			}
		}
		sort.Strings(rep.Upgraded)
		sort.Strings(rep.Failed)
	}
	rep.LogTail = tail.String()
	if runErr == nil && ctx.Err() != nil {
		runErr = ctx.Err()
	}
	return rep, runErr
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

// --- apt -------------------------------------------------------------------

type aptState struct{ a *APT }

func (s aptState) Name() string { return NameAPT }

func (s aptState) Installed(ctx context.Context, names []string) (map[string]string, error) {
	if err := ValidateStateNames(NameAPT, names); err != nil {
		return nil, err
	}
	args := append([]string{"-W", "-f", "${Package}\t${Architecture}\t${db:Status-Abbrev}\t${Version}\n", "--"}, names...)
	res, err := s.a.Sys.run(ctx, "dpkg-query", args, nil, nil)
	if err != nil {
		return nil, err
	}
	// Exit 1: some names are unknown (reported on stderr); the rest is valid.
	if res.ExitCode != 0 && res.ExitCode != 1 {
		return nil, fmt.Errorf("dpkg-query exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	return MatchDpkgQuery(names, ParseDpkgQuery(res.Stdout)), nil
}

func (s aptState) Install(ctx context.Context, names []string, onLine func(string)) (Result, error) {
	if err := ValidateStateNames(NameAPT, names); err != nil {
		return Result{}, err
	}
	args := append(s.a.opts(), "install", "--")
	return s.a.Sys.runIsolated(ctx, "apt-get", append(args, names...), s.a.env(), onLine)
}

func (s aptState) Remove(ctx context.Context, names []string, onLine func(string)) (Result, error) {
	if err := ValidateStateNames(NameAPT, names); err != nil {
		return Result{}, err
	}
	args := append(s.a.opts(), "remove", "--")
	return s.a.Sys.runIsolated(ctx, "apt-get", append(args, names...), s.a.env(), onLine)
}

// DpkgEntry is one line of the dpkg-query output.
type DpkgEntry struct {
	Name, Arch, Status, Version string
}

// ParseDpkgQuery parses "dpkg-query -W -f '${Package}\t${Architecture}\t${db:Status-Abbrev}\t${Version}\n'".
func ParseDpkgQuery(out string) []DpkgEntry {
	var res []DpkgEntry
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 4 || f[0] == "" {
			continue
		}
		res = append(res, DpkgEntry{Name: f[0], Arch: f[1], Status: strings.TrimSpace(f[2]), Version: strings.TrimSpace(f[3])})
	}
	return res
}

// MatchDpkgQuery maps the requested names (optionally "name:arch") to the
// installed version. Only status "ii" / "hi" (installed, also on hold)
// counts; "rc" (removed, configuration left) is absent.
func MatchDpkgQuery(names []string, entries []DpkgEntry) map[string]string {
	out := make(map[string]string, len(names))
	for _, n := range names {
		base, arch, _ := strings.Cut(n, ":")
		out[n] = ""
		for _, e := range entries {
			if e.Name != base || (arch != "" && e.Arch != arch) {
				continue
			}
			if len(e.Status) >= 2 && e.Status[1] == 'i' && (e.Status[0] == 'i' || e.Status[0] == 'h') {
				if out[n] == "" || CompareVersions(e.Version, out[n]) > 0 {
					out[n] = e.Version
				}
			}
		}
	}
	return out
}

// --- dnf / rpm -------------------------------------------------------------

type dnfState struct{ sys *System }

func (dnfState) Name() string { return NameDNF }

func (s dnfState) Installed(ctx context.Context, names []string) (map[string]string, error) {
	if err := ValidateStateNames(NameDNF, names); err != nil {
		return nil, err
	}
	args := append([]string{"-q", "--qf", `%{NAME}\t%{ARCH}\t%|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\n`}, names...)
	res, err := s.sys.run(ctx, "rpm", args, nil, nil)
	if err != nil {
		return nil, err
	}
	// rpm -q exits with the number of names that are not installed.
	if res.ExitCode < 0 || res.ExitCode > len(names) {
		return nil, fmt.Errorf("rpm -q exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	return MatchRPMQuery(names, res.Stdout), nil
}

func (s dnfState) Install(ctx context.Context, names []string, onLine func(string)) (Result, error) {
	if err := ValidateStateNames(NameDNF, names); err != nil {
		return Result{}, err
	}
	return s.sys.runIsolated(ctx, "dnf", append([]string{"-y", "install"}, names...), nil, onLine)
}

func (s dnfState) Remove(ctx context.Context, names []string, onLine func(string)) (Result, error) {
	if err := ValidateStateNames(NameDNF, names); err != nil {
		return Result{}, err
	}
	return s.sys.runIsolated(ctx, "dnf", append([]string{"-y", "remove"}, names...), nil, onLine)
}

// MatchRPMQuery parses "rpm -q --qf '%{NAME}\t%{ARCH}\t<evr>\n'" output and
// maps the requested names ("name" or "name.arch") to the highest installed
// version. "package x is not installed" lines are ignored.
func MatchRPMQuery(names []string, out string) map[string]string {
	type ent struct{ name, arch, evr string }
	var ents []ent
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 3 || f[0] == "" {
			continue
		}
		ents = append(ents, ent{f[0], f[1], strings.TrimSpace(f[2])})
	}
	res := make(map[string]string, len(names))
	for _, n := range names {
		res[n] = ""
		for _, e := range ents {
			if n != e.name && n != e.name+"."+e.arch {
				continue
			}
			if res[n] == "" || CompareVersions(e.evr, res[n]) > 0 {
				res[n] = e.evr
			}
		}
	}
	return res
}

// --- pacman ----------------------------------------------------------------

type pacmanState struct{ sys *System }

func (pacmanState) Name() string { return NamePacman }

func (s pacmanState) Installed(ctx context.Context, names []string) (map[string]string, error) {
	if err := ValidateStateNames(NamePacman, names); err != nil {
		return nil, err
	}
	res, err := s.sys.run(ctx, "pacman", append([]string{"-Q", "--"}, names...), nil, nil)
	if err != nil {
		return nil, err
	}
	// Exit 1: at least one package was not found (reported on stderr).
	if res.ExitCode != 0 && res.ExitCode != 1 {
		return nil, fmt.Errorf("pacman -Q exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	return MatchPacmanQuery(names, res.Stdout), nil
}

func (s pacmanState) Install(ctx context.Context, names []string, onLine func(string)) (Result, error) {
	if err := ValidateStateNames(NamePacman, names); err != nil {
		return Result{}, err
	}
	return s.sys.runIsolated(ctx, "pacman", append([]string{"-S", "--needed", "--noconfirm", "--noprogressbar", "--"}, names...), nil, onLine)
}

func (s pacmanState) Remove(ctx context.Context, names []string, onLine func(string)) (Result, error) {
	if err := ValidateStateNames(NamePacman, names); err != nil {
		return Result{}, err
	}
	return s.sys.runIsolated(ctx, "pacman", append([]string{"-R", "--noconfirm", "--noprogressbar", "--"}, names...), nil, onLine)
}

// MatchPacmanQuery parses "pacman -Q" output ("name version" lines).
func MatchPacmanQuery(names []string, out string) map[string]string {
	inst := map[string]string{}
	for _, l := range lines(out) {
		f := strings.Fields(l)
		if len(f) == 2 {
			inst[f[0]] = f[1]
		}
	}
	res := make(map[string]string, len(names))
	for _, n := range names {
		res[n] = inst[n]
	}
	return res
}
