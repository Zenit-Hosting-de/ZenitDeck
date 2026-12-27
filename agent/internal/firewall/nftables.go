package firewall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Managed nftables table.
const (
	NftFamily = "inet"
	NftTable  = "zenitdeck"
)

// Nftables manages the table "inet zenitdeck". The table is replaced
// atomically with "nft -f" (create-if-missing, delete, recreate in one
// transaction) after a dry run with "nft -c -f". Other tables (iptables-nft,
// docker, k3s, ...) are never touched and reported read-only.
//
// Note: nftables evaluates every base chain of every table; a packet
// dropped by any table is dropped. The managed table can therefore restrict
// but never open traffic that a foreign table drops.
type Nftables struct {
	h           host
	persistPath string
}

// Name implements Backend.
func (n *Nftables) Name() string { return BackendNftables }

// Detect implements Backend. nftables is active when "nft list tables" works.
func (n *Nftables) Detect(ctx context.Context) (bool, bool, error) {
	if !n.h.sys.Has("nft") {
		return false, false, nil
	}
	res, err := n.h.run(ctx, false, "nft", "list", "tables")
	if err != nil {
		return true, false, err
	}
	return true, res.ExitCode == 0, nil
}

// Render implements Backend.
func (n *Nftables) Render(rs *agentv1.FirewallRuleset) (*Plan, error) {
	text, err := renderNft(rs)
	if err != nil {
		return nil, err
	}
	return &Plan{Text: text, Commands: [][]string{{"-c", "-f", "<file>"}, {"-f", "<file>"}}}, nil
}

func nftPolicy(p agentv1.FirewallPolicy) string {
	if p == agentv1.FirewallPolicy_FIREWALL_POLICY_DROP {
		return "drop"
	}
	return "accept"
}

func renderNft(rs *agentv1.FirewallRuleset) (string, error) {
	var b strings.Builder
	b.WriteString("# managed by ZenitDeck - changes are overwritten\n")
	fmt.Fprintf(&b, "table %s %s {}\n", NftFamily, NftTable)
	fmt.Fprintf(&b, "delete table %s %s\n", NftFamily, NftTable)
	fmt.Fprintf(&b, "table %s %s {\n", NftFamily, NftTable)

	b.WriteString("\tchain input {\n")
	fmt.Fprintf(&b, "\t\ttype filter hook input priority filter; policy %s;\n", nftPolicy(rs.GetInputPolicy()))
	fmt.Fprintf(&b, "\t\tct state established,related accept comment %q\n", baseTag)
	fmt.Fprintf(&b, "\t\tiif \"lo\" accept comment %q\n", baseTag)
	fmt.Fprintf(&b, "\t\ticmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept comment %q\n", baseTag)
	for _, r := range rs.GetRules() {
		if r.GetDirection() != agentv1.FirewallDirection_FIREWALL_DIRECTION_IN {
			continue
		}
		for _, l := range nftRuleLines(r) {
			b.WriteString("\t\t" + l + "\n")
		}
	}
	b.WriteString("\t}\n")

	b.WriteString("\tchain forward {\n")
	fmt.Fprintf(&b, "\t\ttype filter hook forward priority filter; policy %s;\n", nftPolicy(rs.GetForwardPolicy()))
	fmt.Fprintf(&b, "\t\tct state established,related accept comment %q\n", baseTag)
	b.WriteString("\t}\n")

	b.WriteString("\tchain output {\n")
	b.WriteString("\t\ttype filter hook output priority filter; policy accept;\n")
	for _, r := range rs.GetRules() {
		if r.GetDirection() != agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT {
			continue
		}
		for _, l := range nftRuleLines(r) {
			b.WriteString("\t\t" + l + "\n")
		}
	}
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String(), nil
}

func nftSet(items []string) string {
	if len(items) == 1 {
		return items[0]
	}
	return "{ " + strings.Join(items, ", ") + " }"
}

