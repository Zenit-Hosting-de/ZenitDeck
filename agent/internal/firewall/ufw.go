package firewall

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ufw configuration files (snapshot and state parsing).
var (
	ufwRuleFiles   = []string{"/etc/ufw/user.rules", "/etc/ufw/user6.rules"}
	ufwDefaultFile = "/etc/default/ufw"
)

// UFW manages the ufw rules tagged with the comment "zenitdeck:<id>".
//
// Apply inserts the new managed rules at the top with "ufw prepend" (in
// reverse order, so they keep their order and come before old and foreign
// rules), sets the default policies, and only then deletes obsolete tagged
// rules (by rule specification, reconstructed from the "### tuple ###" lines of
// /etc/ufw/user*.rules) that are not present in the new ruleset. That avoids
// a blackout window where incoming traffic has no allow rules. "ufw reset" is
// never used. The snapshot holds copies of /etc/ufw/user.rules,
// /etc/ufw/user6.rules and /etc/default/ufw; restore writes them back and runs
// "ufw reload".
//
// ufw cannot express ICMP rules; an inactive ufw stores but does not
// enforce rules (FirewallState.active = false).
type UFW struct {
	h host
}

// Name implements Backend.
func (u *UFW) Name() string { return BackendUFW }

// Detect implements Backend.
func (u *UFW) Detect(ctx context.Context) (bool, bool, error) {
	if !u.h.sys.Has("ufw") {
		return false, false, nil
	}
	res, err := u.h.run(ctx, false, "ufw", "status")
	if err != nil {
		return true, false, err
	}
	return true, ufwStatusActive(res.Stdout), nil
}

func ufwStatusActive(out string) bool {
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "Status:"); ok {
			return strings.TrimSpace(v) == "active"
		}
	}
	return false
}

// Render implements Backend.
func (u *UFW) Render(rs *agentv1.FirewallRuleset) (*Plan, error) {
	cmds, err := ufwCommands(rs)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, c := range cmds {
		b.WriteString("ufw " + shellQuote(c) + "\n")
	}
	b.WriteString("# delete obsolete rules with comment zenitdeck:*\n")
	return &Plan{Text: b.String(), Commands: cmds}, nil
}

func ufwPolicy(p agentv1.FirewallPolicy) string {
	if p == agentv1.FirewallPolicy_FIREWALL_POLICY_DROP {
		return "deny"
	}
	return "allow"
}

func ufwAction(v agentv1.FirewallVerdict) string {
	switch v {
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT:
		return "allow"
	case agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT:
		return "reject"
	}
	return "deny"
}

// ufwCommands returns the ufw argument arrays that create the ruleset
// (new rules prepended before default policies, then obsolete tagged rules
// are deleted by Apply).
func ufwCommands(rs *agentv1.FirewallRuleset) ([][]string, error) {
	ruleCmds, err := ufwRuleCommands(rs)
	if err != nil {
		return nil, err
	}
	return append(ruleCmds, ufwPolicyCommands(rs)...), nil
}

func ufwPolicyCommands(rs *agentv1.FirewallRuleset) [][]string {
	var cmds [][]string
	if p := rs.GetInputPolicy(); p != agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED {
		cmds = append(cmds, []string{"default", ufwPolicy(p), "incoming"})
	}
	if p := rs.GetForwardPolicy(); p != agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED {
		cmds = append(cmds, []string{"default", ufwPolicy(p), "routed"})
	}
	return cmds
}

func ufwRuleCommands(rs *agentv1.FirewallRuleset) ([][]string, error) {
	var ruleCmds [][]string
	for _, r := range rs.GetRules() {
		specs, err := ufwRuleSpecs(r)
		if err != nil {
			return nil, err
		}
		for _, s := range specs {
			ruleCmds = append(ruleCmds, append([]string{"prepend"}, s...))
		}
	}
	cmds := make([][]string, 0, len(ruleCmds))
	for i := len(ruleCmds) - 1; i >= 0; i-- {
		cmds = append(cmds, ruleCmds[i])
	}
	return cmds, nil
}

