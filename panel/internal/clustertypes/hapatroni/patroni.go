// Package hapatroni implements the cluster type "ha-patroni" (PostgreSQL HA
// with Patroni) on the clustertypes.Provider interface (docs/ARCHITECTURE.md
// 8, docs/cluster-plugins.md).
//
// ZenitDeck adopts existing Patroni clusters; it does not bootstrap them.
//
//   - PlanCreate / PlanJoin: adoption; every member answers the local Patroni
//     REST API (GET /cluster) with the same scope and is listed as a Patroni
//     member. Steps: memberships.
//   - PlanRemove: membership only (Patroni keeps running on the server).
//   - Switchover (ClusterPluginService.PatroniSwitchover): planned switchover
//     (healthy leader, optional candidate) or manual failover to a candidate.
//   - Status/Report: GET /cluster through the first answering member; no
//     leader or another scope = critical; paused, members not running or
//     streaming, lag above patroni.max_lag_bytes = degraded.
package hapatroni

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Type is the cluster type name.
const Type = "ha-patroni"

//go:embed schemas/ha-patroni.json
var schema []byte

// Config is the type configuration.
type Config struct {
	Scope       string            `json:"scope,omitempty"`
	RestURL     string            `json:"rest_url,omitempty"`
	MemberNames map[string]string `json:"member_names,omitempty"`
}

// ParseConfig decodes and validates a configuration.
func ParseConfig(raw json.RawMessage) (Config, error) {
	var c Config
	if err := clustertools.DecodeTypeConfig(raw, &c); err != nil {
		return c, err
	}
	switch {
	case c.Scope != "" && !clustertools.PatroniNameRe.MatchString(c.Scope):
		return c, errors.New("invalid scope")
	case !clustertools.ValidRestURL(c.RestURL):
		return c, errors.New("rest_url must be an http(s) URL without credentials, query or fragment")
	case len(c.MemberNames) > 1024:
		return c, errors.New("too many member_names")
	}
	for id, n := range c.MemberNames {
		if !clustertools.PatroniNameRe.MatchString(n) {
			return c, fmt.Errorf("member_names[%s]: invalid member name", clustertools.Sanitize(id, 40))
		}
	}
	return c, nil
}

// Provider implements clustertypes.Provider for Patroni.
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
		return nil, errors.New("hapatroni: agent is required")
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
func (*Provider) ValidateConfig(raw json.RawMessage) (json.RawMessage, error) {
	c, err := ParseConfig(raw)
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

func (p *Provider) nodes(cfg Config, ms []clustertypes.Member) ([]clustertools.Node, error) {
	return clustertools.ParseNodes(ms, clustertools.NodeOptions{Names: cfg.MemberNames, NameRe: clustertools.PatroniNameRe,
		DefaultRole: "postgres", KnownRoles: []string{"postgres"}, MaxMembers: p.cfg.MaxMembers})
}

func (p *Provider) cluster(c clustertypes.Cluster) (Config, []clustertools.Node, error) {
	if err := checkType(c.Type); err != nil {
		return Config{}, nil, err
	}
	cfg, err := ParseConfig(c.Config)
	if err != nil {
		return cfg, nil, err
	}
	ns, err := p.nodes(cfg, c.Members)
	return cfg, ns, err
}

func (p *Provider) state(cfg Config) func(ctx context.Context, n clustertools.Node) (*agentv1.PatroniClusterState, error) {
	return func(ctx context.Context, n clustertools.Node) (*agentv1.PatroniClusterState, error) {
		res, err := p.run.Status(ctx, n.ServerID, &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniStatus{
			PatroniStatus: &agentv1.PatroniStatus{RestUrl: cfg.RestURL}}})
		if err != nil {
			return nil, err
		}
		if res.GetPatroniClusterState() == nil {
			return nil, clustertools.ResultError("PatroniClusterState")
		}
		return res.GetPatroniClusterState(), nil
	}
}

// Preflight implements clustertypes.Provider.
func (p *Provider) Preflight(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertypes.PreflightReport, error) {
	var rep clustertypes.PreflightReport
	if err := checkType(spec.Type); err != nil {
		return rep, err
	}
	cfg, err := ParseConfig(spec.Config)
	if err != nil {
		return rep, err
	}
	ns, err := p.nodes(cfg, members)
	if err != nil {
		return rep, err
	}
	p.preflight(ctx, &rep, cfg, ns)
	return rep, nil
}