func nftRuleLines(r *agentv1.FirewallRule) []string {
	var lines []string
	for _, fa := range splitFamilies(r) {
		var parts []string
		if r.GetInterface() != "" {
			kw := "iifname"
			if r.GetDirection() == agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT {
				kw = "oifname"
			}
			parts = append(parts, fmt.Sprintf("%s %q", kw, r.GetInterface()))
		}
		ipkw := "ip"
		if fa.Fam == famV6 {
			ipkw = "ip6"
		}
		if len(fa.Srcs) > 0 {
			parts = append(parts, ipkw+" saddr "+nftSet(fa.Srcs))
		}
		if len(fa.Dsts) > 0 {
			parts = append(parts, ipkw+" daddr "+nftSet(fa.Dsts))
		}
		switch r.GetProtocol() {
		case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP:
			pn := protoName(r.GetProtocol())
			if len(r.GetPorts()) == 0 {
				parts = append(parts, "meta l4proto "+pn)
			} else {
				ports := make([]string, 0, len(r.GetPorts()))
				for _, p := range r.GetPorts() {
					ports = append(ports, portText(p, "-"))
				}
				parts = append(parts, pn+" dport "+nftSet(ports))
			}
		case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP:
			switch fa.Fam {
			case famV4:
				parts = append(parts, "meta l4proto icmp")
			case famV6:
				parts = append(parts, "meta l4proto ipv6-icmp")
			default:
				parts = append(parts, "meta l4proto { icmp, ipv6-icmp }")
			}
		}
		if r.GetLog() {
			parts = append(parts, fmt.Sprintf("log prefix %q", commentTag+r.GetId()+" "))
		}
		parts = append(parts, verdictName(r.GetAction()))
		parts = append(parts, fmt.Sprintf("comment %q", tagFor(r.GetId(), r.GetComment())))
		lines = append(lines, strings.Join(parts, " "))
	}
	return lines
}

// Apply implements Backend: dry run, then atomic load and persist.
func (n *Nftables) Apply(ctx context.Context, rs *agentv1.FirewallRuleset) error {
	text, err := renderNft(rs)
	if err != nil {
		return err
	}
	if err := n.load(ctx, "apply.nft", text); err != nil {
		return err
	}
	return n.persist(text, true)
}

func (n *Nftables) persist(text string, present bool) error {
	p := n.persistPath
	if p == "" {
		return nil
	}
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
		return fmt.Errorf("nftables persist: invalid path %q", p)
	}
	dst := n.h.path(p)
	if !present {
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("nftables persist remove %s: %w", p, err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return fmt.Errorf("nftables persist mkdir %s: %w", p, err)
	}
	if err := fsutil.WriteFileAtomic(dst, []byte(text), 0o600); err != nil {
		return fmt.Errorf("nftables persist %s: %w", p, err)
	}
	return nil
}

func (n *Nftables) load(ctx context.Context, name, text string) error {
	p, err := n.h.writeWork(name, []byte(text))
	if err != nil {
		return err
	}
	if _, err := n.h.runOK(ctx, false, "nft", "-c", "-f", p); err != nil {
		return fmt.Errorf("nftables validation failed: %w", err)
	}
	if _, err := n.h.runOK(ctx, true, "nft", "-f", p); err != nil {
		return err
	}
	return nil
}

func (n *Nftables) tableExists(ctx context.Context) (bool, error) {
	res, err := n.h.runOK(ctx, false, "nft", "list", "tables")
	if err != nil {
		return false, err
	}
	for _, l := range strings.Split(res.Stdout, "\n") {
		if strings.TrimSpace(l) == "table "+NftFamily+" "+NftTable {
			return true, nil
		}
	}
	return false, nil
}

// Snapshot implements Backend: the managed table as "nft -s list table".
func (n *Nftables) Snapshot(ctx context.Context) (*Snapshot, error) {
	s := &Snapshot{Backend: BackendNftables}
	ok, err := n.tableExists(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return s, nil
	}
	res, err := n.h.runOK(ctx, false, "nft", "-s", "list", "table", NftFamily, NftTable)
	if err != nil {
		return nil, err
	}
	s.Present = true
	s.Text = res.Stdout
	return s, nil
}

// Restore implements Backend.
func (n *Nftables) Restore(ctx context.Context, s *Snapshot) error {
	if s == nil || s.Backend != BackendNftables {
		return errors.New("nftables: snapshot of another backend")
	}
	text := fmt.Sprintf("table %s %s {}\ndelete table %s %s\n", NftFamily, NftTable, NftFamily, NftTable)
	if s.Present {
		text += s.Text
	}
	if err := n.load(ctx, "restore.nft", text); err != nil {
		return err
	}
	return n.persist(text, s.Present)
}

// Get implements Backend.
func (n *Nftables) Get(ctx context.Context, _ *agentv1.FirewallRuleset) (*State, error) {
	_, active, err := n.Detect(ctx)
	if err != nil {
		return nil, err
	}
	res, err := n.h.runOK(ctx, false, "nft", "-s", "list", "ruleset")
	if err != nil {
		return nil, err
	}
	st := parseNftRuleset(res.Stdout)
	st.Active = active
	st.Raw = res.Stdout
	return st, nil
}

