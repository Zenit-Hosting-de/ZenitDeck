package firewall

import (
	"fmt"
	"net/netip"
	"sort"
)

// WarningKind names the traffic a warning is about.
type WarningKind string

// Warning kinds.
const (
	KindSSH        WarningKind = "ssh"
	KindPanel      WarningKind = "panel"
	KindKubernetes WarningKind = "kubernetes"
)

// Severity of a warning.
type Severity string

// Severities.
const (
	// SeverityRestricted: allowed only for some addresses or interfaces.
	SeverityRestricted Severity = "restricted"
	// SeverityBlocked: blocked for every address.
	SeverityBlocked Severity = "blocked"
)

// Warning reports essential traffic a ruleset blocks or restricts.
type Warning struct {
	Code      string      `json:"code"`
	Kind      WarningKind `json:"kind"`
	Severity  Severity    `json:"severity"`
	Direction Direction   `json:"direction"`
	Protocol  Protocol    `json:"protocol"`
	Port      uint16      `json:"port"`
	// RuleIndex is the deciding rule (0-based), -1 = default policy.
	RuleIndex int    `json:"rule_index"`
	Message   string `json:"message"`
}

// Analysis is the context of the lockout analysis.
type Analysis struct {
	SSHPorts  []uint16
	PanelPort uint16
	// PanelPrefixes are the panel addresses; empty = unknown (any).
	PanelPrefixes   []netip.Prefix
	Kubernetes      bool
	KubernetesPorts []PortSpec
}

type flow struct {
	kind      WarningKind
	direction Direction
	protocol  Protocol
	port      uint16
	// peers: known remote addresses; nil = any address.
	peers []netip.Prefix
	label string
}

// Analyze returns the warnings of a canonical ruleset, sorted by kind,
// direction, protocol and port.
func Analyze(rs Ruleset, a Analysis) []Warning {
	var flows []flow
	for _, p := range a.SSHPorts {
		flows = append(flows, flow{kind: KindSSH, direction: DirectionIn, protocol: ProtocolTCP, port: p, label: "SSH"})
	}
	if a.PanelPort != 0 {
		flows = append(flows, flow{kind: KindPanel, direction: DirectionOut, protocol: ProtocolTCP, port: a.PanelPort,
			peers: a.PanelPrefixes, label: "the agent connection to the panel"})
	}
	if a.Kubernetes {
		for _, ps := range a.KubernetesPorts {
			for p := uint32(ps.Range.From); p <= uint32(ps.Range.Last()); p++ {
				for _, d := range []Direction{DirectionIn, DirectionOut} {
					flows = append(flows, flow{kind: KindKubernetes, direction: d, protocol: ps.Protocol, port: uint16(p), label: "Kubernetes"})
				}
			}
		}
	}
	seen := map[string]bool{}
	var out []Warning
	for _, f := range flows {
		key := fmt.Sprintf("%s/%s/%s/%d", f.kind, f.direction, f.protocol, f.port)
		if seen[key] {
			continue
		}
		seen[key] = true
		if w, ok := evaluate(rs, f); ok {
			out = append(out, w)
		}
	}
	SortWarnings(out)
	return out
}

