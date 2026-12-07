package firewall

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Limits of the ruleset model (SECURITY.md 4.3: strict parameter validation).
const (
	MaxRules        = 500
	MaxPortsPerRule = 15
	MaxAddrsPerRule = 32
	MaxCommentLen   = 64
)

var (
	ruleIDRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	applyIDRe   = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)
	ifaceRe     = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,15}$`)
	commentRe   = regexp.MustCompile(`^[A-Za-z0-9 _.,:/()+-]*$`)
	errNoAction = errors.New("firewall action without operation")
)

// ValidateApplyID checks an apply id chosen by the panel.
func ValidateApplyID(id string) error {
	if !applyIDRe.MatchString(id) {
		return fmt.Errorf("invalid apply_id %q (8-64 characters of [A-Za-z0-9-])", id)
	}
	return nil
}

// ValidateAction checks a FirewallAction without side effects.
func ValidateAction(a *agentv1.FirewallAction) error {
	switch op := a.GetOp().(type) {
	case *agentv1.FirewallAction_Get:
		return nil
	case *agentv1.FirewallAction_Plan:
		return ValidateRuleset(op.Plan.GetRuleset())
	case *agentv1.FirewallAction_Apply:
		return ValidateApply(op.Apply)
	case *agentv1.FirewallAction_Confirm:
		return ValidateApplyID(op.Confirm.GetApplyId())
	case *agentv1.FirewallAction_Rollback:
		return ValidateApplyID(op.Rollback.GetApplyId())
	}
	return errNoAction
}

// ValidateApply checks a FirewallApply.
func ValidateApply(a *agentv1.FirewallApply) error {
	var errs []error
	if err := ValidateApplyID(a.GetApplyId()); err != nil {
		errs = append(errs, err)
	}
	if s := a.GetRollbackAfterSeconds(); s != 0 && (s < MinRollbackSeconds || s > MaxRollbackSeconds) {
		errs = append(errs, fmt.Errorf("rollback_after_seconds must be 0 (default) or between %d and %d", MinRollbackSeconds, MaxRollbackSeconds))
	}
	if err := ValidateRuleset(a.GetRuleset()); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ValidateRuleset checks a ruleset against the backend-neutral model.
// Backends may reject further features (Backend.Render).
func ValidateRuleset(rs *agentv1.FirewallRuleset) error {
	if rs == nil {
		return errors.New("ruleset missing")
	}
	var errs []error
	if !validPolicy(rs.GetInputPolicy()) {
		errs = append(errs, fmt.Errorf("invalid input_policy %d", rs.GetInputPolicy()))
	}
	if !validPolicy(rs.GetForwardPolicy()) {
		errs = append(errs, fmt.Errorf("invalid forward_policy %d", rs.GetForwardPolicy()))
	}
	if len(rs.GetRules()) > MaxRules {
		return errors.Join(append(errs, fmt.Errorf("too many rules (%d > %d)", len(rs.GetRules()), MaxRules))...)
	}
	seen := map[string]bool{}
	for i, r := range rs.GetRules() {
		if err := validateRule(r); err != nil {
			errs = append(errs, fmt.Errorf("rules[%d]: %w", i, err))
			continue
		}
		if seen[r.GetId()] {
			errs = append(errs, fmt.Errorf("rules[%d]: duplicate id %q", i, r.GetId()))
		}
		seen[r.GetId()] = true
	}
	return errors.Join(errs...)
}

func validPolicy(p agentv1.FirewallPolicy) bool {
	switch p {
	case agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED, agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT, agentv1.FirewallPolicy_FIREWALL_POLICY_DROP:
		return true
	}
	return false
}

func validateRule(r *agentv1.FirewallRule) error {
	if r == nil {
		return errors.New("rule missing")
	}
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !ruleIDRe.MatchString(r.GetId()) {
		add("invalid id %q ([a-z0-9][a-z0-9-]{0,31})", r.GetId())
	}
	switch r.GetDirection() {
	case agentv1.FirewallDirection_FIREWALL_DIRECTION_IN, agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT:
	default:
		add("direction must be IN or OUT")
	}
	switch r.GetAction() {
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT, agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP, agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT:
	default:
		add("action must be ACCEPT, DROP or REJECT")
	}
	switch r.GetProtocol() {
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP:
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP, agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY:
		if len(r.GetPorts()) > 0 {
			add("ports are only allowed with TCP or UDP")
		}
	default:
		add("protocol must be TCP, UDP, ICMP or ANY")
	}
	if len(r.GetPorts()) > MaxPortsPerRule {
		add("too many ports (%d > %d)", len(r.GetPorts()), MaxPortsPerRule)
	}
	for i, p := range r.GetPorts() {
		if p.GetFrom() < 1 || p.GetFrom() > 65535 {
			add("ports[%d]: invalid port %d", i, p.GetFrom())
		}
		if p.GetTo() != 0 && (p.GetTo() < p.GetFrom() || p.GetTo() > 65535) {
			add("ports[%d]: invalid range %d-%d", i, p.GetFrom(), p.GetTo())
		}
	}
	srcFam, err := validateAddrs("sources", r.GetSources())
	if err != nil {
		errs = append(errs, err)
	}
	dstFam, err := validateAddrs("destinations", r.GetDestinations())
	if err != nil {
		errs = append(errs, err)
	}
	if len(r.GetSources()) > 0 && len(r.GetDestinations()) > 0 && srcFam != dstFam {
		add("sources and destinations must cover the same address families")
	}
	if r.GetInterface() != "" && !ifaceRe.MatchString(r.GetInterface()) {
		add("invalid interface name %q", r.GetInterface())
	}
	if len(r.GetComment()) > MaxCommentLen || !commentRe.MatchString(r.GetComment()) {
		add("comment must be at most %d characters of [A-Za-z0-9 _.,:/()+-]", MaxCommentLen)
	}
	if strings.TrimSpace(r.GetComment()) != r.GetComment() {
		add("comment must not start or end with spaces")
	}
	return errors.Join(errs...)
}

// family bits.
const (
	famV4 = 1
	famV6 = 2
)

func validateAddrs(field string, addrs []string) (int, error) {
	if len(addrs) > MaxAddrsPerRule {
		return 0, fmt.Errorf("too many %s (%d > %d)", field, len(addrs), MaxAddrsPerRule)
	}
	fam := 0
	seen := map[netip.Prefix]bool{}
	for i, a := range addrs {
		p, err := parsePrefix(a)
		if err != nil {
			return 0, fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		if seen[p] {
			return 0, fmt.Errorf("%s[%d]: duplicate %s", field, i, a)
		}
		seen[p] = true
		fam |= prefixFamily(p)
	}
	return fam, nil
}

// parsePrefix accepts a CIDR prefix (host bits must be zero) or an address.
func parsePrefix(s string) (netip.Prefix, error) {
	if s == "" || len(s) > 64 {
		return netip.Prefix{}, errors.New("invalid address")
	}
	var p netip.Prefix
	if strings.Contains(s, "/") {
		var err error
		p, err = netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid CIDR %q", s)
		}
		if p.Masked() != p {
			return netip.Prefix{}, fmt.Errorf("CIDR %q has host bits set", s)
		}
	} else {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid address %q", s)
		}
		if a.Zone() != "" {
			return netip.Prefix{}, fmt.Errorf("unsupported address %q", s)
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if p.Addr().Zone() != "" || p.Addr().Is4In6() {
		return netip.Prefix{}, fmt.Errorf("unsupported address %q", s)
	}
	return p, nil
}

func prefixFamily(p netip.Prefix) int {
	if p.Addr().Is4() {
		return famV4
	}
	return famV6
}

// canonAddr returns the canonical text of a valid address/prefix: a plain
// address for host prefixes, else CIDR.
func canonAddr(s string) string {
	p, err := parsePrefix(s)
	if err != nil {
		return s
	}
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

func addrFamily(s string) int {
	p, err := parsePrefix(s)
	if err != nil {
		return 0
	}
	return prefixFamily(p)
}

// Normalize returns a canonical copy of a valid ruleset: addresses in
// canonical form and sorted, ports sorted with single ports as to = 0,
// duplicates removed. Rules keep their order within a direction; IN rules
// come before OUT rules (they live in different chains, so their relative
// order has no meaning). Get returns normalized
// rulesets; compare normalized rulesets to detect drift.
func Normalize(rs *agentv1.FirewallRuleset) *agentv1.FirewallRuleset {
	out := proto.Clone(rs).(*agentv1.FirewallRuleset)
	if out == nil {
		out = &agentv1.FirewallRuleset{}
	}
	slices.SortStableFunc(out.Rules, func(a, b *agentv1.FirewallRule) int {
		return cmp.Compare(a.GetDirection(), b.GetDirection())
	})
	for _, r := range out.GetRules() {
		r.Sources = normAddrs(r.GetSources())
		r.Destinations = normAddrs(r.GetDestinations())
		r.Ports = normPorts(r.GetPorts())
	}
	return out
}

func normAddrs(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, a := range in {
		out = append(out, canonAddr(a))
	}
	slices.SortFunc(out, func(a, b string) int {
		pa, _ := parsePrefix(a)
		pb, _ := parsePrefix(b)
		if c := pa.Addr().Compare(pb.Addr()); c != 0 {
			return c
		}
		return cmp.Compare(pa.Bits(), pb.Bits())
	})
	return slices.Compact(out)
}

func normPorts(in []*agentv1.FirewallPortRange) []*agentv1.FirewallPortRange {
	if len(in) == 0 {
		return nil
	}
	out := make([]*agentv1.FirewallPortRange, 0, len(in))
	for _, p := range in {
		to := p.GetTo()
		if to == p.GetFrom() {
			to = 0
		}
		out = append(out, &agentv1.FirewallPortRange{From: p.GetFrom(), To: to})
	}
	slices.SortFunc(out, func(a, b *agentv1.FirewallPortRange) int {
		if c := cmp.Compare(a.GetFrom(), b.GetFrom()); c != 0 {
			return c
		}
		return cmp.Compare(a.GetTo(), b.GetTo())
	})
	return slices.CompactFunc(out, func(a, b *agentv1.FirewallPortRange) bool {
		return a.GetFrom() == b.GetFrom() && a.GetTo() == b.GetTo()
	})
}

// portText renders a port range with sep between from and to.
func portText(p *agentv1.FirewallPortRange, sep string) string {
	if p.GetTo() != 0 && p.GetTo() != p.GetFrom() {
		return fmt.Sprintf("%d%s%d", p.GetFrom(), sep, p.GetTo())
	}
	return fmt.Sprintf("%d", p.GetFrom())
}

// ---------------------------------------------------------------------------
// Atoms: the smallest unit a native rule can express (one source, one
// destination, one port range). Native rules of all backends are parsed into
// atoms; a managed rule read back from the backend is only reported as
// managed if re-expanding it yields exactly the parsed atoms.
// ---------------------------------------------------------------------------

type atom struct {
	Dir    agentv1.FirewallDirection
	Action agentv1.FirewallVerdict
	Proto  agentv1.FirewallProtocol
	From   uint32
	To     uint32
	Src    string
	Dst    string
	Iface  string
	Log    bool
}

func expand(r *agentv1.FirewallRule) []atom {
	srcs := r.GetSources()
	if len(srcs) == 0 {
		srcs = []string{""}
	}
	dsts := r.GetDestinations()
	if len(dsts) == 0 {
		dsts = []string{""}
	}
	ports := r.GetPorts()
	if len(ports) == 0 {
		ports = []*agentv1.FirewallPortRange{{}}
	}
	var out []atom
	for _, s := range srcs {
		for _, d := range dsts {
			if s != "" && d != "" && addrFamily(s) != addrFamily(d) {
				continue
			}
			for _, p := range ports {
				to := p.GetTo()
				if to == p.GetFrom() {
					to = 0
				}
				out = append(out, atom{
					Dir: r.GetDirection(), Action: r.GetAction(), Proto: r.GetProtocol(),
					From: p.GetFrom(), To: to, Src: canonOrEmpty(s), Dst: canonOrEmpty(d),
					Iface: r.GetInterface(), Log: r.GetLog(),
				})
			}
		}
	}
	return out
}

func canonOrEmpty(s string) string {
	if s == "" {
		return ""
	}
	return canonAddr(s)
}

// parsedRule collects the atoms of one managed rule found in a backend.
type parsedRule struct {
	ID      string
	Comment string
	Atoms   []atom
	// Native holds the native text of the rule (for foreign_rules if the
	// rule turns out to be modified).
	Native []string
	// Bad is set if a native rule with this id could not be parsed.
	Bad bool
}

// collector groups parsed atoms by rule id, in order of first appearance.
type collector struct {
	order []string
	rules map[string]*parsedRule
}

func newCollector() *collector { return &collector{rules: map[string]*parsedRule{}} }

func (c *collector) get(id string) *parsedRule {
	r, ok := c.rules[id]
	if !ok {
		r = &parsedRule{ID: id}
		c.rules[id] = r
		c.order = append(c.order, id)
	}
	return r
}

func (c *collector) add(id, comment, native string, atoms []atom) {
	r := c.get(id)
	if comment != "" {
		r.Comment = comment
	}
	r.Atoms = append(r.Atoms, atoms...)
	r.Native = append(r.Native, native)
}

func (c *collector) bad(id, native string) {
	r := c.get(id)
	r.Bad = true
	r.Native = append(r.Native, native)
}

// result rebuilds the managed rules. Rules that cannot be represented
// exactly are returned as foreign text ("modified managed rule ...").
func (c *collector) result() ([]*agentv1.FirewallRule, []string) {
	var rules []*agentv1.FirewallRule
	var foreign []string
	for _, id := range c.order {
		pr := c.rules[id]
		r, ok := rebuild(pr)
		if !ok {
			for _, n := range pr.Native {
				foreign = append(foreign, "modified managed rule "+id+": "+n)
			}
			continue
		}
		rules = append(rules, r)
	}
	return rules, foreign
}

func rebuild(pr *parsedRule) (*agentv1.FirewallRule, bool) {
	if pr.Bad || len(pr.Atoms) == 0 {
		return nil, false
	}
	a0 := pr.Atoms[0]
	r := &agentv1.FirewallRule{
		Id: pr.ID, Direction: a0.Dir, Action: a0.Action, Protocol: a0.Proto,
		Interface: a0.Iface, Comment: pr.Comment, Log: a0.Log,
	}
	set := map[atom]bool{}
	for _, a := range pr.Atoms {
		if a.Dir != a0.Dir || a.Action != a0.Action || a.Proto != a0.Proto || a.Iface != a0.Iface || a.Log != a0.Log {
			return nil, false
		}
		set[a] = true
		if a.Src != "" {
			r.Sources = append(r.Sources, a.Src)
		}
		if a.Dst != "" {
			r.Destinations = append(r.Destinations, a.Dst)
		}
		if a.From != 0 {
			r.Ports = append(r.Ports, &agentv1.FirewallPortRange{From: a.From, To: a.To})
		}
	}
	r.Sources = normAddrs(r.Sources)
	r.Destinations = normAddrs(r.Destinations)
	r.Ports = normPorts(r.Ports)
	if validateRule(r) != nil {
		return nil, false
	}
	re := expand(r)
	if len(re) != len(set) {
		return nil, false
	}
	for _, a := range re {
		if !set[a] {
			return nil, false
		}
	}
	return r, true
}

func verdictName(v agentv1.FirewallVerdict) string {
	switch v {
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT:
		return "accept"
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP:
		return "drop"
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT:
		return "reject"
	}
	return "?"
}

func protoName(p agentv1.FirewallProtocol) string {
	switch p {
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP:
		return "tcp"
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP:
		return "udp"
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP:
		return "icmp"
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY:
		return "any"
	}
	return "?"
}

// splitFamilies returns the address lists per family for a rule: one
// entry per family present in sources ∪ destinations (fam 0 if none).
type famAddrs struct {
	Fam  int
	Srcs []string
	Dsts []string
}

func splitFamilies(r *agentv1.FirewallRule) []famAddrs {
	if len(r.GetSources()) == 0 && len(r.GetDestinations()) == 0 {
		return []famAddrs{{Fam: 0}}
	}
	var out []famAddrs
	for _, f := range []int{famV4, famV6} {
		fa := famAddrs{Fam: f}
		for _, s := range r.GetSources() {
			if addrFamily(s) == f {
				fa.Srcs = append(fa.Srcs, canonAddr(s))
			}
		}
		for _, d := range r.GetDestinations() {
			if addrFamily(d) == f {
				fa.Dsts = append(fa.Dsts, canonAddr(d))
			}
		}
		if len(fa.Srcs) > 0 || len(fa.Dsts) > 0 {
			out = append(out, fa)
		}
	}
	return out
}
