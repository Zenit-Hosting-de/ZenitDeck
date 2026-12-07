package kubedist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

// MembershipLookup optionally reports existing Kubernetes memberships of
// servers (k8s_memberships, migration 00012) for the preflight check "server
// is not a node yet". Returns server id -> cluster id.
type MembershipLookup interface {
	ServerMemberships(ctx context.Context, serverIDs []uuid.UUID) (map[uuid.UUID]uuid.UUID, error)
}

// Deps are the dependencies of a provider.
type Deps struct {
	// Agent executes ops on node agents (required).
	Agent NodeAgent
	// Memberships is optional (preflight check against other clusters).
	Memberships MembershipLookup
	// Encoder is optional (clustertypes.Step.Action).
	Encoder ActionEncoder
}

// Provider implements clustertypes.Provider for k3s or RKE2.
type Provider struct {
	dist Distribution
	opts Options
	d    Deps
}

var (
	_ clustertypes.Provider        = (*Provider)(nil)
	_ clustertypes.ConfigValidator = (*Provider)(nil)
)

// New returns the provider of a distribution.
func New(dist Distribution, opts Options, d Deps) (*Provider, error) {
	if dist.Name != TypeK3s && dist.Name != TypeRKE2 {
		return nil, errors.New("kubedist: unknown distribution")
	}
	if d.Agent == nil {
		return nil, errors.New("kubedist: node agent is required")
	}
	if err := opts.Validate(dist); err != nil {
		return nil, fmt.Errorf("kubedist %s: %w", dist.Name, err)
	}
	opts.Versions = slices.Clone(opts.Versions)
	return &Provider{dist: dist, opts: opts, d: d}, nil
}

// Register creates the k3s and RKE2 providers and registers them.
func Register(r *clustertypes.Registry, k3s, rke2 Options, d Deps) (*Provider, *Provider, error) {
	pk, err := New(K3s(), k3s, d)
	if err != nil {
		return nil, nil, err
	}
	pr, err := New(RKE2(), rke2, d)
	if err != nil {
		return nil, nil, err
	}
	if err := r.Register(pk); err != nil {
		return nil, nil, err
	}
	if err := r.Register(pr); err != nil {
		return nil, nil, err
	}
	return pk, pr, nil
}

// Distribution returns the distribution description.
func (p *Provider) Distribution() Distribution { return p.dist }

// Options returns the options.
func (p *Provider) Options() Options { return p.opts }

// Type implements clustertypes.Provider.
func (p *Provider) Type() string { return p.dist.Name }

// Capabilities implements clustertypes.Provider.
func (p *Provider) Capabilities() clustertypes.Capabilities {
	return clustertypes.Capabilities{Create: true, Join: true, Remove: true, Upgrade: true, Backup: true, Restore: true, Status: true}
}

// ConfigSchema implements clustertypes.Provider.
func (p *Provider) ConfigSchema() []byte { return p.dist.Schema() }

// ValidateConfig implements clustertypes.ConfigValidator.
func (p *Provider) ValidateConfig(cfg json.RawMessage) (json.RawMessage, error) {
	_, out, err := p.dist.ValidateConfig(cfg, p.opts.Versions)
	return out, err
}

// Config parses and normalizes the configuration of a spec/cluster. Existing
// clusters may run a version no longer offered for new installs, so the
// current version is always accepted.
func (p *Provider) Config(raw json.RawMessage, existing bool) (ClusterConfig, error) {
	c, err := ParseConfig(raw)
	if err != nil {
		return c, err
	}
	allowed := p.opts.Versions
	if existing {
		allowed = append(slices.Clone(allowed), c.Version)
	}
	return p.dist.Normalize(c, allowed)
}

func (p *Provider) checkType(t string) error {
	if t != "" && t != p.dist.Name {
		return fmt.Errorf("cluster type %q does not match provider %s", truncate(t, 32), p.dist.Name)
	}
	return nil
}

// PlanCreate implements clustertypes.Provider.
func (p *Provider) PlanCreate(_ context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertypes.Plan, error) {
	if err := p.checkType(spec.Type); err != nil {
		return clustertypes.Plan{}, err
	}
	cfg, err := p.Config(spec.Config, false)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	nodes, err := NodesFromMembers(members)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	pl, err := p.BuildCreate(cfg, nodes)
	return p.convert(pl, err)
}

