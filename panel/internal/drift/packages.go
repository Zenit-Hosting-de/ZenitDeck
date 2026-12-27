package drift

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Packages is the "packages" kind: packages that must be installed or absent.
//
// Spec: {"installed": ["htop", "chrony"], "absent": ["telnet"]}
//
// Versions are not managed (OS updates are a rollout of their own).
// Reconcile installs the missing and removes the unwanted packages in one
// PackageStateAction.ensure.
type Packages struct{}

// PackagesSpec is the spec of the packages kind.
type PackagesSpec struct {
	Installed []string `json:"installed"`
	Absent    []string `json:"absent"`
}

// PackagesObserved is the observed state.
type PackagesObserved struct {
	// Name -> installed version; "" = not installed.
	Versions map[string]string `json:"versions"`
	Manager  string            `json:"manager,omitempty"`
}

// Same rule as panel/internal/updates (Debian, RPM and Arch names with an
// optional ":arch" qualifier); the agent validates again.
var packageNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._@-]{0,127}(:[a-z0-9_]{1,16})?$`)

// Name implements Kind.
func (Packages) Name() string { return "packages" }

// Description implements Kind.
func (Packages) Description() string { return "Packages that must be installed or absent" }

// Schema implements Kind.
func (Packages) Schema() []byte {
	return []byte(`{"type":"object","additionalProperties":false,"properties":{` +
		`"installed":{"type":"array","uniqueItems":true,"items":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9+._@-]{0,127}(:[a-z0-9_]{1,16})?$"}},` +
		`"absent":{"type":"array","uniqueItems":true,"items":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9+._@-]{0,127}(:[a-z0-9_]{1,16})?$"}}}}`)
}

func (Packages) parse(spec json.RawMessage) (PackagesSpec, error) {
	var s PackagesSpec
	err := decodeStrict(spec, &s)
	return s, err
}

// Validate implements Kind.
func (k Packages) Validate(spec json.RawMessage, lim Limits) (json.RawMessage, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	if len(s.Installed)+len(s.Absent) == 0 {
		return nil, errors.New("installed and absent must not both be empty")
	}
	if len(s.Installed)+len(s.Absent) > lim.MaxPackages {
		return nil, fmt.Errorf("at most %d packages allowed", lim.MaxPackages)
	}
	seen := map[string]string{}
	check := func(list []string, field string) ([]string, error) {
		out := make([]string, 0, len(list))
		for _, n := range list {
			if !packageNameRe.MatchString(n) {
				return nil, fmt.Errorf("invalid package name %q", truncate(n, 64))
			}
			if prev, dup := seen[n]; dup {
				if prev == field {
					return nil, fmt.Errorf("duplicate package %q", n)
				}
				return nil, fmt.Errorf("package %q is listed as installed and absent", n)
			}
			seen[n] = field
			out = append(out, n)
		}
		slices.Sort(out)
		return out, nil
	}
	out := PackagesSpec{}
	if out.Installed, err = check(s.Installed, "installed"); err != nil {
		return nil, err
	}
	if out.Absent, err = check(s.Absent, "absent"); err != nil {
		return nil, err
	}
	return mustJSON(out), nil
}

func (s PackagesSpec) names() []string {
	return append(slices.Clone(s.Installed), s.Absent...)
}

// ObserveAction implements Kind.
func (k Packages) ObserveAction(spec json.RawMessage) (Action, func(*agentv1.ActionResult) (json.RawMessage, error), error) {
	s, err := k.parse(spec)
	if err != nil {
		return Action{}, nil, err
	}
	names := s.names()
	act := Action{
		Summary: fmt.Sprintf("query %d packages", len(names)),
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_PackageState{PackageState: &agentv1.PackageStateAction{
				Op: &agentv1.PackageStateAction_Query_{Query: &agentv1.PackageStateAction_Query{Names: names}},
			}}
		},
	}
	decode := func(res *agentv1.ActionResult) (json.RawMessage, error) {
		ps := res.GetPackageStates()
		if ps == nil {
			return nil, errors.New("agent returned no package states")
		}
		obs := PackagesObserved{Versions: make(map[string]string, len(names)), Manager: truncate(ps.GetManager(), 32)}
		got := ps.GetInstalledVersions()
		for _, n := range names {
			obs.Versions[n] = truncate(got[n], 128) // missing entry = not installed
		}
		return mustJSON(obs), nil
	}
	return act, decode, nil
}

// Compare implements Kind.
func (k Packages) Compare(spec, observed json.RawMessage) ([]Diff, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	var obs PackagesObserved
	if err := json.Unmarshal(observed, &obs); err != nil {
		return nil, fmt.Errorf("invalid observed state: %w", err)
	}
	var diffs []Diff
	for _, n := range s.Installed {
		if obs.Versions[n] == "" {
			diffs = append(diffs, Diff{Path: "installed." + n, Expected: "installed", Actual: "absent"})
		}
	}
	for _, n := range s.Absent {
		if v := obs.Versions[n]; v != "" {
			diffs = append(diffs, Diff{Path: "absent." + n, Expected: "absent", Actual: "installed " + truncate(v, 128)})
		}
	}
	return sanitizeDiffs(diffs), nil
}

// ReconcileAction implements Kind.
func (k Packages) ReconcileAction(spec, observed json.RawMessage, lim Limits) (Action, error) {
	s, err := k.parse(spec)
	if err != nil {
		return Action{}, err
	}
	var obs PackagesObserved
	if err := json.Unmarshal(observed, &obs); err != nil {
		return Action{}, fmt.Errorf("invalid observed state: %w", err)
	}
	var install, remove []string
	for _, n := range s.Installed {
		if obs.Versions[n] == "" {
			install = append(install, n)
		}
	}
	for _, n := range s.Absent {
		if obs.Versions[n] != "" {
			remove = append(remove, n)
		}
	}
	if len(install)+len(remove) == 0 {
		return Action{}, errors.New("nothing to reconcile")
	}
	timeout := uint32(lim.PackagesTimeout.Seconds())
	parts := []string{}
	if len(install) > 0 {
		parts = append(parts, "install "+joinCleanBounded(install, " ", maxSummaryLen))
	}
	if len(remove) > 0 {
		parts = append(parts, "remove "+joinCleanBounded(remove, " ", maxSummaryLen))
	}
	return Action{
		Summary: cleanMsg(strings.Join(parts, "; "), maxSummaryLen),
		Long:    true,
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_PackageState{PackageState: &agentv1.PackageStateAction{
				Op: &agentv1.PackageStateAction_Ensure_{Ensure: &agentv1.PackageStateAction_Ensure{
					Install: install, Remove: remove, TimeoutSeconds: timeout,
				}},
			}}
		},
		Check: func(res *agentv1.ActionResult) error {
			rep := res.GetUpgradeReport()
			if rep == nil {
				return nil
			}
			if failed := rep.GetFailed(); len(failed) > 0 {
				if joined := joinCleanBounded(failed, " ", 500); joined != "" {
					return fmt.Errorf("packages not in the desired state: %s", joined)
				}
				return errors.New("packages not in the desired state")
			}
			if msg := rep.GetError(); msg != "" {
				if cleaned := cleanMsg(msg, 500); cleaned != "" {
					return errors.New(cleaned)
				}
				return errors.New("package reconcile failed")
			}
			return nil
		},
	}, nil
}
