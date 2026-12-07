// Package ceph implements the cluster type "ceph" on the
// clustertypes.Provider interface (docs/ARCHITECTURE.md 8,
// docs/cluster-plugins.md).
//
// ZenitDeck does not deploy Ceph (cephadm/pveceph do); it adopts an existing
// cluster:
//
//   - PlanCreate / PlanJoin: adoption. Members with role mon or admin must
//     answer "ceph status" with the same fsid (and the configured fsid);
//     OSD hosts must appear as CRUSH hosts (warning). Steps: memberships.
//   - PlanRemove (destructive): removes the OSDs of the removed hosts
//     safely: mark out -> poll "ceph osd safe-to-destroy" until the rebalance
//     is done -> stop the daemon and purge on the OSD host -> memberships.
//   - OsdOut / OsdIn / OsdPurge are the single OSD operations of
//     ClusterPluginService.CephOsdAction. Purge needs the OSD out and
//     safe-to-destroy (checked here and again by the agent).
//   - Status/Report: "ceph status" and "ceph osd tree" on the first answering
//     admin member. HEALTH_ERR = critical; HEALTH_WARN, missing mgr, monitors
//     out of quorum, OSDs down = degraded.
package ceph

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Type is the cluster type name.
const Type = "ceph"

// Roles.
const (
	RoleMon   = "mon"
	RoleMgr   = "mgr"
	RoleOSD   = "osd"
	RoleMDS   = "mds"
	RoleAdmin = "admin"
)

// KnownRoles are the member roles.
var KnownRoles = []string{RoleMon, RoleMgr, RoleOSD, RoleMDS, RoleAdmin}

//go:embed schemas/ceph.json
var schema []byte

var (
	fsidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hostRe = clustertools.PveNodeNameRe
)

// Config is the type configuration.
type Config struct {
	FSID      string            `json:"fsid,omitempty"`
	HostNames map[string]string `json:"host_names,omitempty"`
}

// ParseConfig decodes and validates a configuration.
func ParseConfig(raw json.RawMessage) (Config, error) {
	var c Config
	if err := clustertools.DecodeTypeConfig(raw, &c); err != nil {
		return c, err
	}
	c.FSID = strings.ToLower(c.FSID)
	if c.FSID != "" && !fsidRe.MatchString(c.FSID) {
		return c, errors.New("fsid must be a UUID")
	}
	if len(c.HostNames) > 1024 {
		return c, errors.New("too many host_names")
	}
	for id, h := range c.HostNames {
		if !hostRe.MatchString(h) {
			return c, fmt.Errorf("host_names[%s]: invalid host name", clustertools.Sanitize(id, 40))
		}
	}
	return c, nil
}

// Provider implements clustertypes.Provider for Ceph.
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
		return nil, errors.New("ceph: agent is required")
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

func (p *Provider) nodes(cfg Config, ms []clustertypes.Member) ([]clustertools.Node, error) {
	return clustertools.ParseNodes(ms, clustertools.NodeOptions{Names: cfg.HostNames, NameRe: hostRe, KnownRoles: KnownRoles,
		DefaultRole: RoleOSD, MaxMembers: p.cfg.MaxMembers})
}

// isAdmin: members that hold the admin keyring (mon or admin role).
func isAdmin(n clustertools.Node) bool { return n.HasRole(RoleMon) || n.HasRole(RoleAdmin) }

// adminFirst orders admin members first (they answer cluster queries).
func adminFirst(ns []clustertools.Node) []clustertools.Node {
	out := slices.Clone(ns)
	slices.SortStableFunc(out, func(a, b clustertools.Node) int {
		switch {
		case isAdmin(a) && !isAdmin(b):
			return -1
		case !isAdmin(a) && isAdmin(b):
			return 1
		}
		return 0
	})
	return out
}

func checkType(t string) error {
	if t != "" && t != Type {
		return fmt.Errorf("cluster type %q does not match provider %s", clustertools.Sanitize(t, 32), Type)
	}
	return nil
}

func act(a *agentv1.ClusterToolAction) *agentv1.ActionEnvelope { return clustertools.Envelope(a) }

func statusAction() *agentv1.ClusterToolAction {
	return &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephStatus{CephStatus: &agentv1.CephStatus{}}}
}

func (p *Provider) cephStatus(ctx context.Context, n clustertools.Node) (*agentv1.CephClusterStatus, error) {
	res, err := p.run.Status(ctx, n.ServerID, statusAction())
	if err != nil {
		return nil, err
	}
	if res.GetCephClusterStatus() == nil {
		return nil, clustertools.ResultError("CephClusterStatus")
	}
	return res.GetCephClusterStatus(), nil
}

