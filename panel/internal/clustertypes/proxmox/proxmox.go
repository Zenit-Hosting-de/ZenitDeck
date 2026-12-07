// Package proxmox implements the cluster type "proxmox" (Proxmox VE, pvecm)
// on the clustertypes.Provider interface (docs/ARCHITECTURE.md 8,
// docs/cluster-plugins.md).
//
//   - PlanCreate: "pvecm create" on the first member, then "pvecm add" on the
//     further members one by one (corosync membership changes are serialized,
//     with a settle pause between joins), then wait until the cluster is
//     quorate, memberships.
//   - PlanJoin: the cluster must be quorate (live status); joins one by one.
//   - PlanRemove (destructive, quorum aware): a live status must show that the
//     remaining online nodes keep quorum with the reduced expected votes;
//     "pvecm delnode" runs on a remaining node. The removed nodes must be shut
//     down first (the agent refuses online nodes).
//   - Preflight: facts (online, Debian/Proxmox OS) and a live PveStatus on
//     every member (tools available, not yet clustered).
//   - Status/Report: PveStatus on the first answering member; not quorate =
//     critical, offline nodes or no failure tolerance = degraded.
//
// Join secrets: join_mode "ssh" (default) uses existing root SSH key trust;
// join_mode "password" marks the join steps with the runtime secret
// clustertools.RuntimePveRootPassword, filled by the executor from operator
// input and never stored.
package proxmox

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Type is the cluster type name.
const Type = "proxmox"

//go:embed schemas/proxmox.json
var schema []byte

// Join modes.
const (
	JoinSSH      = "ssh"
	JoinPassword = "password"
)

// Config is the type configuration (LogicalCluster.config_json).
type Config struct {
	ClusterName     string            `json:"cluster_name,omitempty"`
	JoinMode        string            `json:"join_mode,omitempty"`
	PeerAddress     string            `json:"peer_address,omitempty"`
	PeerFingerprint string            `json:"peer_fingerprint,omitempty"`
	NodeNames       map[string]string `json:"node_names,omitempty"`
	Link0Addresses  map[string]string `json:"link0_addresses,omitempty"`
}

// ParseConfig decodes and validates a configuration.
func ParseConfig(raw json.RawMessage) (Config, error) {
	var c Config
	if err := clustertools.DecodeTypeConfig(raw, &c); err != nil {
		return c, err
	}
	if c.JoinMode == "" {
		c.JoinMode = JoinSSH
	}
	switch {
	case c.ClusterName != "" && !clustertools.PveClusterNameRe.MatchString(c.ClusterName):
		return c, errors.New("cluster_name: letters, digits and '-', at most 15 characters")
	case c.JoinMode != JoinSSH && c.JoinMode != JoinPassword:
		return c, errors.New("join_mode must be ssh or password")
	case c.PeerAddress != "" && !clustertools.ValidHost(c.PeerAddress):
		return c, errors.New("peer_address must be an IP address or DNS name")
	case c.JoinMode == JoinPassword && c.PeerFingerprint == "":
		return c, errors.New("join_mode password needs peer_fingerprint (SHA-256 of the peer's pve-ssl certificate)")
	case len(c.NodeNames) > 1024 || len(c.Link0Addresses) > 1024:
		return c, errors.New("too many node_names / link0_addresses entries")
	}
	if c.PeerFingerprint != "" {
		c.PeerFingerprint = strings.ToUpper(c.PeerFingerprint)
		probe := &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{
			PeerAddress: "peer", Fingerprint: c.PeerFingerprint}}}
		if clustertools.ValidateAction(probe, clustertools.DefaultConfig()) != nil {
			return c, errors.New("peer_fingerprint must be 32 colon separated hex bytes")
		}
	}
	for id, n := range c.NodeNames {
		if !clustertools.PveNodeNameRe.MatchString(n) {
			return c, fmt.Errorf("node_names[%s]: invalid node name", truncate(id, 40))
		}
	}
	for id, a := range c.Link0Addresses {
		if !clustertools.ValidIP(a) {
			return c, fmt.Errorf("link0_addresses[%s]: invalid IP address", truncate(id, 40))
		}
	}
	return c, nil
}

// Provider implements clustertypes.Provider for Proxmox VE.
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
		return nil, errors.New("proxmox: agent is required")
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
	return clustertools.ParseNodes(ms, clustertools.NodeOptions{Names: cfg.NodeNames, NameRe: clustertools.PveNodeNameRe,
		DefaultRole: "node", KnownRoles: []string{"node"}, MaxMembers: p.cfg.MaxMembers})
}