// clusterNodes parses an existing cluster. With preferConnected the first
// reachable control-plane server is moved to the front (primary for ops);
// otherwise the given order (init server first) is kept.
func (p *Provider) clusterNodes(c clustertypes.Cluster, preferConnected bool) (ClusterConfig, []Node, error) {
	if err := p.checkType(c.Type); err != nil {
		return ClusterConfig{}, nil, err
	}
	cfg, err := p.Config(c.Config, true)
	if err != nil {
		return cfg, nil, err
	}
	nodes, err := NodesFromMembers(c.Members)
	if err != nil {
		return cfg, nil, err
	}
	if preferConnected {
		nodes = p.preferConnected(nodes)
	}
	return cfg, nodes, nil
}

// preferConnected moves the first connected control-plane node to the front
// (primary), keeping the order otherwise.
func (p *Provider) preferConnected(nodes []Node) []Node {
	i := slices.IndexFunc(nodes, func(n Node) bool { return n.Role == RoleControlPlane && p.d.Agent.Connected(n.ServerID) })
	if i <= 0 {
		return nodes
	}
	out := append([]Node{nodes[i]}, nodes[:i]...)
	return append(out, nodes[i+1:]...)
}

// PlanJoin implements clustertypes.Provider.
func (p *Provider) PlanJoin(_ context.Context, c clustertypes.Cluster, add []clustertypes.Member) (clustertypes.Plan, error) {
	cfg, nodes, err := p.clusterNodes(c, true)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	an, err := NodesFromMembers(add)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	pl, err := p.BuildJoin(cfg, nodes, an)
	return p.convert(pl, err)
}

// PlanRemove implements clustertypes.Provider.
func (p *Provider) PlanRemove(_ context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertypes.Plan, error) {
	_, nodes, err := p.clusterNodes(c, true)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	rm := make([]Node, 0, len(remove))
	for _, m := range remove {
		id, err := uuid.Parse(m.ServerID)
		if err != nil {
			return clustertypes.Plan{}, fmt.Errorf("invalid server id %q", truncate(m.ServerID, 40))
		}
		rm = append(rm, Node{ServerID: id})
	}
	pl, err := p.BuildRemove(nodes, rm)
	return p.convert(pl, err)
}

// PlanUpgrade implements clustertypes.Provider.
func (p *Provider) PlanUpgrade(_ context.Context, c clustertypes.Cluster, target string, s clustertypes.RolloutStrategy) (clustertypes.Plan, error) {
	cfg, nodes, err := p.clusterNodes(c, true)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	pl, err := p.BuildUpgrade(cfg, nodes, target, s)
	return p.convert(pl, err)
}

// PlanBackup implements clustertypes.Provider. target.Kind is "local" or
// "s3"; for S3, target.Location is an S3 location (ParseS3Location).
// Credentials are filled at run time by the executor.
func (p *Provider) PlanBackup(_ context.Context, c clustertypes.Cluster, target clustertypes.BackupTarget) (clustertypes.Plan, error) {
	_, nodes, err := p.clusterNodes(c, true)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	params := SnapshotParams{Name: "manual", Storage: target.Kind}
	switch target.Kind {
	case StorageLocal:
	case StorageS3:
		t, err := ParseS3Location(target.Location)
		if err != nil {
			return clustertypes.Plan{}, err
		}
		params.S3 = &t
	default:
		return clustertypes.Plan{}, errors.New("backup target must be local or s3")
	}
	pl, err := p.BuildBackup(nodes, params)
	return p.convert(pl, err)
}

// PlanRestore implements clustertypes.Provider. backup.Location is a snapshot
// location as stored in etcd_snapshots.location (ParseSnapshotLocation).
func (p *Provider) PlanRestore(_ context.Context, c clustertypes.Cluster, backup clustertypes.BackupRef) (clustertypes.Plan, error) {
	_, nodes, err := p.clusterNodes(c, false)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	src, err := ParseSnapshotLocation(backup.Location)
	if err != nil {
		return clustertypes.Plan{}, err
	}
	pl, err := p.BuildRestore(nodes, src)
	return p.convert(pl, err)
}

// convert maps a plan to the generic clustertypes.Plan.
func (p *Provider) convert(pl Plan, err error) (clustertypes.Plan, error) {
	if err != nil {
		return clustertypes.Plan{}, err
	}
	return p.ToClusterPlan(pl), nil
}