// parseNftRuleset parses "nft -s list ruleset" output.
func parseNftRuleset(out string) *State {
	st := &State{Managed: &agentv1.FirewallRuleset{}}
	col := newCollector()
	var table, chain string
	depth := 0
	var unmanaged []string
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		opens, closes := braceCount(line)
		switch {
		case depth == 0 && strings.HasPrefix(line, "table ") && opens > closes:
			table = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "table "), "{"))
			chain = ""
		case depth == 1 && strings.HasPrefix(line, "chain ") && opens > closes:
			chain = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "chain "), "{"))
		case depth == 2 && chain != "" && line != "}":
			managedTable := table == NftFamily+" "+NftTable
			if strings.HasPrefix(line, "type ") {
				if managedTable {
					pol := nftParsePolicy(line)
					switch chain {
					case "input":
						st.Managed.InputPolicy = pol
					case "forward":
						st.Managed.ForwardPolicy = pol
					}
				} else {
					st.Foreign = append(st.Foreign, fmt.Sprintf("%s chain %s: %s", table, chain, line))
				}
				break
			}
			if !managedTable {
				st.Foreign = append(st.Foreign, fmt.Sprintf("%s chain %s: %s", table, chain, line))
				break
			}
			nftParseManaged(col, chain, line, &unmanaged)
		}
		depth += opens - closes
		if depth < 0 {
			depth = 0
		}
		if depth <= 1 {
			chain = ""
		}
		if depth == 0 {
			table = ""
		}
	}
	rules, modified := col.result()
	st.Managed.Rules = rules
	st.Foreign = append(st.Foreign, modified...)
	st.Foreign = append(st.Foreign, unmanaged...)
	return st
}

func braceCount(line string) (opens, closes int) {
	inQ := false
	for _, c := range line {
		switch {
		case c == '"':
			inQ = !inQ
		case inQ:
		case c == '{':
			opens++
		case c == '}':
			closes++
		}
	}
	return
}

func nftParsePolicy(line string) agentv1.FirewallPolicy {
	for _, part := range strings.Split(line, ";") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "policy "); ok {
			if strings.TrimSpace(v) == "drop" {
				return agentv1.FirewallPolicy_FIREWALL_POLICY_DROP
			}
			return agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT
		}
	}
	return agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT
}

func nftParseManaged(col *collector, chain, line string, unmanaged *[]string) {
	toks := nftTokenize(line)
	comment := ""
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].word == "comment" {
			comment = toks[i+1].word
		}
	}
	if comment == baseTag {
		return
	}
	id, cmt, ok := parseTag(comment)
	native := fmt.Sprintf("%s %s chain %s: %s", NftFamily, NftTable, chain, line)
	if !ok {
		*unmanaged = append(*unmanaged, "unmanaged rule in "+native)
		return
	}
	var dir agentv1.FirewallDirection
	switch chain {
	case "input":
		dir = agentv1.FirewallDirection_FIREWALL_DIRECTION_IN
	case "output":
		dir = agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT
	default:
		col.bad(id, native)
		return
	}
	atoms, err := nftParseRule(toks, dir)
	if err != nil {
		col.bad(id, native)
		return
	}
	col.add(id, cmt, native, atoms)
}

type nftTok struct {
	word string
	set  []string // non-nil for "{ a, b }"
}

func nftTokenize(line string) []nftTok {
	var toks []nftTok
	i := 0
	for i < len(line) {
		c := line[i]
		switch c {
		case ' ', '\t':
			i++
		case '"':
			j := strings.IndexByte(line[i+1:], '"')
			if j < 0 {
				toks = append(toks, nftTok{word: line[i+1:]})
				return toks
			}
			toks = append(toks, nftTok{word: line[i+1 : i+1+j]})
			i += j + 2
		case '{':
			j := strings.IndexByte(line[i:], '}')
			if j < 0 {
				j = len(line) - i
			}
			var items []string
			for _, it := range strings.Split(line[i+1:i+j], ",") {
				if it = strings.TrimSpace(it); it != "" {
					items = append(items, strings.Trim(it, `"`))
				}
			}
			if items == nil {
				items = []string{}
			}
			toks = append(toks, nftTok{set: items})
			i += j + 1
		default:
			j := i
			for j < len(line) && line[j] != ' ' && line[j] != '\t' {
				j++
			}
			toks = append(toks, nftTok{word: line[i:j]})
			i = j
		}
	}
	return toks
}

func (t nftTok) values() []string {
	if t.set != nil {
		return t.set
	}
	return []string{t.word}
}

var errNftUnsupported = errors.New("unsupported nftables expression")

