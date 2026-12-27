package drift

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// NTP is the "ntp" kind: time synchronization.
//
// Spec: {"servers": ["0.pool.ntp.org", "10.0.0.1"], "require_synchronized": true,
// "max_offset_seconds": 0.5}
//
//   - servers: the time servers the active service must use (order does not
//     matter). Empty = servers are not managed.
//   - require_synchronized: a time service must be active and synchronized.
//   - max_offset_seconds: absolute clock offset limit (0 = not checked).
//
// Reconcile configures the servers (TimeSyncConfigure: managed drop-in for
// chrony or systemd-timesyncd, service restart). An unsynchronized clock or a
// large offset with correct servers cannot be fixed automatically.
type NTP struct{}

// NTPSpec is the spec of the ntp kind.
type NTPSpec struct {
	Servers             []string `json:"servers"`
	RequireSynchronized bool     `json:"require_synchronized"`
	MaxOffsetSeconds    float64  `json:"max_offset_seconds"`
}

// NTPObserved is the observed state.
type NTPObserved struct {
	Service       string   `json:"service"`
	Synchronized  bool     `json:"synchronized"`
	OffsetSeconds float64  `json:"offset_seconds"`
	Servers       []string `json:"servers"`
	Timezone      string   `json:"timezone,omitempty"`
}

