// Package haredis implements the cluster type "ha-redis-sentinel" on the
// clustertypes.Provider interface (docs/ARCHITECTURE.md 8,
// docs/cluster-plugins.md).
//
// ZenitDeck adopts existing Sentinel deployments:
//
//   - PlanCreate / PlanJoin: adoption; every member with role sentinel
//     answers "SENTINEL MASTERS" and monitors the configured masters.
//   - PlanRemove: membership only.
//   - Failover (ClusterPluginService.RedisFailover): "SENTINEL FAILOVER".
//   - Status/Report: SENTINEL MASTERS on every sentinel member. A configured
//     master that is missing or objectively down (o_down) = critical;
//     s_down, CKQUORUM failing, no replica, unreachable sentinels, fewer than
//     redis.min_sentinels reachable or sentinels disagreeing about the
//     master address = degraded.
package haredis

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
const Type = "ha-redis-sentinel"

// Roles.
const (
	RoleSentinel = "sentinel"
	RoleRedis    = "redis"
)

//go:embed schemas/ha-redis-sentinel.json
var schema []byte

// Config is the type configuration.
type Config struct {
	Masters []string `json:"masters,omitempty"`
}

// ParseConfig decodes and validates a configuration.
func ParseConfig(raw json.RawMessage) (Config, error) {
	var c Config
	if err := clustertools.DecodeTypeConfig(raw, &c); err != nil {
		return c, err
	}
	if len(c.Masters) > 64 {
		return c, errors.New("at most 64 masters")
	}
	for i, m := range c.Masters {
		if !clustertools.SentinelMasterRe.MatchString(m) || slices.Contains(c.Masters[:i], m) {
			return c, fmt.Errorf("masters: invalid or duplicate name %q", clustertools.Sanitize(m, 64))
		}
	}
	return c, nil
}

// Provider implements clustertypes.Provider for Redis Sentinel.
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
		return nil, errors.New("haredis: agent is required")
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

func (p *Provider) nodes(ms []clustertypes.Member) ([]clustertools.Node, error) {
	return clustertools.ParseNodes(ms, clustertools.NodeOptions{DefaultRole: RoleSentinel, KnownRoles: []string{RoleSentinel, RoleRedis},
		MaxMembers: p.cfg.MaxMembers})
}

func sentinels(ns []clustertools.Node) []clustertools.Node {
	var out []clustertools.Node
	for _, n := range ns {
		if n.HasRole(RoleSentinel) {
			out = append(out, n)
		}
	}
	return out
}

func (p *Provider) cluster(c clustertypes.Cluster) (Config, []clustertools.Node, error) {
	if err := checkType(c.Type); err != nil {
		return Config{}, nil, err
	}
	cfg, err := ParseConfig(c.Config)
	if err != nil {
		return cfg, nil, err
	}
	ns, err := p.nodes(c.Members)
	return cfg, ns, err
}

func (p *Provider) state(ctx context.Context, n clustertools.Node) (*agentv1.RedisSentinelState, error) {
	res, err := p.run.Status(ctx, n.ServerID, &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelStatus{
		RedisSentinelStatus: &agentv1.RedisSentinelStatus{}}})
	if err != nil {
		return nil, err
	}
	if res.GetRedisSentinelState() == nil {
		return nil, clustertools.ResultError("RedisSentinelState")
	}
	return res.GetRedisSentinelState(), nil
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
	ns, err := p.nodes(members)
	if err != nil {
		return rep, err
	}
	p.preflight(ctx, &rep, cfg, ns)
	return rep, nil
}