// nftParseRule parses the expressions the renderer produces.
func nftParseRule(toks []nftTok, dir agentv1.FirewallDirection) ([]atom, error) {
	var (
		srcs, dsts []string
		ports      []*agentv1.FirewallPortRange
		proto      = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY
		iface      string
		log        bool
		verdict    agentv1.FirewallVerdict
	)
	next := func(i int) (nftTok, bool) {
		if i+1 < len(toks) {
			return toks[i+1], true
		}
		return nftTok{}, false
	}
	setProto := func(vals []string) error {
		switch {
		case len(vals) == 1 && (vals[0] == "tcp" || vals[0] == "udp"):
			p := agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP
			if vals[0] == "udp" {
				p = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP
			}
			proto = p
		case len(vals) == 1 && (vals[0] == "icmp" || vals[0] == "ipv6-icmp" || vals[0] == "icmpv6"):
			proto = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP
		case len(vals) == 2 && vals[0] != vals[1] && isICMPName(vals[0]) && isICMPName(vals[1]):
			proto = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP
		default:
			return errNftUnsupported
		}
		return nil
	}
	for i := 0; i < len(toks); i++ {
		w := toks[i].word
		switch w {
		case "iifname", "oifname":
			t, ok := next(i)
			if !ok || t.set != nil || (w == "iifname") != (dir == agentv1.FirewallDirection_FIREWALL_DIRECTION_IN) {
				return nil, errNftUnsupported
			}
			iface = t.word
			i++
		case "ip", "ip6":
			t, ok := next(i)
			if !ok || i+2 >= len(toks) {
				return nil, errNftUnsupported
			}
			vals := toks[i+2].values()
			switch t.word {
			case "saddr":
				srcs = append(srcs, vals...)
			case "daddr":
				dsts = append(dsts, vals...)
			case "protocol", "nexthdr":
				if err := setProto(vals); err != nil {
					return nil, err
				}
			default:
				return nil, errNftUnsupported
			}
			i += 2
		case "meta":
			t, ok := next(i)
			if !ok || t.word != "l4proto" || i+2 >= len(toks) {
				return nil, errNftUnsupported
			}
			if err := setProto(toks[i+2].values()); err != nil {
				return nil, err
			}
			i += 2
		case "tcp", "udp":
			t, ok := next(i)
			if !ok || t.word != "dport" || i+2 >= len(toks) {
				return nil, errNftUnsupported
			}
			if err := setProto([]string{w}); err != nil {
				return nil, err
			}
			for _, v := range toks[i+2].values() {
				pr, err := parsePortRange(v, "-")
				if err != nil {
					return nil, err
				}
				ports = append(ports, pr)
			}
			i += 2
		case "log":
			log = true
			for i+2 < len(toks) && isNftLogOpt(toks[i+1].word) {
				i += 2
			}
		case "counter":
			for i+2 < len(toks) && (toks[i+1].word == "packets" || toks[i+1].word == "bytes") {
				i += 2
			}
		case "accept":
			verdict = agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT
		case "drop":
			verdict = agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP
		case "reject":
			verdict = agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT
			if t, ok := next(i); ok && t.word == "with" {
				i++
				for i+1 < len(toks) && toks[i+1].word != "comment" {
					i++
				}
			}
		case "comment":
			i++
		default:
			return nil, errNftUnsupported
		}
	}
	if verdict == agentv1.FirewallVerdict_FIREWALL_VERDICT_UNSPECIFIED {
		return nil, errNftUnsupported
	}
	r := &agentv1.FirewallRule{
		Id: "x", Direction: dir, Action: verdict, Protocol: proto, Ports: ports,
		Interface: iface, Log: log,
	}
	for _, s := range srcs {
		if _, err := parsePrefix(s); err != nil {
			return nil, err
		}
		r.Sources = append(r.Sources, canonAddr(s))
	}
	for _, d := range dsts {
		if _, err := parsePrefix(d); err != nil {
			return nil, err
		}
		r.Destinations = append(r.Destinations, canonAddr(d))
	}
	return expand(r), nil
}

func isICMPName(s string) bool { return s == "icmp" || s == "ipv6-icmp" || s == "icmpv6" }

func isNftLogOpt(w string) bool {
	switch w {
	case "prefix", "level", "group", "snaplen", "queue-threshold", "flags":
		return true
	}
	return false
}

func parsePortRange(v, sep string) (*agentv1.FirewallPortRange, error) {
	from, to, isRange := strings.Cut(v, sep)
	f, err := strconv.ParseUint(from, 10, 16)
	if err != nil || f == 0 {
		return nil, fmt.Errorf("invalid port %q", v)
	}
	pr := &agentv1.FirewallPortRange{From: uint32(f)}
	if isRange {
		t, err := strconv.ParseUint(to, 10, 16)
		if err != nil || t < f {
			return nil, fmt.Errorf("invalid port range %q", v)
		}
		if t != f {
			pr.To = uint32(t)
		}
	}
	return pr, nil
}