// ToClusterPlan converts a plan to clustertypes.Plan.
func (p *Provider) ToClusterPlan(pl Plan) clustertypes.Plan {
	out := clustertypes.Plan{Summary: pl.Summary, Warnings: slices.Clone(pl.Warnings), Destructive: pl.Destructive}
	for _, s := range pl.Steps {
		cs := clustertypes.Step{Name: s.Name, Batch: s.Batch}
		switch s.Kind {
		case StepAgent, StepBootstrap:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetServer, ID: s.ServerID}
			if s.Op != nil && p.d.Encoder != nil {
				if id, err := uuid.Parse(s.ServerID); err == nil {
					if env, err := p.d.Encoder.Encode(id, *s.Op); err == nil {
						cs.Action = env
					}
				}
			}
		case StepWaitReady:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetServer, ID: s.ServerID}
			cs.K8sOp = &clustertypes.K8sOperation{Op: "wait-node-ready", Node: s.NodeName,
				Timeout: time.Duration(s.TimeoutSeconds) * time.Second}
			cs.HealthCheck = &clustertypes.HealthCheck{RequireOnline: true, UnitsActive: []string{p.dist.Unit(s.Role)},
				Wait: time.Duration(s.TimeoutSeconds) * time.Second}
		case StepDeleteNode:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetK8sCluster}
			cs.K8sOp = &clustertypes.K8sOperation{Op: "delete-node", Node: s.NodeName, Timeout: time.Duration(s.TimeoutSeconds) * time.Second}
		case StepDrain, StepUncordon:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetK8sCluster}
			cs.K8sOp = K8sOperationOf(s)
		case StepMembershipAdd, StepMembershipRemove:
			op := "add_member"
			if s.Kind == StepMembershipRemove {
				op = "remove_member"
			}
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetPanel}
			cs.Internal = &clustertypes.InternalOp{Op: op, ServerID: s.ServerID, Roles: []string{s.Role}}
		case StepFinalize:
			cs.Target = clustertypes.StepTarget{Kind: clustertypes.TargetPanel}
			cs.Internal = &clustertypes.InternalOp{Op: "finalize"}
		}
		out.Steps = append(out.Steps, cs)
	}
	return out
}

// ParseS3Location parses "s3://<endpoint>/<bucket>[/<folder>][?region=<r>]".
func ParseS3Location(s string) (S3Target, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "s3" || u.User != nil || u.Fragment != "" {
		return S3Target{}, errors.New("s3 location must be s3://<endpoint>/<bucket>[/<folder>]")
	}
	parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 2)
	t := S3Target{Endpoint: u.Host, Bucket: parts[0], Region: u.Query().Get("region")}
	if len(parts) == 2 {
		t.Folder = strings.TrimSuffix(parts[1], "/")
	}
	return t, t.Validate()
}

// S3Location formats a target (inverse of ParseS3Location).
func S3Location(t S3Target) string {
	s := "s3://" + t.Endpoint + "/" + t.Bucket
	if t.Folder != "" {
		s += "/" + t.Folder
	}
	if t.Region != "" {
		s += "?region=" + url.QueryEscape(t.Region)
	}
	return s
}

// SnapshotLocation formats the location of a snapshot for etcd_snapshots:
// local://<server-id>/<file> or s3://<endpoint>/<bucket>[/<folder>]/<object>.
func SnapshotLocation(storage string, serverID uuid.UUID, s3 *S3Target, name string) string {
	if storage == StorageS3 && s3 != nil {
		t := *s3
		if t.Folder != "" {
			t.Folder += "/" + name
		} else {
			t.Folder = name
		}
		return S3Location(t)
	}
	return "local://" + serverID.String() + "/" + name
}

// ParseSnapshotLocation parses a location produced by SnapshotLocation.
func ParseSnapshotLocation(s string) (RestoreSource, error) {
	switch {
	case strings.HasPrefix(s, "local://"):
		rest := strings.TrimPrefix(s, "local://")
		id, name, ok := strings.Cut(rest, "/")
		sid, err := uuid.Parse(id)
		if !ok || err != nil || sid == uuid.Nil || !snapFileRe.MatchString(name) {
			return RestoreSource{}, errors.New("invalid local snapshot location")
		}
		return RestoreSource{ServerID: sid, Storage: StorageLocal, Snapshot: name}, nil
	case strings.HasPrefix(s, "s3://"):
		t, err := ParseS3Location(s)
		if err != nil {
			return RestoreSource{}, err
		}
		// The last path element is the object, the rest the folder.
		obj := t.Folder
		t.Folder = ""
		if i := strings.LastIndexByte(obj, '/'); i >= 0 {
			t.Folder, obj = obj[:i], obj[i+1:]
		}
		if !snapFileRe.MatchString(obj) {
			return RestoreSource{}, errors.New("invalid s3 snapshot object")
		}
		return RestoreSource{Storage: StorageS3, Snapshot: obj, S3: &t}, nil
	}
	return RestoreSource{}, errors.New("unknown snapshot location")
}
