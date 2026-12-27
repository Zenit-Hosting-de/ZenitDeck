package firewall

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Policy is a default policy. The empty policy is only valid for
// Ruleset.ForwardPolicy (leave the backend setting unchanged).
type Policy string

// Policies.
const (
	PolicyUnchanged Policy = ""
	PolicyAccept    Policy = "accept"
	PolicyDrop      Policy = "drop"
)

// Verdict is the action of a rule.
type Verdict string

// Verdicts.
const (
	VerdictAccept Verdict = "accept"
	VerdictDrop   Verdict = "drop"
	VerdictReject Verdict = "reject"
)

// Direction is the traffic direction of a rule.
type Direction string

// Directions.
const (
	DirectionIn  Direction = "in"
	DirectionOut Direction = "out"
)

// Protocol is the protocol of a rule.
type Protocol string

// Protocols.
const (
	ProtocolTCP  Protocol = "tcp"
	ProtocolUDP  Protocol = "udp"
	ProtocolICMP Protocol = "icmp"
	ProtocolAny  Protocol = "any"
)

// PortRange is an inclusive port range; To == 0 means the single port From.
type PortRange struct {
	From uint16 `json:"from"`
	To   uint16 `json:"to,omitempty"`
}

// Last returns the last port of the range.
func (p PortRange) Last() uint16 {
	if p.To == 0 {
		return p.From
	}
	return p.To
}

// Contains reports whether port is in the range.
func (p PortRange) Contains(port uint16) bool { return port >= p.From && port <= p.Last() }

func (p PortRange) String() string {
	if p.To == 0 || p.To == p.From {
		return strconv.Itoa(int(p.From))
	}
	return fmt.Sprintf("%d-%d", p.From, p.To)
}

// Rule is one firewall rule. Rules are evaluated in order; the first matching
// rule decides. For incoming traffic Sources are the remote and Destinations
// the local addresses, for outgoing traffic the other way round.
type Rule struct {
	ID           string      `json:"id"`
	Direction    Direction   `json:"direction"`
	Action       Verdict     `json:"action"`
	Protocol     Protocol    `json:"protocol"`
	Ports        []PortRange `json:"ports,omitempty"`
	Sources      []string    `json:"sources,omitempty"`
	Destinations []string    `json:"destinations,omitempty"`
	Interface    string      `json:"interface,omitempty"`
	Comment      string      `json:"comment,omitempty"`
	Log          bool        `json:"log,omitempty"`
}

// Ruleset is the complete managed firewall configuration of a server, in the
// backend neutral form the agent renders for nftables, ufw or firewalld.
// Unmatched outgoing traffic is accepted; loopback and established/related
// traffic are always accepted by the agent.
type Ruleset struct {
	InputPolicy   Policy `json:"input_policy"`
	ForwardPolicy Policy `json:"forward_policy,omitempty"`
	Rules         []Rule `json:"rules"`
}

// remote returns the remote address list of the rule.
func (r Rule) remote() []string {
	if r.Direction == DirectionOut {
		return r.Destinations
	}
	return r.Sources
}

// local returns the local address list of the rule.
func (r Rule) local() []string {
	if r.Direction == DirectionOut {
		return r.Sources
	}
	return r.Destinations
}

// contentKey identifies a rule by everything except its id.
func (r Rule) contentKey() string {
	c := r
	c.ID = ""
	b, _ := json.Marshal(c)
	return string(b)
}

// fullKey identifies a rule including its id.
func (r Rule) fullKey() string {
	b, _ := json.Marshal(r)
	return string(b)
}

// JSON returns the canonical JSON encoding (the stored form).
func (rs Ruleset) JSON() []byte {
	c := rs
	if c.Rules == nil {
		c.Rules = []Rule{}
	}
	b, err := json.Marshal(c)
	if err != nil {
		panic(err) // plain structs only
	}
	return b
}

