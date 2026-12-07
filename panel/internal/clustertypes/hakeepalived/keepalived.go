// Package hakeepalived implements the cluster type "ha-keepalived"
// (keepalived/VRRP virtual IPs) on the clustertypes.Provider interface
// (docs/ARCHITECTURE.md 8, docs/cluster-plugins.md).
//
//   - Render: the structured configuration (instances, priorities, per member
//     interfaces and unicast addresses) is rendered into one
//     agentv1.KeepalivedConfig per member; the agent writes keepalived.conf
//     from it (no free text, no scripts) and tests it with keepalived -t.
//   - PlanCreate: dry-run render on all members (config test), then per
//     member in ascending priority: write, enable and restart the unit
//     (the preferred master last, so the VIP moves once).
//   - PlanJoin: new members like create; existing members are re-rendered
//     (reload) only when unicast peers change.
//   - PlanRemove (destructive: a removed VIP holder hands over the address):
//     stop and disable keepalived on the removed members; re-render the
//     remaining members when unicast peers change.
//   - Status/Report: KeepalivedStatus on every member; a VIP held by no or by
//     several members (split brain) is critical; unreachable members, an
//     inactive unit or FAULT instances are degraded.
package hakeepalived

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Type is the cluster type name.
const Type = "ha-keepalived"

//go:embed schemas/ha-keepalived.json
var schema []byte

// Instance is one VRRP instance of the type configuration.
type Instance struct {
	Name               string   `json:"name"`
	Interface          string   `json:"interface"`
	VirtualRouterID    int      `json:"virtual_router_id"`
	VirtualIPAddresses []string `json:"virtual_ipaddresses"`
	AdvertInt          int      `json:"advert_int,omitempty"`
	Nopreempt          bool     `json:"nopreempt,omitempty"`
	TrackInterfaces    []string `json:"track_interfaces,omitempty"`
	Unicast            bool     `json:"unicast,omitempty"`
}

// Config is the type configuration.
type Config struct {
	Instances        []Instance        `json:"instances"`
	Priorities       map[string]int    `json:"priorities,omitempty"`
	Interfaces       map[string]string `json:"interfaces,omitempty"`
	UnicastAddresses map[string]string `json:"unicast_addresses,omitempty"`
}

// HasUnicast reports whether an instance uses unicast peers.
func (c Config) HasUnicast() bool {
	return slices.ContainsFunc(c.Instances, func(i Instance) bool { return i.Unicast })
}

// ParseConfig decodes and validates a configuration (maxInstances from the
// panel configuration).
func ParseConfig(raw json.RawMessage, maxInstances int) (Config, error) {
	var c Config
	if err := clustertools.DecodeTypeConfig(raw, &c); err != nil {
		return c, err
	}
	if len(c.Instances) == 0 || len(c.Instances) > maxInstances {
		return c, fmt.Errorf("instances: 1 to %d VRRP instances required", maxInstances)
	}
	for i := range c.Instances {
		in := &c.Instances[i]
		if in.VirtualRouterID < 1 || in.VirtualRouterID > 255 || in.AdvertInt < 0 || in.AdvertInt > 255 {
			return c, fmt.Errorf("instance %d: virtual_router_id 1..255, advert_int up to 255", i+1)
		}
		for j, v := range in.VirtualIPAddresses {
			canon, _, err := clustertools.ParseVIP(v)
			if err != nil {
				return c, fmt.Errorf("instance %d: %w", i+1, err)
			}
			in.VirtualIPAddresses[j] = canon
		}
	}
	if len(c.Priorities) > 1024 || len(c.Interfaces) > 1024 || len(c.UnicastAddresses) > 1024 {
		return c, errors.New("too many per member entries")
	}
	for id, p := range c.Priorities {
		if p < 1 || p > 254 {
			return c, fmt.Errorf("priorities[%s] must be 1..254", clustertools.Sanitize(id, 40))
		}
	}
	for id, s := range c.Interfaces {
		if !clustertools.IfaceRe.MatchString(s) {
			return c, fmt.Errorf("interfaces[%s]: invalid interface", clustertools.Sanitize(id, 40))
		}
	}
	for id, a := range c.UnicastAddresses {
		if !clustertools.ValidIP(a) {
			return c, fmt.Errorf("unicast_addresses[%s]: invalid IP address", clustertools.Sanitize(id, 40))
		}
	}
	// Validate a rendering for one hypothetical member (names, families, vrids).
	probe := render(c, []clustertools.Node{{}}, 0, map[string]int{"": 100})
	if err := clustertools.ValidateKeepalived(probe, maxInstances); err != nil {
		return c, err
	}
	return c, nil
}

