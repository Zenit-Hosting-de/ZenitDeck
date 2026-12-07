package firewall

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Managed priority band of firewalld rich rules: rule i of the ruleset gets
// priority FirewalldPriorityBase+i. Negative priorities are evaluated before
// the zone's services and ports, so the managed rules come first.
const (
	FirewalldPriorityBase = -32000
	firewalldPriorityEnd  = FirewalldPriorityBase + MaxRules
)

// Firewalld manages rich rules in one zone (Config.FirewalldZone, default:
// the default zone). Managed rules are tagged by their priority, which lies
// in [FirewalldPriorityBase, FirewalldPriorityBase+500); logged rules also
// carry the log prefix "zenitdeck:<id> ". Rule ids and comments that the
// rich rule syntax cannot hold are taken from the last applied ruleset.
//
// Apply removes the managed rich rules from the permanent configuration,
// sets the zone target from input_policy (DROP/ACCEPT; unspecified leaves
// it), adds the new rich rules (--permanent) and reloads. The snapshot is a
// copy of the zone XML in /etc/firewalld/zones (absent = built-in zone);
// restore writes it back and reloads. Note that a reload drops runtime-only
// changes made with firewall-cmd without --permanent.
//
// Not expressible with zone rich rules: OUT rules, interfaces, forward_policy.
type Firewalld struct {
	h    host
	zone string
}

// Name implements Backend.
func (f *Firewalld) Name() string { return BackendFirewalld }

// Detect implements Backend.
func (f *Firewalld) Detect(ctx context.Context) (bool, bool, error) {
	if !f.h.sys.Has("firewall-cmd") {
		return false, false, nil
	}
	res, err := f.h.run(ctx, false, "firewall-cmd", "--state")
	if err != nil {
		return true, false, err
	}
	return true, res.ExitCode == 0 && strings.TrimSpace(res.Stdout) == "running", nil
}

func (f *Firewalld) zoneName(ctx context.Context) (string, error) {
	if f.zone != "" {
		return f.zone, nil
	}
	res, err := f.h.runOK(ctx, false, "firewall-cmd", "--get-default-zone")
	if err != nil {
		return "", err
	}
	z := strings.TrimSpace(res.Stdout)
	if !zoneRe.MatchString(z) {
		return "", fmt.Errorf("firewalld: invalid default zone %q", z)
	}
	return z, nil
}

func (f *Firewalld) zoneFile(zone string) string { return "/etc/firewalld/zones/" + zone + ".xml" }

// Render implements Backend. The zone is shown as <zone> if unknown.
func (f *Firewalld) Render(rs *agentv1.FirewallRuleset) (*Plan, error) {
	zone := f.zone
	if zone == "" {
		zone = "<default-zone>"
	}
	cmds, err := firewalldCommands(rs, zone)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# remove rich rules with priority %d..%d from zone %s\n", FirewalldPriorityBase, firewalldPriorityEnd-1, zone)
	for _, c := range cmds {
		b.WriteString("firewall-cmd " + shellQuote(c) + "\n")
	}
	return &Plan{Text: b.String(), Commands: cmds}, nil
}

func firewalldCommands(rs *agentv1.FirewallRuleset, zone string) ([][]string, error) {
	if rs.GetForwardPolicy() != agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED {
		return nil, unsupported(BackendFirewalld, "forward_policy (leave it unspecified)")
	}
	zoneArg := "--zone=" + zone
	var cmds [][]string
	switch rs.GetInputPolicy() {
	case agentv1.FirewallPolicy_FIREWALL_POLICY_DROP:
		cmds = append(cmds, []string{"--permanent", zoneArg, "--set-target=DROP"})
	case agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT:
		cmds = append(cmds, []string{"--permanent", zoneArg, "--set-target=ACCEPT"})
	}
	for i, r := range rs.GetRules() {
		rich, err := richRules(r, FirewalldPriorityBase+i)
		if err != nil {
			return nil, err
		}
		for _, rr := range rich {
			cmds = append(cmds, []string{"--permanent", zoneArg, "--add-rich-rule=" + rr})
		}
	}
	cmds = append(cmds, []string{"--reload"})
	return cmds, nil
}

func richFamily(fam int) string {
	if fam == famV6 {
		return "ipv6"
	}
	return "ipv4"
}