func ufwSpecKey(spec []string) string {
	out := make([]string, len(spec))
	prev := ""
	for i, tok := range spec {
		if (prev == "from" || prev == "to") && tok != "any" {
			out[i] = canonAddr(tok)
		} else {
			out[i] = tok
		}
		prev = tok
	}
	return strings.Join(out, " ")
}

// ufwRuleSpecs returns one rule specification per source/destination pair.
func ufwRuleSpecs(r *agentv1.FirewallRule) ([][]string, error) {
	if r.GetProtocol() == agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP {
		return nil, unsupported(BackendUFW, "rule %s: ICMP rules", r.GetId())
	}
	weight := 0
	ports := make([]string, 0, len(r.GetPorts()))
	for _, p := range r.GetPorts() {
		weight++
		if p.GetTo() != 0 && p.GetTo() != p.GetFrom() {
			weight++
		}
		ports = append(ports, portText(p, ":"))
	}
	if weight > 15 {
		return nil, unsupported(BackendUFW, "rule %s: more than 15 ports (a range counts as two)", r.GetId())
	}
	srcs := r.GetSources()
	if len(srcs) == 0 {
		srcs = []string{""}
	}
	dsts := r.GetDestinations()
	if len(dsts) == 0 {
		dsts = []string{""}
	}
	var out [][]string
	for _, s := range srcs {
		for _, d := range dsts {
			if s != "" && d != "" && addrFamily(s) != addrFamily(d) {
				continue
			}
			spec := []string{ufwAction(r.GetAction())}
			if r.GetDirection() == agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT {
				spec = append(spec, "out")
			} else {
				spec = append(spec, "in")
			}
			if r.GetInterface() != "" {
				spec = append(spec, "on", r.GetInterface())
			}
			if r.GetLog() {
				spec = append(spec, "log")
			}
			if r.GetProtocol() != agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY {
				spec = append(spec, "proto", protoName(r.GetProtocol()))
			}
			spec = append(spec, "from", anyOr(s), "to", anyOr(d))
			if len(ports) > 0 {
				spec = append(spec, "port", strings.Join(ports, ","))
			}
			spec = append(spec, "comment", tagFor(r.GetId(), r.GetComment()))
			out = append(out, spec)
		}
	}
	return out, nil
}

func anyOr(s string) string {
	if s == "" {
		return "any"
	}
	return canonAddr(s)
}

// shellQuote renders args for display only (commands are never run via a shell).
func shellQuote(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t'\"\\$`;&|<>()*?[]{}!#~") {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		} else {
			out[i] = a
		}
	}
	return strings.Join(out, " ")
}

// ufwTuple is one "### tuple ###" line of user.rules/user6.rules.
type ufwTuple struct {
	Action  string // allow, deny, reject, limit
	Log     string // "", "log", "log-all"
	Proto   string
	DPort   string
	Dst     string
	SPort   string
	Src     string
	Dir     string // in, out
	Iface   string
	Comment string
	Route   bool
	Raw     string
	V6      bool
}

// parseUfwTuples parses the tuple lines of a ufw rules file. Unparseable
// tuples (e.g. application rules) are returned with Action "".
func parseUfwTuples(data string, v6 bool) []ufwTuple {
	var out []ufwTuple
	for _, l := range strings.Split(data, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(l), "### tuple ###")
		if !ok {
			continue
		}
		t := ufwTuple{V6: v6}
		f := strings.Fields(rest)
		if len(f) > 0 && strings.HasPrefix(f[len(f)-1], "comment=") {
			if b, err := hex.DecodeString(strings.TrimPrefix(f[len(f)-1], "comment=")); err == nil {
				t.Comment = string(b)
			}
			f = f[:len(f)-1]
		}
		t.Raw = strings.Join(f, " ")
		if len(f) != 7 {
			out = append(out, t)
			continue
		}
		action := f[0]
		if a, ok := strings.CutPrefix(action, "route:"); ok {
			t.Route = true
			action = a
		}
		t.Action, t.Log, _ = strings.Cut(action, "_")
		t.Proto, t.DPort, t.Dst, t.SPort, t.Src = f[1], f[2], f[3], f[4], f[5]
		t.Dir, t.Iface, _ = strings.Cut(f[6], "_")
		if strings.Contains(t.Dst, "_") || strings.Contains(t.Src, "_") || strings.Contains(t.Iface, "_") {
			// Application rules and route rules with two interfaces.
			t.Action = ""
		}
		out = append(out, t)
	}
	return out
}

