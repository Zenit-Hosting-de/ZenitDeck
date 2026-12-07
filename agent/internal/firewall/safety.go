package firewall

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Environment is the host knowledge the safety analysis needs.
type Environment struct {
	// SSHPorts are the ports sshd listens on.
	SSHPorts []int
	// PanelPort is the TCP port of the agent gateway; 0 skips the check.
	PanelPort int
	// PanelHost is the configured gateway host (for messages).
	PanelHost string
	// PanelAddrs are the resolved addresses of PanelHost; empty if the
	// resolution failed (rules with destinations are then uncertain).
	PanelAddrs []netip.Addr
	// Kubernetes is the installed distribution ("", DistroK3s, DistroRKE2).
	Kubernetes string
}

// verdict of the analysis for one probe.
type verdict int

const (
	vAllowed verdict = iota
	vBlocked
	// vPartial: blocked for some sources/destinations/interfaces only, or
	// allowed only for some.
	vPartial
)

type probe struct {
	dir   agentv1.FirewallDirection
	proto agentv1.FirewallProtocol
	port  uint32
	// peer is the remote address if known (destination for OUT probes).
	peer netip.Addr
}

type match int

const (
	mNo match = iota
	mYes
	mMaybe
)

// matchRule reports whether r matches every packet of the probe (mYes),
// none (mNo) or some (mMaybe).
func matchRule(r *agentv1.FirewallRule, p probe) match {
	if r.GetDirection() != p.dir {
		return mNo
	}
	switch r.GetProtocol() {
	case agentv1.FirewallProtocol_FIREWALL_PROTOCOL_ANY:
	case p.proto:
	default:
		return mNo
	}
	if len(r.GetPorts()) > 0 {
		in := false
		for _, pr := range r.GetPorts() {
			to := pr.GetTo()
			if to == 0 {
				to = pr.GetFrom()
			}
			if p.port >= pr.GetFrom() && p.port <= to {
				in = true
			}
		}
		if !in {
			return mNo
		}
	}
	res := mYes
	// Local side (sources of OUT rules, destinations of IN rules) and the
	// interface are unknown: the rule matches only some packets.
	local, remote := r.GetDestinations(), r.GetSources()
	if p.dir == agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT {
		local, remote = r.GetSources(), r.GetDestinations()
	}
	if !coversAll(local) {
		res = mMaybe
	}
	if r.GetInterface() != "" {
		if r.GetInterface() == "lo" {
			return mNo
		}
		res = mMaybe
	}
	if len(remote) > 0 {
		if !p.peer.IsValid() {
			if !coversAll(remote) {
				res = mMaybe
			}
		} else {
			hit := false
			for _, s := range remote {
				if pf, err := parsePrefix(s); err == nil && pf.Contains(p.peer) {
					hit = true
				}
			}
			if !hit {
				return mNo
			}
		}
	}
	return res
}

// coversAll reports whether addrs is empty or contains both 0.0.0.0/0 and ::/0.
func coversAll(addrs []string) bool {
	if len(addrs) == 0 {
		return true
	}
	v4, v6 := false, false
	for _, a := range addrs {
		if pf, err := parsePrefix(a); err == nil && pf.Bits() == 0 {
			if pf.Addr().Is4() {
				v4 = true
			} else {
				v6 = true
			}
		}
	}
	return v4 && v6
}

// evaluate walks the rules first-match. It returns the verdict and the
// deciding rule id ("" = default policy).
func evaluate(rs *agentv1.FirewallRuleset, p probe) (verdict, string) {
	maybeAccept, maybeBlock := false, false
	maybeBlockID := ""
	for _, r := range rs.GetRules() {
		m := matchRule(r, p)
		if m == mNo {
			continue
		}
		accept := r.GetAction() == agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT
		if m == mMaybe {
			if accept {
				maybeAccept = true
			} else if !maybeBlock {
				maybeBlock, maybeBlockID = true, r.GetId()
			}
			continue
		}
		if accept {
			if maybeBlock {
				return vPartial, maybeBlockID
			}
			return vAllowed, ""
		}
		if maybeAccept {
			return vPartial, r.GetId()
		}
		return vBlocked, r.GetId()
	}
	// Default policy. Output is always accepted by the managed part.
	blocked := p.dir == agentv1.FirewallDirection_FIREWALL_DIRECTION_IN &&
		rs.GetInputPolicy() == agentv1.FirewallPolicy_FIREWALL_POLICY_DROP
	switch {
	case blocked && maybeAccept:
		return vPartial, ""
	case blocked:
		return vBlocked, ""
	case maybeBlock:
		return vPartial, maybeBlockID
	}
	return vAllowed, ""
}