func (p *Provider) osdTree(ctx context.Context, n clustertools.Node) (*agentv1.CephOsdTree, error) {
	res, err := p.run.Status(ctx, n.ServerID, &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdList{CephOsdList: &agentv1.CephOsdList{}}})
	if err != nil {
		return nil, err
	}
	if res.GetCephOsdTree() == nil {
		return nil, clustertools.ResultError("CephOsdTree")
	}
	return res.GetCephOsdTree(), nil
}

// Preflight implements clustertypes.Provider: admin members answer "ceph
// status" with one fsid; OSD members are CRUSH hosts.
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
	p.preflight(ctx, &rep, cfg, ns, nil)
	return rep, nil
}

// preflight checks ns; ctxNodes are further nodes (existing members) used to
// read the OSD tree.
func (p *Provider) preflight(ctx context.Context, rep *clustertypes.PreflightReport, cfg Config, ns, ctxNodes []clustertools.Node) string {
	clustertools.FactsChecks(rep, ns, false)
	sts := make([]*agentv1.CephClusterStatus, len(ns))
	errs := make([]error, len(ns))
	clustertools.ForEach(len(ns), p.cfg.Concurrency, func(i int) {
		if isAdmin(ns[i]) {
			sts[i], errs[i] = p.cephStatus(ctx, ns[i])
		}
	})
	fsid := cfg.FSID
	admins := 0
	for i, n := range ns {
		if !isAdmin(n) {
			continue
		}
		admins++
		id := n.ServerID.String()
		if errs[i] != nil {
			clustertools.Check(rep, "ceph_status", id, false, true, "ceph status failed: "+clustertools.Sanitize(errs[i].Error(), 200))
			continue
		}
		got := strings.ToLower(sts[i].GetFsid())
		if fsid == "" {
			fsid = got
		}
		clustertools.Check(rep, "fsid", id, got == fsid, true, fmt.Sprintf("%s belongs to cluster %s, expected %s", n.ServerName,
			clustertools.Sanitize(got, 40), fsid))
	}
	if admins == 0 && len(ctxNodes) == 0 {
		clustertools.Check(rep, "admin_member", "", false, true, "at least one member needs role mon or admin (client.admin keyring)")
	}
	// CRUSH hosts of OSD members.
	var osdNodes []clustertools.Node
	for _, n := range ns {
		if n.HasRole(RoleOSD) {
			osdNodes = append(osdNodes, n)
		}
	}
	if len(osdNodes) > 0 {
		tree, _, _, err := clustertools.FirstAnswer(ctx, p.run.Agent, adminFirst(append(slices.Clone(ns), ctxNodes...)), p.osdTree)
		if err != nil {
			clustertools.Check(rep, "osd_tree", "", false, false, "cannot read the OSD tree to verify the OSD hosts")
		} else {
			hosts := map[string]bool{}
			for _, o := range tree.GetOsds() {
				hosts[strings.ToLower(o.GetHost())] = true
			}
			for _, n := range osdNodes {
				clustertools.Check(rep, "crush_host", n.ServerID.String(), hosts[strings.ToLower(n.Name)], false,
					fmt.Sprintf("no OSD with CRUSH host %q; set host_names if the host name differs", n.Name))
			}
		}
	}
	return fsid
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
	fsid := p.preflight(ctx, &rep, cfg, ns, nil)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	b := clustertools.NewBuilder(Type, "create", fmt.Sprintf("Adopt Ceph cluster %s with %d member(s)", fsid, len(ns)))
	b.Warn("ZenitDeck does not install Ceph; deploy and extend it with cephadm or pveceph")
	if cfg.FSID == "" {
		b.Warn("set fsid %s in the configuration to pin the cluster", fsid)
	}
	addWarnings(b, rep)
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
	cfg, err := ParseConfig(c.Config)
	if err != nil {
		return cfg, nil, err
	}
	ns, err := p.nodes(cfg, c.Members)
	return cfg, ns, err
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
	if cfg.FSID == "" {
		// Pin the fsid of the existing members.
		st, _, _, err := clustertools.FirstAnswer(ctx, p.run.Agent, adminFirst(ns), p.cephStatus)
		if err != nil {
			return clustertools.Plan{}, errors.New("cannot read the cluster fsid from the existing members")
		}
		cfg.FSID = strings.ToLower(st.GetFsid())
	}
	var rep clustertypes.PreflightReport
	p.preflight(ctx, &rep, cfg, an, ns)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	b := clustertools.NewBuilder(Type, "join", fmt.Sprintf("Adopt %d further member(s) of Ceph cluster %s", len(an), cfg.FSID))
	addWarnings(b, rep)
	b.Memberships(clustertools.StepMembershipAdd, an).Finalize()
	return b.Plan(), nil
}