func ufwAnyAddr(s string) bool { return s == "0.0.0.0/0" || s == "::/0" || s == "any" }

func (t ufwTuple) text() string {
	fam := "v4"
	if t.V6 {
		fam = "v6"
	}
	s := fam + ": " + t.Raw
	if t.Comment != "" {
		s += " (comment: " + t.Comment + ")"
	}
	return s
}

// atoms converts a managed tuple.
func (t ufwTuple) atoms() ([]atom, error) {
	if t.Action == "" || t.Route || t.SPort != "any" {
		return nil, errors.New("unsupported ufw rule")
	}
	r := &agentv1.FirewallRule{Id: "x"}
	switch t.Action {
	case "allow":
		r.Action = agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT
	case "deny":
		r.Action = agentv1.FirewallVerdict_FIREWALL_VERDICT_DROP
	case "reject":
		r.Action = agentv1.FirewallVerdict_FIREWALL_VERDICT_REJECT
	default:
		return nil, errors.New("unsupported ufw action")
	}
	switch t.Log {
	case "":
	case "log":
		r.Log = true
	default:
		return nil, errors.New("unsupported ufw log type")
	}
	switch t.Dir {
	case "in":
		r.Direction = agentv1.FirewallDirection_FIREWALL_DIRECTION_IN
	case "out":
		r.Direction = agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT
	default:
		return nil, errors.New("unsupported ufw direction")
	}
	r.Interface = t.Iface
	switch t.Proto {
	case "tcp":
		r.Protocol = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP
	case "udp":
		r.Protocol = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP
	case "any":
		r.Protocol = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY
	default:
		return nil, errors.New("unsupported ufw protocol")
	}
	if t.DPort != "any" {
		if r.Protocol == agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY {
			// "ufw allow 22" without proto: both tcp and udp; not managed syntax.
			return nil, errors.New("port without protocol")
		}
		for _, p := range strings.Split(t.DPort, ",") {
			pr, err := parsePortRange(p, ":")
			if err != nil {
				return nil, err
			}
			r.Ports = append(r.Ports, pr)
		}
	}
	if !ufwAnyAddr(t.Src) {
		r.Sources = []string{t.Src}
	}
	if !ufwAnyAddr(t.Dst) {
		r.Destinations = []string{t.Dst}
	}
	for _, a := range append(append([]string(nil), r.Sources...), r.Destinations...) {
		if _, err := parsePrefix(a); err != nil {
			return nil, err
		}
	}
	return expand(r), nil
}

// deleteSpec reconstructs the rule specification for "ufw delete".
func (t ufwTuple) deleteSpec() []string {
	spec := []string{t.Action, t.Dir}
	if t.Iface != "" {
		spec = append(spec, "on", t.Iface)
	}
	if t.Log != "" {
		// ufw only finds a logged rule if the log type matches.
		spec = append(spec, t.Log)
	}
	if t.Proto != "any" {
		spec = append(spec, "proto", t.Proto)
	}
	src, dst := t.Src, t.Dst
	if ufwAnyAddr(src) {
		src = "any"
	}
	if ufwAnyAddr(dst) {
		dst = "any"
	}
	spec = append(spec, "from", src)
	if t.SPort != "any" {
		spec = append(spec, "port", t.SPort)
	}
	spec = append(spec, "to", dst)
	if t.DPort != "any" {
		spec = append(spec, "port", t.DPort)
	}
	return spec
}