// Priorities returns the priority per node: configured, else 150 - 10*index
// (at least 1).
func Priorities(c Config, ns []clustertools.Node) map[string]int {
	out := map[string]int{}
	for i, n := range ns {
		p, ok := c.Priorities[n.ServerID.String()]
		if !ok {
			p = max(150-10*i, 1)
		}
		out[n.ServerID.String()] = p
	}
	return out
}

// Render returns the keepalived configuration per member (server id).
func Render(c Config, ns []clustertools.Node) (map[string]*agentv1.KeepalivedConfig, error) {
	prio := Priorities(c, ns)
	out := map[string]*agentv1.KeepalivedConfig{}
	for i, n := range ns {
		if c.HasUnicast() {
			if _, ok := c.UnicastAddresses[n.ServerID.String()]; !ok {
				return nil, fmt.Errorf("unicast_addresses has no address for %s", n.ServerName)
			}
		}
		out[n.ServerID.String()] = render(c, ns, i, prio)
	}
	return out, nil
}

func render(c Config, ns []clustertools.Node, idx int, prio map[string]int) *agentv1.KeepalivedConfig {
	self := ns[idx]
	id := key(self)
	top := ""
	best := -1
	for _, n := range ns {
		k := key(n)
		if prio[k] > best {
			best, top = prio[k], k
		}
	}
	kc := &agentv1.KeepalivedConfig{}
	if clustertools.PveNodeNameRe.MatchString(self.Name) {
		kc.RouterId = self.Name
	}
	for _, in := range c.Instances {
		state := "BACKUP"
		if id == top && !in.Nopreempt {
			state = "MASTER"
		}
		iface := in.Interface
		if v, ok := c.Interfaces[id]; ok {
			iface = v
		}
		vi := &agentv1.VrrpInstance{Name: in.Name, State: state, Interface: iface, VirtualRouterId: uint32(in.VirtualRouterID),
			Priority: uint32(prio[id]), AdvertInt: uint32(max(in.AdvertInt, 1)), Nopreempt: in.Nopreempt,
			VirtualIpaddresses: slices.Clone(in.VirtualIPAddresses), TrackInterfaces: slices.Clone(in.TrackInterfaces)}
		if in.Unicast {
			vi.UnicastSrcIp = c.UnicastAddresses[id]
			for _, n := range ns {
				if n.ServerID != self.ServerID {
					vi.UnicastPeers = append(vi.UnicastPeers, c.UnicastAddresses[n.ServerID.String()])
				}
			}
		}
		kc.Instances = append(kc.Instances, vi)
	}
	return kc
}

// key is the map key of a node ("" for the zero node used to probe a
// configuration in ParseConfig).
func key(n clustertools.Node) string {
	if n.ServerID == uuid.Nil {
		return ""
	}
	return n.ServerID.String()
}

// Provider implements clustertypes.Provider for keepalived.
type Provider struct {
	cfg clustertools.Config
	run clustertools.Runner
}

var (
	_ clustertypes.Provider        = (*Provider)(nil)
	_ clustertypes.ConfigValidator = (*Provider)(nil)
	_ clustertools.Reporter        = (*Provider)(nil)
)