// PlanRemove implements clustertypes.Provider (destructive).
func (p *Provider) PlanRemove(ctx context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildRemove(ctx, c, remove)
	return convert(pl, err)
}

// BuildRemove returns the neutral remove plan: the OSDs of the removed hosts
// are marked out, drained (safe-to-destroy), stopped and purged.
func (p *Provider) BuildRemove(ctx context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertools.Plan, error) {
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
	remaining := clustertools.Without(ns, rm)
	if len(remaining) == 0 {
		return clustertools.Plan{}, errors.New("cannot remove all members of a Ceph cluster")
	}
	exec := adminFirst(remaining)
	tree, src, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, exec, p.osdTree)
	if err != nil {
		return clustertools.Plan{}, fmt.Errorf("cannot read the OSD tree from the remaining members (%s)", strings.Join(errs, "; "))
	}
	if !isAdmin(src) {
		return clustertools.Plan{}, errors.New("no remaining member with role mon or admin answered")
	}
	hosts := map[string]clustertools.Node{}
	for _, n := range rm {
		hosts[strings.ToLower(n.Name)] = n
	}
	var osds []*agentv1.CephOsd
	remainingUpIn := 0
	for _, o := range tree.GetOsds() {
		if _, ok := hosts[strings.ToLower(o.GetHost())]; ok {
			osds = append(osds, o)
		} else if o.GetStatus() == "up" && o.GetIn() {
			remainingUpIn++
		}
	}
	slices.SortFunc(osds, func(a, b *agentv1.CephOsd) int { return int(a.GetId()) - int(b.GetId()) })
	b := clustertools.NewBuilder(Type, "remove", fmt.Sprintf("Remove %d host(s) with %d OSD(s) from the Ceph cluster", len(rm), len(osds))).Destructive()
	if len(osds) > 0 && remainingUpIn == 0 {
		return clustertools.Plan{}, errors.New("no OSD would remain up and in; the data would be lost")
	}
	if len(osds) > 0 && remainingUpIn < 3 {
		b.Warn("only %d OSD(s) remain up and in; pools with size 3 cannot recover", remainingUpIn)
	}
	for _, n := range rm {
		for _, r := range []string{RoleMon, RoleMgr, RoleMDS} {
			if n.HasRole(r) {
				b.Warn("%s runs a %s daemon: remove it with cephadm/pveceph first, ZenitDeck does not change %s daemons", n.Name, r, r)
			}
		}
	}
	if len(osds) == 0 {
		b.Warn("the removed hosts have no OSDs; only the memberships are removed")
	}
	if len(osds) > 0 {
		b.Next()
		for _, o := range osds {
			b.Add(clustertools.Step{Name: fmt.Sprintf("mark %s out", osdName(o.GetId())), Kind: clustertools.StepAgent,
				ServerID: src.ServerID.String(), Role: RoleOSD, Timeout: p.cfg.StatusTimeout.Duration,
				Action: act(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdOut{CephOsdOut: &agentv1.CephOsdOut{Id: o.GetId()}}})})
		}
		b.Next()
		for _, o := range osds {
			b.Add(clustertools.Step{Name: fmt.Sprintf("wait until %s is safe to destroy (rebalance)", osdName(o.GetId())),
				Kind: clustertools.StepPoll, ServerID: src.ServerID.String(), Role: RoleOSD,
				Timeout: p.cfg.Ceph.SafeToDestroyTimeout.Duration, Poll: p.cfg.Ceph.SafeToDestroyPoll.Duration, Until: clustertools.UntilCephSafeToDestroy,
				Action: act(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdSafeToDestroy{
					CephOsdSafeToDestroy: &agentv1.CephOsdSafeToDestroy{Id: o.GetId()}}})})
		}
		b.Next()
		for _, o := range osds {
			h := hosts[strings.ToLower(o.GetHost())]
			b.Add(clustertools.Step{Name: fmt.Sprintf("stop and purge %s on %s", osdName(o.GetId()), h.Name), Kind: clustertools.StepAgent,
				ServerID: h.ServerID.String(), Role: RoleOSD, Timeout: p.cfg.Ceph.PurgeTimeout.Duration,
				Action: act(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{
					Id: o.GetId(), Confirm: osdName(o.GetId()), StopDaemon: true}}})})
		}
	}
	b.Memberships(clustertools.StepMembershipRemove, rm).Finalize()
	return b.Plan(), nil
}

func osdName(id uint32) string { return fmt.Sprintf("osd.%d", id) }

// PlanUpgrade implements clustertypes.Provider (use cephadm orch upgrade).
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
