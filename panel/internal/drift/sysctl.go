package drift

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Sysctl is the "sysctl" kind: kernel parameters with fixed values.
//
// Spec: {"values": {"net.ipv4.ip_forward": "1", "vm.swappiness": "10"}}
//
// Keys are normalized to the dotted notation, values the way "sysctl -n"
// prints them (trimmed, runs of blanks/tabs collapsed), so "4096 87380  6291456"
// and "4096\t87380 6291456" are equal. Reconcile applies all values of the
// spec and persists them in the agent's managed sysctl drop-in.
type Sysctl struct{}

// SysctlSpec is the spec of the sysctl kind.
type SysctlSpec struct {
	Values map[string]string `json:"values"`
}

// SysctlObserved is the observed state.
type SysctlObserved struct {
	// Values read from the server; keys missing on the server are absent.
	Values map[string]string `json:"values"`
}

// Same rules as the agent (config_state.proto): [a-z0-9_.-/]+, max 128, no
// "..", no leading/trailing separator. Normalized to "." as separator.
var sysctlKeyRe = regexp.MustCompile(`^[a-z0-9_-]+(\.[a-z0-9_-]+)+$`)

const maxSysctlValue = 4096

// Name implements Kind.
func (Sysctl) Name() string { return "sysctl" }

// Description implements Kind.
func (Sysctl) Description() string { return "Kernel parameters (sysctl), applied and persisted" }

// Schema implements Kind.
func (Sysctl) Schema() []byte {
	return []byte(`{"type":"object","additionalProperties":false,"required":["values"],` +
		`"properties":{"values":{"type":"object","minProperties":1,` +
		`"propertyNames":{"pattern":"^[a-z0-9_-]+([./][a-z0-9_-]+)+$","maxLength":128},` +
		`"additionalProperties":{"type":"string","maxLength":4096}}}}`)
}

// NormalizeSysctlKey converts "net/ipv4/ip_forward" to "net.ipv4.ip_forward"
// and validates it.
func NormalizeSysctlKey(k string) (string, error) {
	n := strings.ReplaceAll(k, "/", ".")
	if len(n) > 128 || !sysctlKeyRe.MatchString(n) || strings.Contains(n, "..") {
		return "", fmt.Errorf("invalid sysctl key %q", truncate(k, 64))
	}
	return n, nil
}

// NormalizeSysctlValue trims and collapses whitespace like "sysctl -n".
func NormalizeSysctlValue(v string) (string, error) {
	if len(v) > maxSysctlValue {
		return "", errors.New("sysctl value too long")
	}
	for _, r := range v {
		if r == '\n' || r == '\r' || (r != '\t' && !unicode.IsPrint(r)) {
			return "", errors.New("sysctl value must be printable without newline")
		}
	}
	return strings.Join(strings.Fields(v), " "), nil
}

func (Sysctl) parse(spec json.RawMessage) (SysctlSpec, error) {
	var s SysctlSpec
	err := decodeStrict(spec, &s)
	return s, err
}

// Validate implements Kind.
func (k Sysctl) Validate(spec json.RawMessage, lim Limits) (json.RawMessage, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	if len(s.Values) == 0 {
		return nil, errors.New("values must not be empty")
	}
	if len(s.Values) > lim.MaxSysctlKeys {
		return nil, fmt.Errorf("at most %d sysctl keys allowed", lim.MaxSysctlKeys)
	}
	out := SysctlSpec{Values: make(map[string]string, len(s.Values))}
	for key, v := range s.Values {
		nk, err := NormalizeSysctlKey(key)
		if err != nil {
			return nil, err
		}
		nv, err := NormalizeSysctlValue(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", nk, err)
		}
		if _, dup := out.Values[nk]; dup {
			return nil, fmt.Errorf("duplicate sysctl key %q", nk)
		}
		out.Values[nk] = nv
	}
	return mustJSON(out), nil
}

// ObserveAction implements Kind.
func (k Sysctl) ObserveAction(spec json.RawMessage) (Action, func(*agentv1.ActionResult) (json.RawMessage, error), error) {
	s, err := k.parse(spec)
	if err != nil {
		return Action{}, nil, err
	}
	keys := sortedKeys(s.Values)
	act := Action{
		Summary: fmt.Sprintf("read %d sysctl keys", len(keys)),
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Sysctl{Sysctl: &agentv1.SysctlAction{
				Op: &agentv1.SysctlAction_Get_{Get: &agentv1.SysctlAction_Get{Keys: keys}},
			}}
		},
	}
	decode := func(res *agentv1.ActionResult) (json.RawMessage, error) {
		v := res.GetSysctlValues()
		if v == nil {
			return nil, errors.New("agent returned no sysctl values")
		}
		obs := SysctlObserved{Values: make(map[string]string, min(len(v.GetValues()), len(s.Values)))}
		for key, val := range v.GetValues() {
			nk, err := NormalizeSysctlKey(key)
			if err != nil {
				continue // ignore anything we did not ask for in a form we do not accept
			}
			if _, asked := s.Values[nk]; !asked {
				continue
			}
			nv, err := NormalizeSysctlValue(val)
			if err != nil {
				nv = truncate(val, 256)
			}
			obs.Values[nk] = nv
		}
		return mustJSON(obs), nil
	}
	return act, decode, nil
}

// Compare implements Kind.
func (k Sysctl) Compare(spec, observed json.RawMessage) ([]Diff, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	var obs SysctlObserved
	if err := json.Unmarshal(observed, &obs); err != nil {
		return nil, fmt.Errorf("invalid observed state: %w", err)
	}
	var diffs []Diff
	for _, key := range sortedKeys(s.Values) {
		want := s.Values[key]
		got, ok := obs.Values[key]
		switch {
		case !ok:
			diffs = append(diffs, Diff{Path: "values." + key, Expected: want, Actual: "<missing>"})
		case got != want:
			diffs = append(diffs, Diff{Path: "values." + key, Expected: want, Actual: got})
		}
	}
	return sanitizeDiffs(diffs), nil
}

// ReconcileAction implements Kind. All values of the spec are applied (and
// persisted) so the managed drop-in always contains the complete item.
func (k Sysctl) ReconcileAction(spec, _ json.RawMessage, _ Limits) (Action, error) {
	s, err := k.parse(spec)
	if err != nil {
		return Action{}, err
	}
	values := make(map[string]string, len(s.Values))
	for key, v := range s.Values {
		values[key] = v
	}
	return Action{
		Summary: fmt.Sprintf("apply and persist %d sysctl values", len(values)),
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Sysctl{Sysctl: &agentv1.SysctlAction{
				Op: &agentv1.SysctlAction_Apply_{Apply: &agentv1.SysctlAction_Apply{Values: values, Persist: true}},
			}}
		},
	}, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func truncate(s string, n int) string {
	return textutil.Clean(s, n)
}