// New returns the provider.
func New(cfg clustertools.Config, agent clustertools.Agent) (*Provider, error) {
	if agent == nil {
		return nil, errors.New("hakeepalived: agent is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Provider{cfg: cfg, run: clustertools.Runner{Agent: agent, Cfg: cfg}}, nil
}

// Type implements clustertypes.Provider.
func (*Provider) Type() string { return Type }

// Capabilities implements clustertypes.Provider.
func (*Provider) Capabilities() clustertypes.Capabilities {
	return clustertypes.Capabilities{Create: true, Join: true, Remove: true, Status: true, SharedMembers: true}
}

// ConfigSchema implements clustertypes.Provider.
func (*Provider) ConfigSchema() []byte { return append([]byte(nil), schema...) }

// ValidateConfig implements clustertypes.ConfigValidator.
func (p *Provider) ValidateConfig(raw json.RawMessage) (json.RawMessage, error) {
	c, err := ParseConfig(raw, p.cfg.Keepalived.MaxInstances)
	if err != nil {
		return nil, err
	}
	return json.Marshal(c)
}

func checkType(t string) error {
	if t != "" && t != Type {
		return fmt.Errorf("cluster type %q does not match provider %s", clustertools.Sanitize(t, 32), Type)
	}
	return nil
}

func (p *Provider) nodes(ms []clustertypes.Member) ([]clustertools.Node, error) {
	return clustertools.ParseNodes(ms, clustertools.NodeOptions{DefaultRole: "vrrp", KnownRoles: []string{"vrrp"}, MaxMembers: p.cfg.MaxMembers})
}

func (p *Provider) state(ctx context.Context, n clustertools.Node) (*agentv1.KeepalivedState, error) {
	res, err := p.run.Status(ctx, n.ServerID, &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_KeepalivedStatus{KeepalivedStatus: &agentv1.KeepalivedStatus{}}})
	if err != nil {
		return nil, err
	}
	if res.GetKeepalivedState() == nil {
		return nil, clustertools.ResultError("KeepalivedState")
	}
	return res.GetKeepalivedState(), nil
}

// Preflight implements clustertypes.Provider: members online with keepalived
// installed; the configuration renders for every member.
func (p *Provider) Preflight(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertypes.PreflightReport, error) {
	var rep clustertypes.PreflightReport
	if err := checkType(spec.Type); err != nil {
		return rep, err
	}
	cfg, err := ParseConfig(spec.Config, p.cfg.Keepalived.MaxInstances)
	if err != nil {
		return rep, err
	}
	ns, err := p.nodes(members)
	if err != nil {
		return rep, err
	}
	if _, err := Render(cfg, ns); err != nil {
		clustertools.Check(&rep, "render", "", false, true, err.Error())
	}
	p.preflightNodes(ctx, &rep, ns)
	return rep, nil
}

func (p *Provider) preflightNodes(ctx context.Context, rep *clustertypes.PreflightReport, ns []clustertools.Node) {
	clustertools.FactsChecks(rep, ns, true)
	sts := make([]*agentv1.KeepalivedState, len(ns))
	errs := make([]error, len(ns))
	clustertools.ForEach(len(ns), p.cfg.Concurrency, func(i int) {
		if ns[i].Facts.Online {
			sts[i], errs[i] = p.state(ctx, ns[i])
		}
	})
	for i, n := range ns {
		if !n.Facts.Online {
			continue
		}
		id := n.ServerID.String()
		if errs[i] != nil {
			clustertools.Check(rep, "keepalived", id, false, true, "keepalived status failed: "+clustertools.Sanitize(errs[i].Error(), 200))
			continue
		}
		clustertools.Check(rep, "keepalived", id, sts[i].GetInstalled(), true, n.ServerName+": keepalived is not installed")
		if sts[i].GetInstalled() && sts[i].GetConfigSha256() != "" && !sts[i].GetManaged() {
			clustertools.Check(rep, "managed", id, false, false, n.ServerName+": the existing keepalived.conf was not written by ZenitDeck and will be replaced (a backup is kept)")
		}
	}
}

func renderEnv(kc *agentv1.KeepalivedConfig, dry, reload bool) *agentv1.ActionEnvelope {
	return clustertools.Envelope(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_KeepalivedRender{
		KeepalivedRender: &agentv1.KeepalivedRender{Config: kc, DryRun: dry, Reload: reload}}})
}

// byPriority returns ns sorted by ascending priority (preferred master last).
func byPriority(ns []clustertools.Node, prio map[string]int) []clustertools.Node {
	out := slices.Clone(ns)
	slices.SortStableFunc(out, func(a, b clustertools.Node) int { return prio[a.ServerID.String()] - prio[b.ServerID.String()] })
	return out
}