// Analyze returns the warnings for rs. Blocking warnings make Apply refuse
// the ruleset without force: currently only a certain block of the
// connection to the panel.
func Analyze(rs *agentv1.FirewallRuleset, env Environment, k8sPorts []PortSpec) []*agentv1.FirewallWarning {
	var out []*agentv1.FirewallWarning
	in := agentv1.FirewallDirection_FIREWALL_DIRECTION_IN
	tcp := agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP

	for _, port := range env.SSHPorts {
		v, id := evaluate(rs, probe{dir: in, proto: tcp, port: uint32(port)})
		if v == vBlocked {
			out = append(out, &agentv1.FirewallWarning{
				Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_SSH, RuleId: id, Port: uint32(port), Protocol: "tcp", Certain: true,
				Message: fmt.Sprintf("SSH port %d/tcp is blocked from all sources (%s); new SSH logins will be impossible", port, decider(id)),
			})
		}
	}

	if env.PanelPort > 0 {
		out = append(out, panelWarnings(rs, env)...)
	}

	if env.Kubernetes != "" {
		for _, ps := range k8sPorts {
			if len(ps.Distros) > 0 && !slices.Contains(ps.Distros, env.Kubernetes) {
				continue
			}
			proto := tcp
			if ps.Protocol == "udp" {
				proto = agentv1.FirewallProtocol_FIREWALL_PROTOCOL_UDP
			}
			to := ps.To
			if to < ps.Port {
				to = ps.Port
			}
			for port := ps.Port; port <= to; port++ {
				v, id := evaluate(rs, probe{dir: in, proto: proto, port: uint32(port)})
				if v != vBlocked {
					continue
				}
				out = append(out, &agentv1.FirewallWarning{
					Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_KUBERNETES, RuleId: id, Port: uint32(port), Protocol: ps.Protocol, Certain: true,
					Message: fmt.Sprintf("port %d/%s required by %s is blocked from all sources (%s)", port, ps.Protocol, env.Kubernetes, decider(id)),
				})
			}
		}
		if rs.GetForwardPolicy() == agentv1.FirewallPolicy_FIREWALL_POLICY_DROP {
			out = append(out, &agentv1.FirewallWarning{
				Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_KUBERNETES, Certain: true,
				Message: fmt.Sprintf("forward policy DROP blocks pod and service traffic of %s", env.Kubernetes),
			})
		}
	}
	return out
}

func panelWarnings(rs *agentv1.FirewallRuleset, env Environment) []*agentv1.FirewallWarning {
	out := agentv1.FirewallDirection_FIREWALL_DIRECTION_OUT
	tcp := agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP
	addrs := env.PanelAddrs
	if len(addrs) == 0 {
		addrs = []netip.Addr{{}} // unknown peer
	}
	blocked, partial := 0, 0
	id := ""
	for _, a := range addrs {
		v, rid := evaluate(rs, probe{dir: out, proto: tcp, port: uint32(env.PanelPort), peer: a})
		switch v {
		case vBlocked:
			blocked++
			if id == "" {
				id = rid
			}
		case vPartial:
			partial++
			if id == "" {
				id = rid
			}
		}
	}
	target := fmt.Sprintf("%s:%d", env.PanelHost, env.PanelPort)
	switch {
	case blocked == len(addrs):
		return []*agentv1.FirewallWarning{{
			Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_PANEL, RuleId: id, Port: uint32(env.PanelPort), Protocol: "tcp",
			Blocking: true, Certain: true,
			Message: fmt.Sprintf("outgoing connection to the panel (%s) is blocked (%s); the agent would lose its connection", target, decider(id)),
		}}
	case blocked > 0 || partial > 0:
		return []*agentv1.FirewallWarning{{
			Kind: agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_PANEL, RuleId: id, Port: uint32(env.PanelPort), Protocol: "tcp",
			Message: fmt.Sprintf("outgoing connection to the panel (%s) may be blocked depending on address or interface (%s)", target, decider(id)),
		}}
	}
	return nil
}

func decider(id string) string {
	if id == "" {
		return "default policy"
	}
	return "rule " + id
}

// WarningTexts renders warnings as strings ("blocking: " prefix for
// blocking ones).
func WarningTexts(ws []*agentv1.FirewallWarning) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		s := w.GetMessage()
		if w.GetBlocking() {
			s = "blocking: " + s
		}
		out = append(out, s)
	}
	return out
}

