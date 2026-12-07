package pkgmgr

import (
	"context"
	"fmt"
	"sort"
)

// upgradeFlow is the backend independent part of Upgrade:
//
//  1. list the pending updates (security only for ModeSecurity) and select
//     the targets,
//  2. run the backend command, streaming output to progress and the tail,
//  3. optionally autoremove,
//  4. list again: targets no longer pending are "upgraded", the rest "failed",
//  5. determine whether a reboot is required.
//
// Comparing the pending lists instead of parsing installer output works the
// same for all backends and tolerates locale or format changes.
type upgradeFlow struct {
	list       func(ctx context.Context, securityOnly bool) (*UpgradeList, error)
	run        func(ctx context.Context, targets []string, onLine func(string)) (Result, error)
	autoremove func(ctx context.Context, onLine func(string)) (Result, error)
	reboot     func(ctx context.Context) (*RebootInfo, error)
	tool       string
}

func (f upgradeFlow) do(ctx context.Context, mode Mode, names []string, autoremove bool, progress func(string)) (*Report, error) {
	securityOnly := mode == ModeSecurity
	before, err := f.list(ctx, securityOnly)
	if err != nil {
		return nil, fmt.Errorf("list updates: %w", err)
	}
	targets := selectTargets(before.Upgrades, mode, names)

	tail := &TailBuffer{Max: MaxLogTail}
	onLine := func(l string) {
		tail.Line(l)
		if progress != nil {
			progress(l)
		}
	}
	rep := &Report{}
	res, err := f.run(ctx, targets, onLine)
	rep.ExitCode = res.ExitCode
	if err != nil {
		rep.LogTail = tail.String()
		rep.Failed = targets
		return rep, fmt.Errorf("%s: %w", f.tool, err)
	}
	var runErr error
	if res.ExitCode != 0 {
		runErr = fmt.Errorf("%s exited with status %d: %s", f.tool, res.ExitCode, lastLine(res.Stderr+"\n"+res.Stdout))
	}
	if autoremove && runErr == nil && f.autoremove != nil {
		ar, err := f.autoremove(ctx, onLine)
		if err == nil && ar.ExitCode != 0 {
			err = fmt.Errorf("exit status %d", ar.ExitCode)
		}
		if err != nil {
			onLine("autoremove failed: " + err.Error())
		}
	}

	after, lerr := f.list(ctx, securityOnly)
	switch {
	case lerr != nil:
		onLine("listing updates after the upgrade failed: " + lerr.Error())
		if runErr == nil {
			rep.Upgraded = targets
		} else {
			rep.Failed = targets
		}
	default:
		pending := map[string]bool{}
		for _, u := range after.Upgrades {
			pending[u.Name] = true
		}
		for _, t := range targets {
			if pending[t] {
				rep.Failed = append(rep.Failed, t)
			} else {
				rep.Upgraded = append(rep.Upgraded, t)
			}
		}
	}
	if f.reboot != nil && ctx.Err() == nil {
		if ri, err := f.reboot(ctx); err == nil {
			rep.RebootRequired = ri.Required
		}
	}
	rep.LogTail = tail.String()
	if runErr == nil && ctx.Err() != nil {
		runErr = ctx.Err()
	}
	return rep, runErr
}

// selectTargets returns the unique, sorted package names an upgrade is
// expected to update. For ModeNames only listed names (without arch
// qualifier) that are pending count.
func selectTargets(pending []Upgrade, mode Mode, names []string) []string {
	want := map[string]bool{}
	for _, n := range names {
		want[baseName(n)] = true
	}
	set := map[string]bool{}
	for _, u := range pending {
		if mode == ModeNames && !want[u.Name] {
			continue
		}
		set[u.Name] = true
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