// richRules renders one rule as rich rules (one per atom; ICMP without
// addresses as one rule per family).
func richRules(r *agentv1.FirewallRule, prio int) ([]string, error) {
	if r.GetDirection() != agentv1.FirewallDirection_FIREWALL_DIRECTION_IN {
		return nil, unsupported(BackendFirewalld, "rule %s: outgoing rules", r.GetId())
	}
	if r.GetInterface() != "" {
		return nil, unsupported(BackendFirewalld, "rule %s: interface", r.GetId())
	}
	var out []string
	for _, a := range expand(r) {
		fam := 0
		if a.Src != "" {
			fam = addrFamily(a.Src)
		} else if a.Dst != "" {
			fam = addrFamily(a.Dst)
		}
		fams := []int{fam}
		if fam == 0 && a.Proto == agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP {
			fams = []int{famV4, famV6}
		}
		for _, fm := range fams {
			parts := []string{"rule"}
			if fm != 0 {
				parts = append(parts, fmt.Sprintf("family=%q", richFamily(fm)))
			}
			parts = append(parts, fmt.Sprintf("priority=\"%d\"", prio))
			if a.Src != "" {
				parts = append(parts, fmt.Sprintf("source address=%q", a.Src))
			}
			if a.Dst != "" {
				parts = append(parts, fmt.Sprintf("destination address=%q", a.Dst))
			}
			switch a.Proto {
			case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP:
				if a.From != 0 {
					parts = append(parts, fmt.Sprintf("port port=%q protocol=%q", portText(&agentv1.FirewallPortRange{From: a.From, To: a.To}, "-"), protoName(a.Proto)))
				} else {
					parts = append(parts, fmt.Sprintf("protocol value=%q", protoName(a.Proto)))
				}
			case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP:
				pv := "icmp"
				if fm == famV6 {
					pv = "ipv6-icmp"
				}
				parts = append(parts, fmt.Sprintf("protocol value=%q", pv))
			}
			if a.Log {
				parts = append(parts, fmt.Sprintf("log prefix=%q level=\"info\"", commentTag+r.GetId()+" "))
			}
			parts = append(parts, verdictName(a.Action))
			out = append(out, strings.Join(parts, " "))
		}
	}
	return out, nil
}

// richRule is a parsed rich rule.
type richRule struct {
	Priority    int
	HasPriority bool
	LogPrefix   string
	Atom        atom
	OK          bool
}