func (u *UFW) readTuples() ([]ufwTuple, error) {
	var all []ufwTuple
	for i, f := range ufwRuleFiles {
		data, err := u.h.readFile(f)
		if err != nil {
			if i == 1 && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("ufw: %w", err)
		}
		all = append(all, parseUfwTuples(string(data), i == 1)...)
	}
	return all, nil
}

// parseUfwDefaults reads DEFAULT_INPUT_POLICY / DEFAULT_FORWARD_POLICY.
func parseUfwDefaults(data string) (input, forward agentv1.FirewallPolicy, notes []string) {
	conv := func(key, v string) agentv1.FirewallPolicy {
		switch v {
		case "ACCEPT":
			return agentv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT
		case "DROP":
			return agentv1.FirewallPolicy_FIREWALL_POLICY_DROP
		case "REJECT":
			notes = append(notes, "default "+key+": REJECT")
			return agentv1.FirewallPolicy_FIREWALL_POLICY_DROP
		}
		return agentv1.FirewallPolicy_FIREWALL_POLICY_UNSPECIFIED
	}
	for _, l := range strings.Split(data, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "DEFAULT_INPUT_POLICY":
			input = conv("incoming", v)
		case "DEFAULT_FORWARD_POLICY":
			forward = conv("routed", v)
		case "DEFAULT_OUTPUT_POLICY":
			if v != "ACCEPT" {
				notes = append(notes, "default outgoing: "+v)
			}
		}
	}
	return input, forward, notes
}

// parseUfwState builds the state from the rule files and /etc/default/ufw.
func parseUfwState(tuples []ufwTuple, defaults string) *State {
	st := &State{Managed: &agentv1.FirewallRuleset{}}
	var notes []string
	st.Managed.InputPolicy, st.Managed.ForwardPolicy, notes = parseUfwDefaults(defaults)
	col := newCollector()
	for _, t := range tuples {
		id, cmt, ok := parseTag(t.Comment)
		if !ok {
			st.Foreign = append(st.Foreign, t.text())
			continue
		}
		atoms, err := t.atoms()
		if err != nil {
			col.bad(id, t.text())
			continue
		}
		col.add(id, cmt, t.text(), atoms)
	}
	rules, modified := col.result()
	st.Managed.Rules = rules
	st.Foreign = append(st.Foreign, modified...)
	st.Foreign = append(st.Foreign, notes...)
	return st
}

// Get implements Backend.
func (u *UFW) Get(ctx context.Context, _ *agentv1.FirewallRuleset) (*State, error) {
	_, active, err := u.Detect(ctx)
	if err != nil {
		return nil, err
	}
	tuples, err := u.readTuples()
	if err != nil {
		return nil, err
	}
	defaults, err := u.h.readFile(ufwDefaultFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("ufw: %w", err)
	}
	st := parseUfwState(tuples, string(defaults))
	st.Active = active
	res, err := u.h.run(ctx, false, "ufw", "status", "verbose")
	if err == nil {
		st.Raw = res.Stdout
	}
	if !active {
		for _, f := range ufwRuleFiles {
			if data, err := u.h.readFile(f); err == nil {
				st.Raw += "\n# " + f + "\n" + string(data)
			}
		}
	}
	return st, nil
}