func (p *Provider) preflight(ctx context.Context, rep *clustertypes.PreflightReport, cfg Config, ns []clustertools.Node) {
	clustertools.FactsChecks(rep, ns, true)
	sn := sentinels(ns)
	sts := make([]*agentv1.RedisSentinelState, len(sn))
	errs := make([]error, len(sn))
	clustertools.ForEach(len(sn), p.cfg.Concurrency, func(i int) {
		if sn[i].Facts.Online {
			sts[i], errs[i] = p.state(ctx, sn[i])
		}
	})
	for i, n := range sn {
		if !n.Facts.Online {
			continue
		}
		id := n.ServerID.String()
		if errs[i] != nil {
			clustertools.Check(rep, "sentinel", id, false, true, "Sentinel not reachable: "+clustertools.Sanitize(errs[i].Error(), 200))
			continue
		}
		for _, m := range cfg.Masters {
			ok := slices.ContainsFunc(sts[i].GetMasters(), func(x *agentv1.RedisSentinelMaster) bool { return x.GetName() == m })
			clustertools.Check(rep, "master", id, ok, true, fmt.Sprintf("%s does not monitor master %q", n.ServerName, m))
		}
		if len(sts[i].GetMasters()) == 0 {
			clustertools.Check(rep, "master", id, false, false, n.ServerName+" monitors no master")
		}
	}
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
	rep, err := p.Preflight(ctx, spec, members)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	ns, _ := p.nodes(members)
	sn := sentinels(ns)
	if len(sn) == 0 {
		return clustertools.Plan{}, errors.New("at least one member with role sentinel is required")
	}
	b := clustertools.NewBuilder(Type, "create", fmt.Sprintf("Adopt Redis Sentinel deployment with %d sentinel(s) and %d member(s)", len(sn), len(ns)))
	b.Warn("ZenitDeck does not install Redis or Sentinel")
	if len(sn) < p.cfg.Redis.MinSentinels {
		b.Warn("%d sentinel(s): at least %d are recommended for a reliable quorum", len(sn), p.cfg.Redis.MinSentinels)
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
	cfg, _, err := p.cluster(c)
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
	if _, err := p.nodes(append(slices.Clone(c.Members), add...)); err != nil {
		return clustertools.Plan{}, err
	}
	var rep clustertypes.PreflightReport
	p.preflight(ctx, &rep, cfg, an)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	b := clustertools.NewBuilder(Type, "join", fmt.Sprintf("Adopt %d further member(s) of the Redis Sentinel deployment", len(an)))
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
	b := clustertools.NewBuilder(Type, "remove", fmt.Sprintf("Stop managing %d member(s) of the Redis Sentinel deployment", len(rm)))
	b.Warn("Redis and Sentinel keep running on the removed servers; other sentinels still count them until SENTINEL RESET")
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

// FailoverResult is the outcome of Failover.
type FailoverResult struct {
	Master   string
	ServerID string
	Output   string
}

// Failover forces a Sentinel failover of master on the first answering
// sentinel. The caller checks the confirmation.
func (p *Provider) Failover(ctx context.Context, c clustertypes.Cluster, master string, meta clustertools.RunMeta) (FailoverResult, error) {
	_, ns, err := p.cluster(c)
	if err != nil {
		return FailoverResult{}, err
	}
	if !clustertools.SentinelMasterRe.MatchString(master) {
		return FailoverResult{}, fmt.Errorf("%w: invalid master name", clustertools.ErrInvalid)
	}
	st, src, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, sentinels(ns), p.state)
	if err != nil {
		return FailoverResult{}, fmt.Errorf("%w: no sentinel answered (%s)", clustertools.ErrPrecondition, strings.Join(errs, "; "))
	}
	res := FailoverResult{Master: master, ServerID: src.ServerID.String()}
	i := slices.IndexFunc(st.GetMasters(), func(m *agentv1.RedisSentinelMaster) bool { return m.GetName() == master })
	if i < 0 {
		return res, fmt.Errorf("%w: master %s is not monitored", clustertools.ErrNotFound, master)
	}
	if st.GetMasters()[i].GetNumReplicas() == 0 {
		return res, fmt.Errorf("%w: master %s has no replica to promote", clustertools.ErrPrecondition, master)
	}
	r, err := p.run.Tool(ctx, src.ServerID, &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelFailover{
		RedisSentinelFailover: &agentv1.RedisSentinelFailover{MasterName: master}}}, p.cfg.ActionTimeout, meta)
	if err != nil {
		return res, err
	}
	res.Output = clustertools.Sanitize(r.GetClusterToolCommand().GetOutput(), 2000)
	return res, nil
}