// install appends: dry run on all, then per node write + enable + restart.
func (p *Provider) install(b *clustertools.Builder, cfgs map[string]*agentv1.KeepalivedConfig, ns []clustertools.Node, prio map[string]int) {
	t := p.cfg.Keepalived.RenderTimeout.Duration
	b.Next()
	for _, n := range ns {
		b.Add(clustertools.Step{Name: "test keepalived configuration on " + n.ServerName, Kind: clustertools.StepAgent,
			ServerID: n.ServerID.String(), Role: n.Role, Timeout: t, Action: renderEnv(cfgs[n.ServerID.String()], true, false)})
	}
	unit := p.cfg.Keepalived.Unit
	for _, n := range byPriority(ns, prio) {
		id := n.ServerID.String()
		b.Seq(clustertools.Step{Name: fmt.Sprintf("write keepalived configuration on %s (priority %d)", n.ServerName, prio[id]),
			Kind: clustertools.StepAgent, ServerID: id, Role: n.Role, Timeout: t, Action: renderEnv(cfgs[id], false, false)})
		b.Seq(clustertools.Step{Name: "enable " + unit + " on " + n.ServerName, Kind: clustertools.StepAgent, ServerID: id, Role: n.Role,
			Timeout: p.cfg.StatusTimeout.Duration, Action: clustertools.UnitEnvelope(unit, agentv1.UnitOperation_UNIT_OPERATION_ENABLE)})
		b.Seq(clustertools.Step{Name: "restart " + unit + " on " + n.ServerName, Kind: clustertools.StepAgent, ServerID: id, Role: n.Role,
			Timeout: p.cfg.StatusTimeout.Duration, Action: clustertools.UnitEnvelope(unit, agentv1.UnitOperation_UNIT_OPERATION_RESTART)})
	}
}

// reRender appends a reload with the new configuration for running members.
func (p *Provider) reRender(b *clustertools.Builder, cfgs map[string]*agentv1.KeepalivedConfig, ns []clustertools.Node, prio map[string]int) {
	for _, n := range byPriority(ns, prio) {
		id := n.ServerID.String()
		b.Seq(clustertools.Step{Name: "update unicast peers on " + n.ServerName, Kind: clustertools.StepAgent, ServerID: id, Role: n.Role,
			Timeout: p.cfg.Keepalived.RenderTimeout.Duration, Action: renderEnv(cfgs[id], false, true)})
	}
}

func warnSingle(b *clustertools.Builder, n int) {
	if n < 2 {
		b.Warn("a single member has no standby for the virtual IPs")
	}
}

// PlanCreate implements clustertypes.Provider.
func (p *Provider) PlanCreate(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildCreate(ctx, spec, members)
	return convert(pl, err)
}

// BuildCreate returns the neutral create plan.
func (p *Provider) BuildCreate(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertools.Plan, error) {
	rep, err := p.Preflight(ctx, spec, members)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	cfg, _ := ParseConfig(spec.Config, p.cfg.Keepalived.MaxInstances)
	ns, _ := p.nodes(members)
	if len(ns) == 0 {
		return clustertools.Plan{}, errors.New("at least one member is required")
	}
	cfgs, err := Render(cfg, ns)
	if err != nil {
		return clustertools.Plan{}, err
	}
	prio := Priorities(cfg, ns)
	b := clustertools.NewBuilder(Type, "create", fmt.Sprintf("Configure keepalived with %d VRRP instance(s) on %d member(s)", len(cfg.Instances), len(ns)))
	warnSingle(b, len(ns))
	addWarnings(b, rep)
	p.install(b, cfgs, ns, prio)
	b.Memberships(clustertools.StepMembershipAdd, ns).Finalize()
	return b.Plan(), nil
}

func addWarnings(b *clustertools.Builder, rep clustertypes.PreflightReport) {
	for _, c := range rep.Checks {
		if !c.OK && !c.Blocking && c.Message != "" {
			b.Warn("%s", c.Message)
		}
	}
}

func (p *Provider) cluster(c clustertypes.Cluster) (Config, []clustertools.Node, error) {
	if err := checkType(c.Type); err != nil {
		return Config{}, nil, err
	}
	cfg, err := ParseConfig(c.Config, p.cfg.Keepalived.MaxInstances)
	if err != nil {
		return cfg, nil, err
	}
	ns, err := p.nodes(c.Members)
	return cfg, ns, err
}

// PlanJoin implements clustertypes.Provider.
func (p *Provider) PlanJoin(ctx context.Context, c clustertypes.Cluster, add []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildJoin(ctx, c, add)
	return convert(pl, err)
}

