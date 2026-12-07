package firewall

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Limits bound a ruleset (Config.Limits).
type Limits struct {
	MaxRules     int
	MaxPorts     int
	MaxAddresses int
	MaxComment   int
}

var (
	ruleIDRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	ifaceRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
	commentRe   = regexp.MustCompile(`^[A-Za-z0-9 _.,:/()+-]*$`)
	templateRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,62}$`)
	errNoPolicy = errors.New("input_policy must be accept or drop")
)

// ValidationError is returned for invalid rulesets; Rule is the 0-based index
// of the offending rule or -1.
type ValidationError struct {
	Rule int
	Err  error
}

func (e *ValidationError) Error() string {
	if e.Rule < 0 {
		return e.Err.Error()
	}
	return fmt.Sprintf("rule %d: %v", e.Rule+1, e.Err)
}

func (e *ValidationError) Unwrap() error { return e.Err }

func ruleErr(i int, format string, args ...any) error {
	return &ValidationError{Rule: i, Err: fmt.Errorf(format, args...)}
}

// Normalize validates a ruleset strictly (SECURITY.md 4.3) and returns its
// canonical form: ports merged and sorted, addresses canonical, sorted and
// unique, comments trimmed, missing rule ids derived from the rule content.
func Normalize(rs Ruleset, lim Limits) (Ruleset, error) {
	switch rs.InputPolicy {
	case PolicyAccept, PolicyDrop:
	default:
		return Ruleset{}, &ValidationError{Rule: -1, Err: errNoPolicy}
	}
	switch rs.ForwardPolicy {
	case PolicyUnchanged, PolicyAccept, PolicyDrop:
	default:
		return Ruleset{}, &ValidationError{Rule: -1, Err: errors.New("forward_policy must be empty, accept or drop")}
	}
	if len(rs.Rules) > lim.MaxRules {
		return Ruleset{}, &ValidationError{Rule: -1, Err: fmt.Errorf("at most %d rules allowed", lim.MaxRules)}
	}
	out := Ruleset{InputPolicy: rs.InputPolicy, ForwardPolicy: rs.ForwardPolicy, Rules: make([]Rule, 0, len(rs.Rules))}
	contents := map[string]int{}
	for i, r := range rs.Rules {
		n, err := normalizeRule(i, r, lim)
		if err != nil {
			return Ruleset{}, err
		}
		key := n.contentKey()
		if j, dup := contents[key]; dup {
			return Ruleset{}, ruleErr(i, "duplicate of rule %d", j+1)
		}
		contents[key] = i
		out.Rules = append(out.Rules, n)
	}
	if err := assignIDs(out.Rules); err != nil {
		return Ruleset{}, err
	}
	return out, nil
}

func normalizeRule(i int, r Rule, lim Limits) (Rule, error) {
	switch r.Direction {
	case DirectionIn, DirectionOut:
	default:
		return Rule{}, ruleErr(i, "direction must be in or out")
	}
	switch r.Action {
	case VerdictAccept, VerdictDrop, VerdictReject:
	default:
		return Rule{}, ruleErr(i, "action must be accept, drop or reject")
	}
	switch r.Protocol {
	case ProtocolTCP, ProtocolUDP:
	case ProtocolICMP, ProtocolAny:
		if len(r.Ports) > 0 {
			return Rule{}, ruleErr(i, "ports are only allowed for tcp and udp")
		}
	default:
		return Rule{}, ruleErr(i, "protocol must be tcp, udp, icmp or any")
	}
	if r.ID != "" && !ruleIDRe.MatchString(r.ID) {
		return Rule{}, ruleErr(i, "invalid id %q (want [a-z0-9][a-z0-9-]{0,31})", truncate(r.ID, 40))
	}
	if len(r.Ports) > lim.MaxPorts {
		return Rule{}, ruleErr(i, "at most %d port ranges allowed", lim.MaxPorts)
	}
	for _, p := range r.Ports {
		if p.From == 0 {
			return Rule{}, ruleErr(i, "port 0 is not allowed")
		}
		if p.To != 0 && p.To < p.From {
			return Rule{}, ruleErr(i, "invalid port range %d-%d", p.From, p.To)
		}
	}
	var err error
	n := Rule{ID: r.ID, Direction: r.Direction, Action: r.Action, Protocol: r.Protocol, Ports: mergePorts(r.Ports), Log: r.Log}
	var srcFam, dstFam family
	if n.Sources, srcFam, err = normalizeAddrs(r.Sources, lim.MaxAddresses); err != nil {
		return Rule{}, ruleErr(i, "sources: %v", err)
	}
	if n.Destinations, dstFam, err = normalizeAddrs(r.Destinations, lim.MaxAddresses); err != nil {
		return Rule{}, ruleErr(i, "destinations: %v", err)
	}
	if srcFam != famNone && dstFam != famNone && srcFam&dstFam == 0 {
		return Rule{}, ruleErr(i, "sources and destinations are of different address families; the rule would never match")
	}
	if r.Interface != "" {
		if !ifaceRe.MatchString(r.Interface) {
			return Rule{}, ruleErr(i, "invalid interface name %q", truncate(r.Interface, 20))
		}
		n.Interface = r.Interface
	}
	c := strings.TrimSpace(r.Comment)
	if utf8.RuneCountInString(c) > lim.MaxComment {
		return Rule{}, ruleErr(i, "comment longer than %d characters", lim.MaxComment)
	}
	if !commentRe.MatchString(c) {
		return Rule{}, ruleErr(i, "comment may only contain letters, digits, space and _.,:/()+-")
	}
	n.Comment = c
	return n, nil
}

type family uint8

const (
	famNone family = 0
	famV4   family = 1
	famV6   family = 2
)

func normalizeAddrs(in []string, limit int) ([]string, family, error) {
	if len(in) == 0 {
		return nil, famNone, nil
	}
	if len(in) > limit {
		return nil, famNone, fmt.Errorf("at most %d addresses allowed", limit)
	}
	out := make([]string, 0, len(in))
	var fam family
	for _, a := range in {
		p, err := parseAddr(a, true)
		if err != nil {
			return nil, famNone, err
		}
		if p.Bits() == 0 {
			return nil, famNone, fmt.Errorf("%s matches every address; leave the list empty instead", p)
		}
		if p.Addr().Is4() {
			fam |= famV4
		} else {
			fam |= famV6
		}
		out = append(out, formatPrefix(p))
	}
	return sortedUnique(out), fam, nil
}

// assignIDs derives missing ids from the rule content ("r" + 10 hex digits of
// its hash) and checks uniqueness. Derived ids are stable: the same rule gets
// the same id in every ruleset, so backends (ufw comments) see no change.
func assignIDs(rules []Rule) error {
	used := map[string]int{}
	for i, r := range rules {
		if r.ID == "" {
			continue
		}
		if j, dup := used[r.ID]; dup {
			return ruleErr(i, "id %q already used by rule %d", r.ID, j+1)
		}
		used[r.ID] = i
	}
	for i := range rules {
		if rules[i].ID != "" {
			continue
		}
		sum := sha256.Sum256([]byte(rules[i].contentKey()))
		base := "r" + hex.EncodeToString(sum[:])[:10]
		id := base
		for n := 2; ; n++ {
			if _, taken := used[id]; !taken {
				break
			}
			id = fmt.Sprintf("%s-%d", base, n)
		}
		rules[i].ID = id
		used[id] = i
	}
	return nil
}

// ValidTemplateName reports whether name is a valid template name.
func ValidTemplateName(name string) bool { return templateRe.MatchString(name) }

// ValidateDescription checks a template description.
func ValidateDescription(d string) error {
	if utf8.RuneCountInString(d) > 1000 {
		return errors.New("description longer than 1000 characters")
	}
	for _, r := range d {
		if r == '\n' || r == '\t' {
			continue
		}
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return errors.New("description contains control characters")
		}
	}
	return nil
}

// decodeStrict unmarshals JSON rejecting unknown fields and trailing data.
func decodeStrict(b []byte, v any) error {
	if len(b) == 0 {
		return errors.New("empty document")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid document: %w", err)
	}
	if dec.More() {
		return errors.New("invalid document: trailing data")
	}
	return nil
}

// prefixesOf parses a canonical address list (validated or canonicalized);
// unparsable entries are skipped.
func prefixesOf(in []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(in))
	for _, s := range in {
		if p, err := parseAddr(s, false); err == nil {
			out = append(out, p)
		}
	}
	return out
}