// Apply implements Backend.
func (u *UFW) Apply(ctx context.Context, rs *agentv1.FirewallRuleset) error {
	ruleCmds, err := ufwRuleCommands(rs)
	if err != nil {
		return err
	}
	policyCmds := ufwPolicyCommands(rs)
	if defaults, err := u.h.readFile(ufwDefaultFile); err == nil && !ufwIPv6Enabled(string(defaults)) {
		for _, r := range rs.GetRules() {
			for _, a := range append(append([]string(nil), r.GetSources()...), r.GetDestinations()...) {
				if addrFamily(a) == famV6 {
					return unsupported(BackendUFW, "rule %s: IPv6 address %s while IPV6=no in %s", r.GetId(), a, ufwDefaultFile)
				}
			}
		}
	}
	tuples, err := u.readTuples()
	if err != nil {
		return err
	}
	// Prepend new rules and set default policies before removing obsolete
	// rules so existing allow rules (e.g. SSH/panel) never drop out mid-apply.
	newSpecs := make(map[string]bool, len(ruleCmds))
	for _, c := range ruleCmds {
		if len(c) >= 3 && c[len(c)-2] == "comment" {
			newSpecs[ufwSpecKey(c[1:len(c)-2])] = true
		}
		if _, err := u.h.runOK(ctx, true, "ufw", c...); err != nil {
			return err
		}
	}
	for _, c := range policyCmds {
		if _, err := u.h.runOK(ctx, true, "ufw", c...); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, t := range tuples {
		if _, _, ok := parseTag(t.Comment); !ok || t.Action == "" {
			continue
		}
		spec := t.deleteSpec()
		key := ufwSpecKey(spec)
		if newSpecs[key] || seen[key] {
			continue
		}
		seen[key] = true
		res, err := u.h.run(ctx, true, "ufw", append([]string{"--force", "delete"}, spec...)...)
		if err != nil {
			return fmt.Errorf("ufw delete %s: %w", key, err)
		}
		if res.ExitCode != 0 && !strings.Contains(res.Stdout+res.Stderr, "non-existent") {
			return fmt.Errorf("ufw delete %s: exit code %d: %s", key, res.ExitCode, firstLine(res.Stderr+res.Stdout))
		}
	}
	if err := u.reconcileOrderAndTags(ctx, ruleCmds); err != nil {
		return err
	}
	return nil
}

type ufwTargetRule struct {
	key     string
	spec    []string
	comment string
	cmd     []string
}

func ufwTargetRules(ruleCmds [][]string) []ufwTargetRule {
	out := make([]ufwTargetRule, 0, len(ruleCmds))
	seen := make(map[string]bool, len(ruleCmds))
	// ruleCmds is reversed for "ufw prepend"; iterate backwards for target order.
	for i := len(ruleCmds) - 1; i >= 0; i-- {
		c := ruleCmds[i]
		if len(c) < 3 || c[len(c)-2] != "comment" {
			continue
		}
		spec := append([]string(nil), c[1:len(c)-2]...)
		key := ufwSpecKey(spec)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ufwTargetRule{
			key:     key,
			spec:    spec,
			comment: c[len(c)-1],
			cmd:     c,
		})
	}
	return out
}

// ufwMaxMismatchedIndex returns the highest target index that must be deleted
// and re-prepended (together with all earlier target rules) so managed rules
// match target order and comments in both IPv4 and IPv6 rule files, or -1 if
// all matching target rules already satisfy order and comment invariants.
func ufwMaxMismatchedIndex(targets []ufwTargetRule, tuples []ufwTuple) (int, string) {
	idxByKey := make(map[string]int, len(targets))
	for i, tr := range targets {
		idxByKey[tr.key] = i
	}
	maxBad := -1
	reason := ""
	noteBad := func(idx int, msg string) {
		if idx > maxBad {
			maxBad = idx
			reason = msg
		}
	}
	for _, v6 := range []bool{false, true} {
		type seenTuple struct {
			pos     int
			comment string
		}
		byKey := map[string][]seenTuple{}
		pos := 0
		for _, t := range tuples {
			if t.V6 != v6 || t.Action == "" {
				continue
			}
			if _, _, ok := parseTag(t.Comment); !ok {
				continue
			}
			key := ufwSpecKey(t.deleteSpec())
			if _, want := idxByKey[key]; !want {
				continue
			}
			byKey[key] = append(byKey[key], seenTuple{pos: pos, comment: t.Comment})
			pos++
		}
		famName := "v4"
		if v6 {
			famName = "v6"
		}
		lastPos := pos
		for i := len(targets) - 1; i >= 0; i-- {
			tr := targets[i]
			hits := byKey[tr.key]
			if len(hits) == 0 {
				continue
			}
			if len(hits) > 1 {
				noteBad(i, fmt.Sprintf("%s duplicate managed rule %q", famName, tr.key))
				lastPos = -1
				continue
			}
			h := hits[0]
			if h.comment != tr.comment {
				noteBad(i, fmt.Sprintf("%s rule %q comment %q != %q", famName, tr.key, h.comment, tr.comment))
				lastPos = -1
				continue
			}
			if h.pos >= lastPos {
				noteBad(i, fmt.Sprintf("%s rule %q out of order", famName, tr.key))
				lastPos = -1
				continue
			}
			lastPos = h.pos
		}
	}
	return maxBad, reason
}