// BuildJoin returns the neutral join plan.
func (p *Provider) BuildJoin(ctx context.Context, c clustertypes.Cluster, add []clustertypes.Member) (clustertools.Plan, error) {
	cfg, ns, err := p.cluster(c)
	if err != nil {
		return clustertools.Plan{}, err
	}
	an, err := p.nodes(add)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if len(an) == 0 {
		return clustertools.Plan{}, errors.New("no members to add")
	}
	all, err := p.nodes(append(slices.Clone(c.Members), add...))
	if err != nil {
		return clustertools.Plan{}, err
	}
	cfgs, err := Render(cfg, all)
	if err != nil {
		return clustertools.Plan{}, err
	}
	var rep clustertypes.PreflightReport
	p.preflightNodes(ctx, &rep, an)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	prio := Priorities(cfg, all)
	b := clustertools.NewBuilder(Type, "join", fmt.Sprintf("Add %d member(s) to the keepalived cluster", len(an)))
	addWarnings(b, rep)
	p.install(b, cfgs, an, prio)
	if cfg.HasUnicast() {
		p.reRender(b, cfgs, ns, prio)
	}
	b.Memberships(clustertools.StepMembershipAdd, an).Finalize()
	return b.Plan(), nil
}

// PlanRemove implements clustertypes.Provider (destructive).
func (p *Provider) PlanRemove(ctx context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildRemove(ctx, c, remove)
	return convert(pl, err)
}

// BuildRemove returns the neutral remove plan.
func (p *Provider) BuildRemove(_ context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertools.Plan, error) {
	cfg, ns, err := p.cluster(c)
	if err != nil {
		return clustertools.Plan{}, err
	}
	byID := clustertools.IDMap(ns)
	var rm []clustertools.Node
	for _, m := range remove {
		n, ok := byID[parseID(m.ServerID)]
		if !ok {
			return clustertools.Plan{}, fmt.Errorf("server %s is not a member of the cluster", clustertools.Sanitize(m.ServerID, 40))
		}
		rm = append(rm, n)
	}
	if len(rm) == 0 {
		return clustertools.Plan{}, errors.New("no members to remove")
	}
	remaining := clustertools.Without(ns, rm)
	if len(remaining) == 0 {
		return clustertools.Plan{}, errors.New("cannot remove all members: the virtual IPs would be gone")
	}
	unit := p.cfg.Keepalived.Unit
	b := clustertools.NewBuilder(Type, "remove", fmt.Sprintf("Remove %d member(s) from the keepalived cluster", len(rm))).Destructive()
	b.Warn("a removed member that holds a virtual IP hands it over to the remaining members (short interruption)")
	warnSingle(b, len(remaining))
	for _, n := range rm {
		id := n.ServerID.String()
		b.Seq(clustertools.Step{Name: "stop " + unit + " on " + n.ServerName, Kind: clustertools.StepAgent, ServerID: id, Role: n.Role,
			Timeout: p.cfg.StatusTimeout.Duration, Action: clustertools.UnitEnvelope(unit, agentv1.UnitOperation_UNIT_OPERATION_STOP)})
		b.Add(clustertools.Step{Name: "disable " + unit + " on " + n.ServerName, Kind: clustertools.StepAgent, ServerID: id, Role: n.Role,
			Timeout: p.cfg.StatusTimeout.Duration, Action: clustertools.UnitEnvelope(unit, agentv1.UnitOperation_UNIT_OPERATION_DISABLE)})
	}
	if cfg.HasUnicast() {
		cfgs, err := Render(cfg, remaining)
		if err != nil {
			return clustertools.Plan{}, err
		}
		p.reRender(b, cfgs, remaining, Priorities(cfg, remaining))
	}
	b.Memberships(clustertools.StepMembershipRemove, rm).Finalize()
	return b.Plan(), nil
}

// PlanUpgrade implements clustertypes.Provider.
func (*Provider) PlanUpgrade(context.Context, clustertypes.Cluster, string, clustertypes.RolloutStrategy) (clustertypes.Plan, error) {
	return clustertypes.Plan{}, clustertypes.ErrUnsupported
}

// PlanBackup implements clustertypes.Provider.
func (*Provider) PlanBackup(context.Context, clustertypes.Cluster, clustertypes.BackupTarget) (clustertypes.Plan, error) {
	return clustertypes.Plan{}, clustertypes.ErrUnsupported
}

// PlanRestore implements clustertypes.Provider.
func (*Provider) PlanRestore(context.Context, clustertypes.Cluster, clustertypes.BackupRef) (clustertypes.Plan, error) {
	return clustertypes.Plan{}, clustertypes.ErrUnsupported
}

func convert(pl clustertools.Plan, err error) (clustertypes.Plan, error) {
	if err != nil {
		return clustertypes.Plan{}, err
	}
	return clustertools.ToClusterPlan(pl), nil
}