func checkType(t string) error {
	if t != "" && t != Type {
		return fmt.Errorf("cluster type %q does not match provider %s", truncate(t, 32), Type)
	}
	return nil
}

// status runs PveStatus on a node.
func (p *Provider) status(ctx context.Context, n clustertools.Node) (*agentv1.PveClusterStatus, error) {
	res, err := p.run.Status(ctx, n.ServerID, &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveStatus{PveStatus: &agentv1.PveStatus{}}})
	if err != nil {
		return nil, err
	}
	st := res.GetPveClusterStatus()
	if st == nil {
		return nil, clustertools.ResultError("PveClusterStatus")
	}
	return st, nil
}

// Preflight implements clustertypes.Provider: every member online with a
// working pvecm and not yet part of a cluster.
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
	p.preflightNodes(ctx, &rep, ns)
	return rep, nil
}

func (p *Provider) preflightNodes(ctx context.Context, rep *clustertypes.PreflightReport, ns []clustertools.Node) {
	clustertools.FactsChecks(rep, ns, true)
	type res struct {
		st  *agentv1.PveClusterStatus
		err error
	}
	out := make([]res, len(ns))
	clustertools.ForEach(len(ns), p.cfg.Concurrency, func(i int) {
		if !ns[i].Facts.Online {
			out[i].err = clustertools.ErrNotConnected
			return
		}
		out[i].st, out[i].err = p.status(ctx, ns[i])
	})
	for i, n := range ns {
		id := n.ServerID.String()
		os := strings.ToLower(n.Facts.OS)
		clustertools.Check(rep, "os", id, os == "" || strings.Contains(os, "debian") || strings.Contains(os, "proxmox"), false,
			fmt.Sprintf("%s runs %q; Proxmox VE requires Debian", n.ServerName, clustertools.Sanitize(n.Facts.OS, 64)))
		if out[i].err != nil {
			clustertools.Check(rep, "pvecm", id, false, true, "Proxmox VE tools not available: "+clustertools.Sanitize(out[i].err.Error(), 200))
			continue
		}
		clustertools.Check(rep, "pvecm", id, true, true, "")
		st := out[i].st
		clustertools.Check(rep, "not_clustered", id, !st.GetClustered(), true,
			fmt.Sprintf("%s is already a node of cluster %q", n.ServerName, clustertools.Sanitize(st.GetClusterName(), 32)))
	}
}

func (p *Provider) peerAddress(cfg Config, peer clustertools.Node) string {
	if cfg.PeerAddress != "" {
		return cfg.PeerAddress
	}
	return peer.Name
}

func (p *Provider) joinStep(cfg Config, n clustertools.Node, peer string) clustertools.Step {
	j := &agentv1.PveJoin{PeerAddress: peer, Link0Address: cfg.Link0Addresses[n.ServerID.String()]}
	s := clustertools.Step{Name: fmt.Sprintf("join %s to the cluster via %s", n.Name, peer), Kind: clustertools.StepAgent,
		ServerID: n.ServerID.String(), Role: n.Role, Timeout: p.cfg.Proxmox.JoinTimeout.Duration}
	if cfg.JoinMode == JoinPassword {
		j.Fingerprint = cfg.PeerFingerprint
		s.Runtime = []string{clustertools.RuntimePveRootPassword}
	} else {
		j.UseSsh = true
	}
	s.Action = clustertools.Envelope(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: j}})
	return s
}

func (p *Provider) addJoins(b *clustertools.Builder, cfg Config, add []clustertools.Node, peer string) {
	for i, n := range add {
		if i > 0 && p.cfg.Proxmox.SettleWait.Duration > 0 {
			b.Seq(clustertools.Step{Name: "wait for corosync to settle", Kind: clustertools.StepWait, Timeout: p.cfg.Proxmox.SettleWait.Duration})
		}
		b.Seq(p.joinStep(cfg, n, peer))
	}
}

func (p *Provider) waitQuorate(b *clustertools.Builder, n clustertools.Node) {
	b.Seq(clustertools.Step{Name: "wait until the cluster is quorate", Kind: clustertools.StepPoll, ServerID: n.ServerID.String(),
		Action:  clustertools.Envelope(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveStatus{PveStatus: &agentv1.PveStatus{}}}),
		Timeout: p.cfg.Proxmox.JoinTimeout.Duration, Poll: 10 * time.Second, Until: clustertools.UntilPveQuorate})
}