// Hash returns the hex SHA-256 of the canonical JSON encoding. Rulesets must
// be canonical (Normalize or Canonicalize) for equal rulesets to hash equal.
func (rs Ruleset) Hash() string {
	sum := sha256.Sum256(rs.JSON())
	return hex.EncodeToString(sum[:])
}

// Equal reports whether two canonical rulesets are equal.
func (rs Ruleset) Equal(o Ruleset) bool { return rs.Hash() == o.Hash() }

// ParseRuleset decodes a stored ruleset (strictly).
func ParseRuleset(b []byte) (Ruleset, error) {
	var rs Ruleset
	if err := decodeStrict(b, &rs); err != nil {
		return Ruleset{}, err
	}
	return rs, nil
}

// Canonicalize brings a ruleset read back from an agent into canonical form
// without rejecting anything: addresses are masked, sorted and deduplicated,
// ports sorted and merged. Unparsable addresses are kept verbatim. Used to
// compare observed state with a validated ruleset.
func Canonicalize(rs Ruleset) Ruleset {
	out := Ruleset{InputPolicy: rs.InputPolicy, ForwardPolicy: rs.ForwardPolicy, Rules: make([]Rule, len(rs.Rules))}
	for i, r := range rs.Rules {
		r.Ports = mergePorts(r.Ports)
		r.Sources = canonicalAddrsLenient(r.Sources)
		r.Destinations = canonicalAddrsLenient(r.Destinations)
		r.Comment = strings.TrimSpace(stripNUL(r.Comment))
		out.Rules[i] = r
	}
	return out
}

func canonicalAddrsLenient(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, a := range in {
		a = stripNUL(a)
		if p, err := parseAddr(a, false); err == nil {
			out = append(out, formatPrefix(p))
		} else {
			out = append(out, strings.TrimSpace(a))
		}
	}
	return sortedUnique(out)
}

// mergePorts sorts ranges and merges overlapping or adjacent ones. Single
// ports are written with To == 0.
func mergePorts(in []PortRange) []PortRange {
	if len(in) == 0 {
		return nil
	}
	rs := make([]PortRange, len(in))
	for i, p := range in {
		rs[i] = PortRange{From: p.From, To: p.Last()}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].From < rs[j].From })
	out := []PortRange{rs[0]}
	for _, p := range rs[1:] {
		last := &out[len(out)-1]
		if uint32(p.From) <= uint32(last.To)+1 {
			if p.To > last.To {
				last.To = p.To
			}
			continue
		}
		out = append(out, p)
	}
	for i := range out {
		if out[i].To == out[i].From {
			out[i].To = 0
		}
	}
	return out
}

// parseAddr parses an address or CIDR. strict rejects prefixes with host bits
// set and zones; IPv4-mapped IPv6 addresses are unmapped.
func parseAddr(s string, strict bool) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return netip.Prefix{}, fmt.Errorf("invalid address %q", truncate(s, 64))
	}
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid CIDR %q", truncate(s, 64))
		}
		addr := p.Addr()
		bits := p.Bits()
		if addr.Is4In6() {
			if bits < 96 {
				return netip.Prefix{}, fmt.Errorf("invalid CIDR %q", truncate(s, 64))
			}
			addr = addr.Unmap()
			bits -= 96
		}
		p = netip.PrefixFrom(addr, bits)
		if m := p.Masked(); m != p {
			if strict {
				return netip.Prefix{}, fmt.Errorf("CIDR %q has host bits set (did you mean %s?)", truncate(s, 64), m)
			}
			p = m
		}
		return p, nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("invalid address %q", truncate(s, 64))
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// formatPrefix writes host prefixes as plain addresses.
func formatPrefix(p netip.Prefix) string {
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

func sortedUnique(in []string) []string {
	out := slices.Clone(in)
	sort.Strings(out)
	return slices.Compact(out)
}

func stripNUL(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

func truncate(s string, n int) string {
	s = stripNUL(s)
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