// richTokens splits a rich rule into words and key="value" pairs.
func richTokens(s string) []string {
	var toks []string
	var cur strings.Builder
	inQ := false
	for _, c := range s {
		switch {
		case c == '"':
			inQ = !inQ
			cur.WriteRune(c)
		case (c == ' ' || c == '\t') && !inQ:
			if cur.Len() > 0 {
				toks = append(toks, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(c)
		}
	}
	if cur.Len() > 0 {
		toks = append(toks, cur.String())
	}
	return toks
}

func kv(tok string) (string, string, bool) {
	k, v, ok := strings.Cut(tok, "=")
	if !ok {
		return "", "", false
	}
	return k, strings.Trim(v, `"`), true
}

// parseRichRule parses a rich rule as listed by --list-rich-rules. OK is
// false for elements the managed model does not produce.
func parseRichRule(s string) richRule {
	rr := richRule{OK: true}
	a := atom{Dir: agentv1.FirewallDirection_FIREWALL_DIRECTION_IN, Proto: agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY}
	toks := richTokens(s)
	if len(toks) == 0 || toks[0] != "rule" {
		rr.OK = false
		return rr
	}
	element := ""
	for _, t := range toks[1:] {
		if k, v, ok := kv(t); ok {
			switch element + "." + k {
			case ".family":
			case ".priority":
				p, err := strconv.Atoi(v)
				if err != nil {
					rr.OK = false
				}
				rr.Priority, rr.HasPriority = p, true
			case "source.address":
				a.Src = canonAddrStrict(v, &rr.OK)
			case "destination.address":
				a.Dst = canonAddrStrict(v, &rr.OK)
			case "port.port":
				pr, err := parsePortRange(v, "-")
				if err != nil {
					rr.OK = false
					break
				}
				a.From, a.To = pr.GetFrom(), pr.GetTo()
			case "port.protocol", "protocol.value":
				switch v {
				case "tcp":
					a.Proto = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP
				case "udp":
					a.Proto = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP
				case "icmp", "ipv6-icmp":
					a.Proto = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP
				default:
					rr.OK = false
				}
			case "log.prefix":
				rr.LogPrefix = v
			case "log.level":
			default:
				rr.OK = false
			}
			continue
		}
		switch t {
		case "source", "destination", "port", "protocol", "log":
			element = t
			if t == "log" {
				a.Log = true
			}
		case "accept":
			a.Action = agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT
			element = ""
		case "drop":
			a.Action = agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP
			element = ""
		case "reject":
			a.Action = agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT
			element = "reject"
		default:
			rr.OK = false
		}
	}
	if a.Action == agentv1.FirewallVerdict_FIREWALL_VERDICT_UNSPECIFIED {
		rr.OK = false
	}
	rr.Atom = a
	return rr
}

func canonAddrStrict(v string, ok *bool) string {
	if _, err := parsePrefix(v); err != nil {
		*ok = false
		return v
	}
	return canonAddr(v)
}

func firewalldManaged(rr richRule) bool {
	return rr.HasPriority && rr.Priority >= FirewalldPriorityBase && rr.Priority < firewalldPriorityEnd
}

// parseFirewalldState builds the state from the permanent rich rules, the
// zone target and the "--list-all" output. last supplies ids and comments.
func parseFirewalldState(zone, target, richList, listAll string, last *agentv1.FirewallRuleset) *State {
	st := &State{Managed: &agentv1.FirewallRuleset{}}
	switch strings.TrimSpace(target) {
	case "DROP":
		st.Managed.InputPolicy = agentv1.FirewallPolicy_FIREWALL_POLICY_DROP
	case "ACCEPT":
		st.Managed.InputPolicy = agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT
	default:
		st.Foreign = append(st.Foreign, fmt.Sprintf("zone %s target: %s", zone, strings.TrimSpace(target)))
	}
	col := newCollector()
	var lastRules []*agentv1.FirewallRule
	if last != nil {
		lastRules = last.GetRules()
	}
	for _, l := range strings.Split(richList, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		rr := parseRichRule(l)
		if !firewalldManaged(rr) {
			continue // listed with --list-all below
		}
		idx := rr.Priority - FirewalldPriorityBase
		id, comment := "", ""
		if pid, _, ok := parseTag(strings.TrimSuffix(rr.LogPrefix, " ")); ok {
			id = pid
		}
		if idx < len(lastRules) && (id == "" || lastRules[idx].GetId() == id) {
			id, comment = lastRules[idx].GetId(), lastRules[idx].GetComment()
		}
		if id == "" {
			id = fmt.Sprintf("rule-%d", idx)
		}
		native := fmt.Sprintf("zone %s: %s", zone, l)
		if !rr.OK {
			col.bad(id, native)
			continue
		}
		col.add(id, comment, native, []atom{rr.Atom})
	}
	rules, modified := col.result()
	st.Managed.Rules = rules
	for _, l := range strings.Split(listAll, "\n") {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "rule ") && firewalldManaged(parseRichRule(t)) {
			continue
		}
		st.Foreign = append(st.Foreign, fmt.Sprintf("zone %s: %s", zone, t))
	}
	st.Foreign = append(st.Foreign, modified...)
	return st
}

// Get implements Backend.
func (f *Firewalld) Get(ctx context.Context, last *agentv1.FirewallRuleset) (*State, error) {
	_, active, err := f.Detect(ctx)
	if err != nil {
		return nil, err
	}
	if !active {
		return &State{Managed: &agentv1.FirewallRuleset{}, Foreign: []string{"firewalld is not running"}}, nil
	}
	zone, err := f.zoneName(ctx)
	if err != nil {
		return nil, err
	}
	z := "--zone=" + zone
	target, err := f.h.runOK(ctx, false, "firewall-cmd", "--permanent", z, "--get-target")
	if err != nil {
		return nil, err
	}
	rich, err := f.h.runOK(ctx, false, "firewall-cmd", "--permanent", z, "--list-rich-rules")
	if err != nil {
		return nil, err
	}
	all, err := f.h.runOK(ctx, false, "firewall-cmd", z, "--list-all")
	if err != nil {
		return nil, err
	}
	st := parseFirewalldState(zone, target.Stdout, rich.Stdout, all.Stdout, last)
	st.Active = true
	st.Raw = all.Stdout
	return st, nil
}

// Apply implements Backend.
func (f *Firewalld) Apply(ctx context.Context, rs *agentv1.FirewallRuleset) error {
	zone, err := f.zoneName(ctx)
	if err != nil {
		return err
	}
	cmds, err := firewalldCommands(rs, zone)
	if err != nil {
		return err
	}
	z := "--zone=" + zone
	rich, err := f.h.runOK(ctx, false, "firewall-cmd", "--permanent", z, "--list-rich-rules")
	if err != nil {
		return err
	}
	for _, l := range strings.Split(rich.Stdout, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || !firewalldManaged(parseRichRule(l)) {
			continue
		}
		if _, err := f.h.runOK(ctx, true, "firewall-cmd", "--permanent", z, "--remove-rich-rule="+l); err != nil {
			return err
		}
	}
	for _, c := range cmds {
		if _, err := f.h.runOK(ctx, true, "firewall-cmd", c...); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot implements Backend: the permanent zone XML.
func (f *Firewalld) Snapshot(ctx context.Context) (*Snapshot, error) {
	zone, err := f.zoneName(ctx)
	if err != nil {
		return nil, err
	}
	sf, err := f.h.snapshotFile(f.zoneFile(zone))
	if err != nil {
		return nil, fmt.Errorf("firewalld snapshot: %w", err)
	}
	return &Snapshot{Backend: BackendFirewalld, Present: true, Files: []SnapshotFile{sf}}, nil
}

// Restore implements Backend.
func (f *Firewalld) Restore(ctx context.Context, s *Snapshot) error {
	if s == nil || s.Backend != BackendFirewalld || len(s.Files) != 1 {
		return errors.New("firewalld: invalid snapshot")
	}
	file := s.Files[0]
	if !strings.HasPrefix(file.Path, "/etc/firewalld/zones/") || !zoneRe.MatchString(strings.TrimSuffix(strings.TrimPrefix(file.Path, "/etc/firewalld/zones/"), ".xml")) || !strings.HasSuffix(file.Path, ".xml") {
		return fmt.Errorf("firewalld: snapshot path %q not allowed", file.Path)
	}
	if err := f.h.restoreFile(file); err != nil {
		return fmt.Errorf("firewalld restore: %w", err)
	}
	_, err := f.h.runOK(ctx, true, "firewall-cmd", "--reload")
	return err
}