// SortWarnings sorts warnings deterministically.
func SortWarnings(ws []Warning) {
	sort.SliceStable(ws, func(i, j int) bool {
		a, b := ws[i], ws[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Direction != b.Direction {
			return a.Direction < b.Direction
		}
		if a.Protocol != b.Protocol {
			return a.Protocol < b.Protocol
		}
		return a.Port < b.Port
	})
}

type coverage int

const (
	covNone coverage = iota
	covPartial
	covFull
)

// evaluate simulates first-match evaluation for one flow. A rule matching the
// flow for all addresses decides; rules matching only some addresses make the
// result "restricted".
func evaluate(rs Ruleset, f flow) (Warning, bool) {
	partialBlock, partialAllow := -1, -1
	decided, decider := Verdict(""), -1
	for i, r := range rs.Rules {
		c := match(r, f)
		if c == covNone {
			continue
		}
		if c == covFull {
			decided, decider = r.Action, i
			break
		}
		if r.Action == VerdictAccept {
			if partialAllow < 0 {
				partialAllow = i
			}
		} else if partialBlock < 0 {
			partialBlock = i
		}
	}
	if decider < 0 {
		decided = VerdictAccept // outgoing default
		if f.direction == DirectionIn && rs.InputPolicy != PolicyAccept {
			decided = VerdictDrop
		}
	}
	w := Warning{Kind: f.kind, Direction: f.direction, Protocol: f.protocol, Port: f.port, RuleIndex: decider}
	where := "the default policy"
	if decider >= 0 {
		where = fmt.Sprintf("rule %d (%s)", decider+1, rs.Rules[decider].ID)
	}
	what := fmt.Sprintf("%s (%d/%s %s)", f.label, f.port, f.protocol, dirWord(f.direction))
	switch {
	case decided == VerdictAccept && partialBlock < 0:
		return Warning{}, false
	case decided == VerdictAccept:
		w.Severity, w.RuleIndex = SeverityRestricted, partialBlock
		w.Message = fmt.Sprintf("%s is blocked for some addresses by rule %d (%s)", what, partialBlock+1, rs.Rules[partialBlock].ID)
	case partialAllow >= 0:
		w.Severity, w.RuleIndex = SeverityRestricted, partialAllow
		w.Message = fmt.Sprintf("%s is only allowed for some addresses (rule %d, %s); everything else is blocked by %s",
			what, partialAllow+1, rs.Rules[partialAllow].ID, where)
	default:
		w.Severity = SeverityBlocked
		w.Message = fmt.Sprintf("%s is blocked by %s", what, where)
	}
	w.Code = string(f.kind) + "_" + string(w.Severity)
	return w, true
}

func dirWord(d Direction) string {
	if d == DirectionOut {
		return "outgoing"
	}
	return "incoming"
}

// match returns how much of the flow a rule matches.
func match(r Rule, f flow) coverage {
	if r.Direction != f.direction {
		return covNone
	}
	if r.Protocol != ProtocolAny && r.Protocol != f.protocol {
		return covNone
	}
	if len(r.Ports) > 0 {
		in := false
		for _, p := range r.Ports {
			if p.Contains(f.port) {
				in = true
				break
			}
		}
		if !in {
			return covNone
		}
	}
	c := covFull
	// Local addresses and interfaces of the server are unknown to the panel.
	if len(r.local()) > 0 || r.Interface != "" {
		c = covPartial
	}
	remote := r.remote()
	if len(remote) == 0 {
		return c
	}
	rp := prefixesOf(remote)
	if len(rp) == 0 {
		return covPartial
	}
	if f.peers == nil {
		return covPartial // the remote side may be any address
	}
	all, some := true, false
	for _, peer := range f.peers {
		covered := false
		for _, p := range rp {
			if p.Overlaps(peer) {
				some = true
				if p.Bits() <= peer.Bits() && p.Contains(peer.Addr()) {
					covered = true
				}
			}
		}
		if !covered {
			all = false
		}
	}
	switch {
	case !some:
		return covNone
	case all:
		return c
	default:
		return covPartial
	}
}

// HasBlocking reports whether any warning is of severity blocked.
func HasBlocking(ws []Warning) bool {
	for _, w := range ws {
		if w.Severity == SeverityBlocked {
			return true
		}
	}
	return false
}

// MergeWarnings adds agent warnings to panel warnings. For the same
// kind/direction/protocol/port the more severe one wins.
func MergeWarnings(panel, agent []Warning) []Warning {
	key := func(w Warning) string { return fmt.Sprintf("%s/%s/%s/%d", w.Kind, w.Direction, w.Protocol, w.Port) }
	idx := map[string]int{}
	out := make([]Warning, 0, len(panel)+len(agent))
	for _, w := range append(append([]Warning{}, panel...), agent...) {
		k := key(w)
		if i, ok := idx[k]; ok {
			if w.Severity == SeverityBlocked && out[i].Severity != SeverityBlocked {
				out[i] = w
			}
			continue
		}
		idx[k] = len(out)
		out = append(out, w)
	}
	SortWarnings(out)
	return out
}