// Blocking reports whether any warning is blocking.
func Blocking(ws []*agentv1.FirewallWarning) bool {
	for _, w := range ws {
		if w.GetBlocking() {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Environment detection
// ---------------------------------------------------------------------------

// EnvProbe collects the Environment of the host.
type EnvProbe struct {
	h   host
	cfg Config
	// PanelEndpoint is host:port of the agent gateway (agent.json
	// panel.agent_endpoint).
	PanelEndpoint string
	// Resolve resolves the panel host; nil uses net.DefaultResolver.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Collect implements the environment detection.
func (e *EnvProbe) Collect(ctx context.Context) Environment {
	env := Environment{SSHPorts: e.sshPorts(ctx), Kubernetes: e.kubernetes()}
	if host, port, err := net.SplitHostPort(e.PanelEndpoint); err == nil {
		if p, err := strconv.Atoi(port); err == nil && p > 0 && p < 65536 {
			env.PanelPort, env.PanelHost = p, host
			env.PanelAddrs = e.resolve(ctx, host)
		}
	}
	return env
}

func (e *EnvProbe) resolve(ctx context.Context, host string) []netip.Addr {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a.Unmap()}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resolve := e.Resolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	addrs, err := resolve(ctx, host)
	if err != nil {
		return nil
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.Unmap())
	}
	return out
}

func (e *EnvProbe) kubernetes() string {
	for _, d := range []string{DistroRKE2, DistroK3s} {
		for _, p := range e.cfg.KubernetesDetect[d] {
			if e.h.sys.Exists(p) {
				return d
			}
		}
	}
	return ""
}

// sshPorts returns the configured override, else "sshd -T", else the Port
// directives of the sshd configuration, else 22.
func (e *EnvProbe) sshPorts(ctx context.Context) []int {
	if len(e.cfg.SSHPorts) > 0 {
		return append([]int(nil), e.cfg.SSHPorts...)
	}
	if res, err := e.h.run(ctx, false, "sshd", "-T"); err == nil && res.ExitCode == 0 {
		if ports := parseSSHDPorts(res.Stdout, nil); len(ports) > 0 {
			return ports
		}
	}
	for _, c := range e.cfg.SSHDConfigs {
		if ports := parseSSHDPorts("", func() (string, []string) { return e.readConfigTree(c, 0) }); len(ports) > 0 {
			return ports
		}
	}
	return []int{22}
}

// readConfigTree returns the config text including Include files (depth 4).
func (e *EnvProbe) readConfigTree(path string, depth int) (string, []string) {
	data, err := e.h.readFile(path)
	if err != nil || depth > 4 {
		return "", nil
	}
	var b strings.Builder
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		f := strings.Fields(line)
		if len(f) >= 2 && strings.EqualFold(f[0], "Include") {
			for _, pat := range f[1:] {
				if !filepath.IsAbs(pat) {
					pat = filepath.Join("/etc/ssh", pat)
				}
				matches, _ := filepath.Glob(e.h.path(pat))
				slices.Sort(matches)
				for _, m := range matches {
					rel, err := filepath.Rel(e.h.path("/"), m)
					if err != nil {
						continue
					}
					sub, _ := e.readConfigTree("/"+rel, depth+1)
					b.WriteString(sub)
				}
			}
			continue
		}
		b.WriteString(line + "\n")
	}
	return b.String(), nil
}

// parseSSHDPorts extracts "port N" lines (sshd -T) or "Port N" directives.
// Directives inside Match blocks are ignored.
func parseSSHDPorts(text string, load func() (string, []string)) []int {
	if load != nil {
		text, _ = load()
	}
	var ports []int
	inMatch := false
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(strings.TrimSpace(l))
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if strings.EqualFold(f[0], "Match") {
			inMatch = true
			continue
		}
		if inMatch || !strings.EqualFold(f[0], "Port") {
			continue
		}
		p, err := strconv.Atoi(f[1])
		if err == nil && p > 0 && p < 65536 && !slices.Contains(ports, p) {
			ports = append(ports, p)
		}
	}
	return ports
}

// NewEnvProbe returns the environment detection for the host of sys (nil =
// the running host). panelEndpoint is agent.json panel.agent_endpoint.
func NewEnvProbe(cfg Config, sys *pkgmgr.System, panelEndpoint string) *EnvProbe {
	return &EnvProbe{h: newHost(sys, cfg, ""), cfg: cfg, PanelEndpoint: panelEndpoint}
}