func voteWarnings(b *clustertools.Builder, nodes int) {
	switch {
	case nodes == 2:
		b.Warn("2 nodes cannot lose a node without losing quorum; add a third node or a corosync QDevice")
	case nodes > 2 && nodes%2 == 0:
		b.Warn("%d nodes: an even number of votes does not improve fault tolerance; consider a QDevice", nodes)
	}
}

// PlanCreate implements clustertypes.Provider.
func (p *Provider) PlanCreate(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildCreate(ctx, spec, members)
	return convert(pl, err)
}

// BuildCreate returns the neutral create plan.
func (p *Provider) BuildCreate(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertools.Plan, error) {
	if err := checkType(spec.Type); err != nil {
		return clustertools.Plan{}, err
	}
	cfg, err := ParseConfig(spec.Config)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if cfg.ClusterName == "" {
		return clustertools.Plan{}, errors.New("cluster_name is required to create a Proxmox VE cluster")
	}
	ns, err := p.nodes(cfg, members)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if len(ns) == 0 {
		return clustertools.Plan{}, errors.New("at least one member is required")
	}
	var rep clustertypes.PreflightReport
	p.preflightNodes(ctx, &rep, ns)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	first := ns[0]
	b := clustertools.NewBuilder(Type, "create",
		fmt.Sprintf("Create Proxmox VE cluster %s on %s and join %d further node(s)", cfg.ClusterName, first.Name, len(ns)-1))
	voteWarnings(b, len(ns))
	b.Seq(clustertools.Step{Name: fmt.Sprintf("create cluster %s on %s", cfg.ClusterName, first.Name), Kind: clustertools.StepAgent,
		ServerID: first.ServerID.String(), Role: first.Role, Timeout: p.cfg.Proxmox.CreateTimeout.Duration,
		Action: clustertools.Envelope(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{
			ClusterName: cfg.ClusterName, Link0Address: cfg.Link0Addresses[first.ServerID.String()]}}})})
	if len(ns) > 1 && p.cfg.Proxmox.SettleWait.Duration > 0 {
		b.Seq(clustertools.Step{Name: "wait for corosync to settle", Kind: clustertools.StepWait, Timeout: p.cfg.Proxmox.SettleWait.Duration})
	}
	peer := p.peerAddress(cfg, first)
	if !clustertools.ValidHost(peer) {
		return clustertools.Plan{}, errors.New("peer address is not a valid host; set peer_address")
	}
	p.addJoins(b, cfg, ns[1:], peer)
	p.waitQuorate(b, first)
	b.Memberships(clustertools.StepMembershipAdd, ns).Finalize()
	return b.Plan(), nil
}

// liveStatus asks the given nodes (in order) for the cluster status.
func (p *Provider) liveStatus(ctx context.Context, ns []clustertools.Node) (*agentv1.PveClusterStatus, clustertools.Node, error) {
	st, n, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, ns, p.status)
	if err != nil {
		return nil, n, fmt.Errorf("cannot read the cluster status (%s)", strings.Join(errs, "; "))
	}
	if !st.GetClustered() {
		return nil, n, fmt.Errorf("%s is not part of a Proxmox VE cluster", n.ServerName)
	}
	return st, n, nil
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
	an, err := p.nodes(cfg, add)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if len(an) == 0 {
		return clustertools.Plan{}, errors.New("no members to add")
	}
	if _, err := p.nodes(cfg, append(append([]clustertypes.Member{}, c.Members...), add...)); err != nil {
		return clustertools.Plan{}, err
	}
	st, src, err := p.liveStatus(ctx, ns)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if !st.GetQuorate() {
		return clustertools.Plan{}, errors.New("the cluster is not quorate; nodes can only join a quorate cluster")
	}
	var rep clustertypes.PreflightReport
	p.preflightNodes(ctx, &rep, an)
	if err := clustertools.PreflightError(rep); err != nil {
		return clustertools.Plan{}, err
	}
	peer := p.peerAddress(cfg, src)
	if !clustertools.ValidHost(peer) {
		return clustertools.Plan{}, errors.New("peer address is not a valid host; set peer_address")
	}
	b := clustertools.NewBuilder(Type, "join", fmt.Sprintf("Join %d node(s) to Proxmox VE cluster %s", len(an),
		clustertools.Sanitize(st.GetClusterName(), 32)))
	voteWarnings(b, len(st.GetNodes())+len(an))
	p.addJoins(b, cfg, an, peer)
	p.waitQuorate(b, src)
	b.Memberships(clustertools.StepMembershipAdd, an).Finalize()
	return b.Plan(), nil
}