// preflight returns the scope found.
func (p *Provider) preflight(ctx context.Context, rep *clustertypes.PreflightReport, cfg Config, ns []clustertools.Node) string {
	clustertools.FactsChecks(rep, ns, true)
	sts := make([]*agentv1.PatroniClusterState, len(ns))
	errs := make([]error, len(ns))
	get := p.state(cfg)
	clustertools.ForEach(len(ns), p.cfg.Concurrency, func(i int) {
		if ns[i].Facts.Online {
			sts[i], errs[i] = get(ctx, ns[i])
		}
	})
	scope := cfg.Scope
	for i, n := range ns {
		if !n.Facts.Online {
			continue
		}
		id := n.ServerID.String()
		if errs[i] != nil {
			clustertools.Check(rep, "patroni_api", id, false, true, "Patroni REST API not reachable: "+clustertools.Sanitize(errs[i].Error(), 200))
			continue
		}
		got := sts[i].GetScope()
		if scope == "" {
			scope = got
		}
		clustertools.Check(rep, "scope", id, got == scope, true, fmt.Sprintf("%s belongs to scope %q, expected %q", n.ServerName,
			clustertools.Sanitize(got, 64), scope))
		listed := slices.ContainsFunc(sts[i].GetMembers(), func(m *agentv1.PatroniMember) bool { return strings.EqualFold(m.GetName(), n.Name) })
		clustertools.Check(rep, "member_name", id, listed, false, fmt.Sprintf("%q is not a Patroni member name; set member_names", n.Name))
	}
	return scope
}

func addWarnings(b *clustertools.Builder, rep clustertypes.PreflightReport) {
	for _, c := range rep.Checks {
		if !c.OK && !c.Blocking && c.Message != "" {
			b.Warn("%s", c.Message)
		}
	}
}

// PlanCreate implements clustertypes.Provider (adoption).
func (p *Provider) PlanCreate(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildCreate(ctx, spec, members)
	return convert(pl, err)
}

// BuildCreate returns the neutral adoption plan.
func (p *Provider) BuildCreate(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertools.Plan, error) {
	if err := checkType(spec.Type); err != nil {
		return clustertools.Plan{}, err
	}
	cfg, err := ParseConfig(spec.Config)
	if err != nil {
		return clustertools.Plan{}, err
	}
	ns, err := p.nodes(cfg, members)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if len(ns) == 0 {
		return clustertools.Plan{}, errors.New("at least one member is required")
	}
	var rep clustertypes.PreflightReport
	scope := p.preflight(ctx, &rep, cfg, ns)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	b := clustertools.NewBuilder(Type, "create", fmt.Sprintf("Adopt Patroni cluster %s with %d member(s)", scope, len(ns)))
	b.Warn("ZenitDeck does not install or bootstrap Patroni")
	if cfg.Scope == "" {
		b.Warn("set scope %q in the configuration to pin the cluster", scope)
	}
	addWarnings(b, rep)
	b.Memberships(clustertools.StepMembershipAdd, ns).Finalize()
	return b.Plan(), nil
}

// PlanJoin implements clustertypes.Provider (adoption of further members).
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
	an, err := p.nodes(cfg, add)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if len(an) == 0 {
		return clustertools.Plan{}, errors.New("no members to add")
	}
	if _, err := p.nodes(cfg, append(slices.Clone(c.Members), add...)); err != nil {
		return clustertools.Plan{}, err
	}
	if cfg.Scope == "" {
		st, _, _, err := clustertools.FirstAnswer(ctx, p.run.Agent, ns, p.state(cfg))
		if err != nil {
			return clustertools.Plan{}, errors.New("cannot read the scope from the existing members")
		}
		cfg.Scope = st.GetScope()
	}
	var rep clustertypes.PreflightReport
	p.preflight(ctx, &rep, cfg, an)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	b := clustertools.NewBuilder(Type, "join", fmt.Sprintf("Adopt %d further member(s) of Patroni cluster %s", len(an), cfg.Scope))
	addWarnings(b, rep)
	b.Memberships(clustertools.StepMembershipAdd, an).Finalize()
	return b.Plan(), nil
}