func (u *UFW) reconcileOrderAndTags(ctx context.Context, ruleCmds [][]string) error {
	targets := ufwTargetRules(ruleCmds)
	if len(targets) == 0 {
		return nil
	}
	after, err := u.readTuples()
	if err != nil {
		return err
	}
	maxBad, reason := ufwMaxMismatchedIndex(targets, after)
	if maxBad < 0 {
		return nil
	}
	// Delete and re-prepend targets[0..maxBad] from bottom to top so they land
	// at the top of the ruleset in target order with refreshed comments while
	// leaving already-ordered suffix rules untouched.
	for i := maxBad; i >= 0; i-- {
		tr := targets[i]
		res, err := u.h.run(ctx, true, "ufw", append([]string{"--force", "delete"}, tr.spec...)...)
		if err != nil {
			return fmt.Errorf("ufw replace delete %s: %w", tr.key, err)
		}
		if res.ExitCode != 0 && !strings.Contains(res.Stdout+res.Stderr, "non-existent") {
			return fmt.Errorf("ufw replace delete %s: exit code %d: %s", tr.key, res.ExitCode, firstLine(res.Stderr+res.Stdout))
		}
		if _, err := u.h.runOK(ctx, true, "ufw", tr.cmd...); err != nil {
			return err
		}
	}
	verified, err := u.readTuples()
	if err != nil {
		return err
	}
	if bad, msg := ufwMaxMismatchedIndex(targets, verified); bad >= 0 {
		return fmt.Errorf("ufw: ruleset verification failed after apply (%s; initial: %s)", msg, reason)
	}
	return nil
}

// Snapshot implements Backend.
func (u *UFW) Snapshot(context.Context) (*Snapshot, error) {
	s := &Snapshot{Backend: BackendUFW, Present: true}
	for _, f := range append(append([]string(nil), ufwRuleFiles...), ufwDefaultFile) {
		sf, err := u.h.snapshotFile(f)
		if err != nil {
			return nil, fmt.Errorf("ufw snapshot: %w", err)
		}
		s.Files = append(s.Files, sf)
	}
	return s, nil
}

// Restore implements Backend.
func (u *UFW) Restore(ctx context.Context, s *Snapshot) error {
	if s == nil || s.Backend != BackendUFW {
		return errors.New("ufw: snapshot of another backend")
	}
	for _, f := range s.Files {
		if err := checkSnapshotPath(f.Path, append(append([]string(nil), ufwRuleFiles...), ufwDefaultFile)); err != nil {
			return err
		}
		if err := u.h.restoreFile(f); err != nil {
			return fmt.Errorf("ufw restore %s: %w", f.Path, err)
		}
	}
	_, err := u.h.runOK(ctx, true, "ufw", "reload")
	return err
}

func checkSnapshotPath(p string, allowed []string) error {
	for _, a := range allowed {
		if p == a {
			return nil
		}
	}
	return fmt.Errorf("snapshot path %q not allowed", p)
}

// ufwIPv6Enabled reports the IPV6 setting of /etc/default/ufw (default yes).
func ufwIPv6Enabled(defaults string) bool {
	for _, l := range strings.Split(defaults, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && k == "IPV6" {
			return strings.Trim(strings.TrimSpace(v), `"'`) != "no"
		}
	}
	return true
}