// PlanRemove implements clustertypes.Provider (destructive).
func (p *Provider) PlanRemove(ctx context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertypes.Plan, error) {
	pl, err := p.BuildRemove(ctx, c, remove)
	return convert(pl, err)
}

// QuorumAfterRemoval computes the quorum of the cluster after removing the
// named nodes: the new expected votes, the votes needed and the votes of the
// remaining online nodes.
func QuorumAfterRemoval(st *agentv1.PveClusterStatus, removed map[string]bool) (expected, needed, online uint32) {
	for _, n := range st.GetNodes() {
		v := max(n.GetVotes(), 1)
		if removed[strings.ToLower(n.GetName())] {
			continue
		}
		expected += v
		if n.GetOnline() {
			online += v
		}
	}
	return expected, expected/2 + 1, online
}

// BuildRemove returns the neutral remove plan.
func (p *Provider) BuildRemove(ctx context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertools.Plan, error) {
	_, ns, err := p.cluster(c)
	if err != nil {
		return clustertools.Plan{}, err
	}
	byID := clustertools.IDMap(ns)
	var rm []clustertools.Node
	for _, m := range remove {
		n, ok := byID[mustID(m.ServerID)]
		if !ok {
			return clustertools.Plan{}, fmt.Errorf("server %s is not a member of the cluster", truncate(m.ServerID, 40))
		}
		rm = append(rm, n)
	}
	if len(rm) == 0 {
		return clustertools.Plan{}, errors.New("no members to remove")
	}
	remaining := clustertools.Without(ns, rm)
	if len(remaining) == 0 {
		return clustertools.Plan{}, errors.New("cannot remove all nodes; at least one node must remain")
	}
	st, exec, err := p.liveStatus(ctx, remaining)
	if err != nil {
		return clustertools.Plan{}, err
	}
	if !st.GetQuorate() {
		return clustertools.Plan{}, errors.New("the cluster is not quorate; pvecm delnode needs quorum")
	}
	known := map[string]*agentv1.PveNode{}
	for _, n := range st.GetNodes() {
		known[strings.ToLower(n.GetName())] = n
	}
	removed := map[string]bool{}
	b := clustertools.NewBuilder(Type, "remove", fmt.Sprintf("Remove %d node(s) from Proxmox VE cluster %s", len(rm),
		clustertools.Sanitize(st.GetClusterName(), 32))).Destructive()
	for _, n := range rm {
		pn, ok := known[strings.ToLower(n.Name)]
		if !ok {
			b.Warn("%s is not a node of the cluster; only the membership is removed", n.Name)
			continue
		}
		removed[strings.ToLower(n.Name)] = true
		if pn.GetOnline() {
			b.Warn("%s is online: shut it down (or stop corosync and pve-cluster) before running the plan; pvecm delnode refuses online nodes", n.Name)
		}
	}
	expected, needed, online := QuorumAfterRemoval(st, removed)
	if len(removed) > 0 && online < needed {
		return clustertools.Plan{}, fmt.Errorf("removing would leave the cluster without quorum: %d of %d remaining votes online, %d needed",
			online, expected, needed)
	}
	if len(removed) > 0 {
		voteWarnings(b, int(expected))
		b.Warn("removed nodes must never join this network again with their old cluster configuration; reinstall them or separate them as described in the Proxmox VE documentation")
	}
	for _, n := range rm {
		if !removed[strings.ToLower(n.Name)] {
			continue
		}
		b.Seq(clustertools.Step{Name: fmt.Sprintf("pvecm delnode %s (on %s)", n.Name, exec.Name), Kind: clustertools.StepAgent,
			ServerID: exec.ServerID.String(), Role: n.Role, Timeout: p.cfg.Proxmox.DelNodeTimeout.Duration,
			Action: clustertools.Envelope(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveDelNode{PveDelNode: &agentv1.PveDelNode{
				Node: n.Name, Confirm: n.Name}}})})
	}
	b.Memberships(clustertools.StepMembershipRemove, rm).Finalize()
	return b.Plan(), nil
}

// PlanUpgrade implements clustertypes.Provider (use package updates).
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

func truncate(s string, n int) string { return clustertools.Sanitize(s, n) }