// PlanRemove implements clustertypes.Provider (membership only).
func (p *Provider) PlanRemove(ctx context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildRemove(ctx, c, remove)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	return clustertools.ToClusterPlan(pl), nil
}

// BuildRemove returns the neutral remove plan (membership only).
func (p *Provider) BuildRemove(_ context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertools.Plan, error) {
	_, ns, err := p.cluster(c)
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
	b := clustertools.NewBuilder(Type, "remove", fmt.Sprintf("Stop managing %d Patroni member(s)", len(rm)))
	b.Warn("Patroni keeps running on the removed servers; remove them from the Patroni cluster with patronictl if intended")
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

// SwitchoverResult is the outcome of Switchover.
type SwitchoverResult struct {
	Leader    string
	Candidate string
	ServerID  string
	Output    string
}

func healthyState(s string) bool { return s == "running" || s == "streaming" }

// Switchover runs a planned switchover (failover = false: needs a leader;
// candidate optional) or a manual failover to candidate (failover = true).
// The caller checks the confirmation; the agent validates again.
func (p *Provider) Switchover(ctx context.Context, c clustertypes.Cluster, candidate string, failover bool, meta clustertools.RunMeta) (SwitchoverResult, error) {
	cfg, ns, err := p.cluster(c)
	if err != nil {
		return SwitchoverResult{}, err
	}
	if candidate != "" && !clustertools.PatroniNameRe.MatchString(candidate) {
		return SwitchoverResult{}, fmt.Errorf("%w: invalid candidate", clustertools.ErrInvalid)
	}
	if failover && candidate == "" {
		return SwitchoverResult{}, fmt.Errorf("%w: a failover needs a candidate", clustertools.ErrInvalid)
	}
	st, src, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, ns, p.state(cfg))
	if err != nil {
		return SwitchoverResult{}, fmt.Errorf("%w: cannot read the Patroni cluster (%s)", clustertools.ErrPrecondition, strings.Join(errs, "; "))
	}
	res := SwitchoverResult{Leader: clustertools.Sanitize(st.GetLeader(), 128), Candidate: candidate, ServerID: src.ServerID.String()}
	if candidate != "" {
		i := slices.IndexFunc(st.GetMembers(), func(m *agentv1.PatroniMember) bool { return m.GetName() == candidate })
		switch {
		case i < 0:
			return res, fmt.Errorf("%w: %s is not a Patroni member", clustertools.ErrNotFound, candidate)
		case candidate == st.GetLeader():
			return res, fmt.Errorf("%w: %s is already the leader", clustertools.ErrPrecondition, candidate)
		case !healthyState(st.GetMembers()[i].GetState()):
			return res, fmt.Errorf("%w: %s is %s", clustertools.ErrPrecondition, candidate, clustertools.Sanitize(st.GetMembers()[i].GetState(), 32))
		}
	}
	if st.GetPaused() {
		return res, fmt.Errorf("%w: the cluster is paused (maintenance mode); resume it first", clustertools.ErrPrecondition)
	}
	var a *agentv1.ClusterToolAction
	if failover {
		a = &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniFailover{PatroniFailover: &agentv1.PatroniFailover{
			RestUrl: cfg.RestURL, Candidate: candidate}}}
	} else {
		if st.GetLeader() == "" {
			return res, fmt.Errorf("%w: the cluster has no leader; use a failover", clustertools.ErrPrecondition)
		}
		if candidate == "" && !slices.ContainsFunc(st.GetMembers(), func(m *agentv1.PatroniMember) bool {
			return m.GetName() != st.GetLeader() && healthyState(m.GetState())
		}) {
			return res, fmt.Errorf("%w: no healthy replica to switch over to", clustertools.ErrPrecondition)
		}
		a = &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniSwitchover{PatroniSwitchover: &agentv1.PatroniSwitchover{
			RestUrl: cfg.RestURL, Leader: st.GetLeader(), Candidate: candidate}}}
	}
	r, err := p.run.Tool(ctx, src.ServerID, a, p.cfg.ActionTimeout, meta)
	if err != nil {
		return res, err
	}
	res.Output = clustertools.Sanitize(r.GetClusterToolCommand().GetOutput(), 2000)
	return res, nil
}