var hostnameRe = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*\.?$`)

// Name implements Kind.
func (NTP) Name() string { return "ntp" }

// Description implements Kind.
func (NTP) Description() string { return "Time synchronization (NTP servers, synchronized clock)" }

// Schema implements Kind.
func (NTP) Schema() []byte {
	return []byte(`{"type":"object","additionalProperties":false,"properties":{` +
		`"servers":{"type":"array","maxItems":10,"uniqueItems":true,"items":{"type":"string","maxLength":253}},` +
		`"require_synchronized":{"type":"boolean"},` +
		`"max_offset_seconds":{"type":"number","minimum":0,"maximum":3600}}}`)
}

// ValidateTimeServer accepts a host name or an IP address.
func ValidateTimeServer(s string) (string, error) {
	if a, err := netip.ParseAddr(s); err == nil {
		if a.Zone() != "" {
			return "", fmt.Errorf("invalid time server %q", truncate(s, 64))
		}
		return a.String(), nil
	}
	if len(s) > 253 || !hostnameRe.MatchString(s) {
		return "", fmt.Errorf("invalid time server %q", truncate(s, 64))
	}
	return strings.ToLower(strings.TrimSuffix(s, ".")), nil
}

func (NTP) parse(spec json.RawMessage) (NTPSpec, error) {
	var s NTPSpec
	err := decodeStrict(spec, &s)
	return s, err
}

// Validate implements Kind.
func (k NTP) Validate(spec json.RawMessage, lim Limits) (json.RawMessage, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	if len(s.Servers) > lim.MaxNTPServers {
		return nil, fmt.Errorf("at most %d time servers allowed", lim.MaxNTPServers)
	}
	out := NTPSpec{Servers: []string{}, RequireSynchronized: s.RequireSynchronized, MaxOffsetSeconds: s.MaxOffsetSeconds}
	for _, srv := range s.Servers {
		n, err := ValidateTimeServer(srv)
		if err != nil {
			return nil, err
		}
		if slices.Contains(out.Servers, n) {
			return nil, fmt.Errorf("duplicate time server %q", n)
		}
		out.Servers = append(out.Servers, n)
	}
	if math.IsNaN(s.MaxOffsetSeconds) || s.MaxOffsetSeconds < 0 || s.MaxOffsetSeconds > 3600 {
		return nil, errors.New("max_offset_seconds must be between 0 and 3600")
	}
	if len(out.Servers) == 0 && !out.RequireSynchronized && out.MaxOffsetSeconds == 0 {
		return nil, errors.New("the item checks nothing: set servers, require_synchronized or max_offset_seconds")
	}
	return mustJSON(out), nil
}

// ObserveAction implements Kind.
func (k NTP) ObserveAction(spec json.RawMessage) (Action, func(*agentv1.ActionResult) (json.RawMessage, error), error) {
	if _, err := k.parse(spec); err != nil {
		return Action{}, nil, err
	}
	act := Action{
		Summary: "read time synchronization status",
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_TimeSync{TimeSync: &agentv1.TimeSyncAction{
				Op: &agentv1.TimeSyncAction_Status_{Status: &agentv1.TimeSyncAction_Status{}},
			}}
		},
	}
	return act, decodeTimeSync, nil
}

func decodeTimeSync(res *agentv1.ActionResult) (json.RawMessage, error) {
	st := res.GetTimeSyncStatus()
	if st == nil {
		return nil, errors.New("agent returned no time sync status")
	}
	obs := NTPObserved{
		Service: truncate(st.GetService(), 64), Synchronized: st.GetSynchronized(),
		OffsetSeconds: st.GetOffsetSeconds(), Servers: []string{}, Timezone: truncate(st.GetTimezone(), 64),
	}
	if math.IsNaN(obs.OffsetSeconds) || math.IsInf(obs.OffsetSeconds, 0) {
		obs.OffsetSeconds = 0
	}
	for i, s := range st.GetServers() {
		if i >= 32 {
			break
		}
		if n, err := ValidateTimeServer(s); err == nil {
			obs.Servers = append(obs.Servers, n)
		} else {
			obs.Servers = append(obs.Servers, truncate(s, 64))
		}
	}
	return mustJSON(obs), nil
}

// Compare implements Kind.
func (k NTP) Compare(spec, observed json.RawMessage) ([]Diff, error) {
	s, err := k.parse(spec)
	if err != nil {
		return nil, err
	}
	var obs NTPObserved
	if err := json.Unmarshal(observed, &obs); err != nil {
		return nil, fmt.Errorf("invalid observed state: %w", err)
	}
	var diffs []Diff
	if len(s.Servers) > 0 && !sameSet(s.Servers, obs.Servers) {
		diffs = append(diffs, Diff{Path: "servers", Expected: joinSorted(s.Servers), Actual: joinSorted(obs.Servers)})
	}
	if s.RequireSynchronized {
		if obs.Service == "" || obs.Service == "none" {
			diffs = append(diffs, Diff{Path: "service", Expected: "active time service", Actual: "none"})
		}
		if !obs.Synchronized {
			diffs = append(diffs, Diff{Path: "synchronized", Expected: "true", Actual: "false"})
		}
	}
	if s.MaxOffsetSeconds > 0 && math.Abs(obs.OffsetSeconds) > s.MaxOffsetSeconds {
		diffs = append(diffs, Diff{Path: "offset_seconds",
			Expected: "<= " + strconv.FormatFloat(s.MaxOffsetSeconds, 'g', -1, 64),
			Actual:   strconv.FormatFloat(obs.OffsetSeconds, 'g', 6, 64)})
	}
	return sanitizeDiffs(diffs), nil
}

// ReconcileAction implements Kind.
func (k NTP) ReconcileAction(spec, observed json.RawMessage, _ Limits) (Action, error) {
	s, err := k.parse(spec)
	if err != nil {
		return Action{}, err
	}
	if len(s.Servers) == 0 {
		return Action{}, fmt.Errorf("%w: no time servers configured in the item", ErrNotReconcilable)
	}
	var obs NTPObserved
	if len(observed) > 0 {
		if err := json.Unmarshal(observed, &obs); err != nil {
			return Action{}, fmt.Errorf("invalid observed state: %w", err)
		}
	}
	if obs.Service == "ntpd" {
		return Action{}, fmt.Errorf("%w: ntpd is not supported, use chrony or systemd-timesyncd", ErrNotReconcilable)
	}
	servers := slices.Clone(s.Servers)
	return Action{
		Summary: cleanMsg("configure time servers "+joinCleanBounded(servers, ", ", maxSummaryLen), maxSummaryLen),
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_TimeSyncConfigure{TimeSyncConfigure: &agentv1.TimeSyncConfigure{Servers: servers}}
		},
	}, nil
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

func joinSorted(s []string) string {
	if len(s) == 0 {
		return "<none>"
	}
	x := slices.Clone(s)
	slices.Sort(x)
	return joinCleanBounded(x, ", ", maxDiffValueLen)
}
