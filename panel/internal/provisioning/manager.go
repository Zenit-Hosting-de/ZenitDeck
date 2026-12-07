package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/nodes"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors returned by the manager (the API maps them to Connect codes).
var (
	ErrNotFound     = errors.New("not found")
	ErrInvalid      = errors.New("invalid argument")
	ErrPrecondition = errors.New("failed precondition")
	ErrConflict     = errors.New("conflict")
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func preconditionf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrPrecondition, fmt.Sprintf(format, args...))
}

// PreflightError is returned by Plan* when blocking preflight checks failed.
type PreflightError struct{ Report clustertypes.PreflightReport }

func (e *PreflightError) Error() string {
	n := 0
	for _, c := range e.Report.Checks {
		if !c.OK && c.Blocking {
			n++
		}
	}
	return fmt.Sprintf("%d blocking preflight check(s) failed", n)
}

// Unwrap makes errors.Is(err, ErrPrecondition) true.
func (e *PreflightError) Unwrap() error { return ErrPrecondition }

// JobQueue is the subset of *jobs.Engine used by the manager.
type JobQueue interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

// JobRegistrar registers job kinds (*jobs.Engine).
type JobRegistrar interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

var (
	_ JobQueue     = (*jobs.Engine)(nil)
	_ JobRegistrar = (*jobs.Engine)(nil)
)

// AddressResolver resolves the registration address (https://host:port) of
// a server for joins when the cluster configuration has no fixed server_url.
// Optional; the default uses the agent inventory (first global address of a
// physical interface).
type AddressResolver interface {
	ServerURL(ctx context.Context, serverID uuid.UUID, port int) (string, error)
}

// Deps are the dependencies of the manager.
type Deps struct {
	Pool   *pgxpool.Pool
	Jobs   JobQueue
	Agent  kubedist.NodeAgent
	Sealer Sealer
	// Renderer renders the cluster agent manifest (required to create clusters).
	Renderer ManifestRenderer
	// Nodes deletes node objects (required to remove nodes).
	Nodes NodeDeleter
	// Addresses is optional (see AddressResolver).
	Addresses AddressResolver
	// Encoder is optional (clustertypes.Step.Action of the generic plans).
	Encoder kubedist.ActionEncoder
	// K8sSteps executes the drain and uncordon steps through the tunnel
	// (*nodes.StepExecutor). When set, remove and upgrade plans drain the
	// nodes first (kubedist.AddDrainSteps); nil keeps the plans without
	// drains.
	K8sSteps K8sStepExecutor
	// DrainTimeout of each drain step (kubernetes_nodes.workflow.drain_timeout).
	DrainTimeout time.Duration
	Log          *slog.Logger
}

// K8sStepExecutor runs the Kubernetes steps of a plan (drain, uncordon) as
// the user who confirmed the run (implemented by *nodes.StepExecutor).
type K8sStepExecutor interface {
	ExecuteStep(ctx context.Context, clusterID uuid.UUID, actor string, s kubedist.Step, p nodes.Progress) (string, error)
}

// withDrains adds the drain steps to a remove or upgrade plan when a
// Kubernetes step executor is configured.
func (m *Manager) withDrains(plan kubedist.Plan) (kubedist.Plan, error) {
	if m.d.K8sSteps == nil {
		return plan, nil
	}
	return kubedist.AddDrainSteps(plan, kubedist.DrainStepOptions{DrainTimeout: m.d.DrainTimeout})
}

// Manager plans, confirms and executes provisioning runs.
type Manager struct {
	cfg  Config
	d    Deps
	q    *sqlc.Queries
	k3s  *kubedist.Provider
	rke2 *kubedist.Provider
	now  func() time.Time
	// sleep is replaced by tests.
	sleep func(ctx context.Context, d time.Duration) error
}

// New validates the configuration and creates the manager and its two
// cluster type providers.
func New(cfg Config, d Deps) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Pool == nil || d.Jobs == nil || d.Agent == nil || d.Sealer == nil {
		return nil, errors.New("provisioning: pool, jobs, agent and sealer are required")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	d.Log = d.Log.With("component", "provisioning")
	m := &Manager{cfg: cfg, d: d, q: sqlc.New(d.Pool), now: time.Now, sleep: sleepCtx}
	pd := kubedist.Deps{Agent: d.Agent, Memberships: m, Encoder: d.Encoder}
	var err error
	if m.k3s, err = kubedist.New(kubedist.K3s(), cfg.Options(kubedist.TypeK3s), pd); err != nil {
		return nil, err
	}
	if m.rke2, err = kubedist.New(kubedist.RKE2(), cfg.Options(kubedist.TypeRKE2), pd); err != nil {
		return nil, err
	}
	return m, nil
}

// RegisterTypes registers the k3s and RKE2 providers in the cluster type
// registry.
func (m *Manager) RegisterTypes(r *clustertypes.Registry) error {
	if err := r.Register(m.k3s); err != nil {
		return err
	}
	return r.Register(m.rke2)
}

// Config returns the configuration.
func (m *Manager) Config() Config { return m.cfg }

// Provider returns the provider of a distribution.
func (m *Manager) Provider(dist string) (*kubedist.Provider, error) {
	switch dist {
	case kubedist.TypeK3s:
		return m.k3s, nil
	case kubedist.TypeRKE2:
		return m.rke2, nil
	}
	return nil, invalidf("distribution must be k3s or rke2")
}

// ServerMemberships implements kubedist.MembershipLookup (k8s_memberships).
func (m *Manager) ServerMemberships(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	rows, err := m.q.ProvServerMemberships(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, r := range rows {
		out[r.ServerID] = r.K8sClusterID
	}
	return out, nil
}

// DistributionInfo describes a distribution for the wizard.
type DistributionInfo struct {
	Name              string
	Versions          []string
	DefaultVersion    string
	ConfigSchema      []byte
	CNIs              []string
	Ingresses         []string
	StorageClasses    []string
	Capabilities      []string
	ArtifactMirrorURL string
}

// Distributions lists both distributions (Versions empty = disabled).
func (m *Manager) Distributions() []DistributionInfo {
	var out []DistributionInfo
	for _, p := range []*kubedist.Provider{m.k3s, m.rke2} {
		d, o := p.Distribution(), p.Options()
		vs := slices.Clone(o.Versions)
		slices.SortFunc(vs, func(a, b string) int {
			va, _ := d.ParseVersion(a)
			vb, _ := d.ParseVersion(b)
			return vb.Compare(va) // newest first
		})
		info := DistributionInfo{Name: d.Name, Versions: vs, ConfigSchema: p.ConfigSchema(), CNIs: d.CNIs, Ingresses: d.Ingresses,
			StorageClasses: d.StorageClasses, Capabilities: p.Capabilities().List(), ArtifactMirrorURL: o.ArtifactMirrorURL}
		if len(vs) > 0 {
			info.DefaultVersion = vs[0]
		}
		out = append(out, info)
	}
	return out
}

// members loads the servers of the inputs and returns clustertypes members
// with facts, in input order.
func (m *Manager) members(ctx context.Context, in []MemberInput) ([]clustertypes.Member, error) {
	if len(in) == 0 {
		return nil, invalidf("at least one server is required")
	}
	if len(in) > m.cfg.MaxNodes {
		return nil, invalidf("at most %d servers", m.cfg.MaxNodes)
	}
	ids := make([]uuid.UUID, len(in))
	for i, x := range in {
		if x.ServerID == uuid.Nil {
			return nil, invalidf("invalid server id")
		}
		ids[i] = x.ServerID
	}
	rows, err := m.q.ProvGetServers(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := map[uuid.UUID]sqlc.ProvGetServersRow{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	out := make([]clustertypes.Member, len(in))
	for i, x := range in {
		r, ok := byID[x.ServerID]
		if !ok {
			return nil, fmt.Errorf("%w: server %s", ErrNotFound, x.ServerID)
		}
		out[i] = clustertypes.Member{ServerID: x.ServerID.String(), Role: x.Role,
			Facts: m.facts(r.Name, r.Status, r.Inventory, r.MaintenanceUntil)}
	}
	return out, nil
}

var inventoryOpts = protojson.UnmarshalOptions{DiscardUnknown: true}

func (m *Manager) facts(name, status string, inventory []byte, maint *time.Time) clustertypes.ServerFacts {
	f := clustertypes.ServerFacts{Name: name, Online: status == "online", InMaintenance: maint != nil && maint.After(m.now())}
	var inv agentv1.Inventory
	if len(inventory) > 0 && inventoryOpts.Unmarshal(inventory, &inv) == nil {
		f.OS, f.Kernel, f.Arch = inv.GetOsId(), inv.GetKernel(), inv.GetArch()
		f.CPUCount, f.MemoryBytes = int(inv.GetCpuCount()), inv.GetMemoryTotalBytes()
	}
	return f
}

// CreateInput is the input of PlanCreate.
type CreateInput struct {
	Name         string
	Distribution string
	Config       json.RawMessage
	Members      []MemberInput
	// S3 credentials for etcd_snapshots.s3 of the configuration.
	S3AccessKey string
	S3SecretKey string
}

var clusterNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Preflight runs the preflight of a planned cluster (no state change).
func (m *Manager) Preflight(ctx context.Context, dist string, raw json.RawMessage, in []MemberInput) (clustertypes.PreflightReport, error) {
	p, err := m.Provider(dist)
	if err != nil {
		return clustertypes.PreflightReport{}, err
	}
	members, err := m.members(ctx, in)
	if err != nil {
		return clustertypes.PreflightReport{}, err
	}
	rep, err := p.Preflight(ctx, clustertypes.Spec{Type: dist, Config: raw}, members)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return rep, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	return rep, err
}

// PlanCreate plans a new cluster. Blocking preflight failures are returned
// as *PreflightError (with the report).
func (m *Manager) PlanCreate(ctx context.Context, in CreateInput, a Actor) (Run, clustertypes.PreflightReport, error) {
	var rep clustertypes.PreflightReport
	if !clusterNameRe.MatchString(in.Name) {
		return Run{}, rep, invalidf("cluster name: lower case letters, digits and '-', max 63")
	}
	p, err := m.Provider(in.Distribution)
	if err != nil {
		return Run{}, rep, err
	}
	if len(p.Options().Versions) == 0 {
		return Run{}, rep, preconditionf("%s is not enabled (no versions configured)", in.Distribution)
	}
	cfg, err := p.Config(in.Config, false)
	if err != nil {
		return Run{}, rep, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	hasS3 := cfg.EtcdSnapshots != nil && cfg.EtcdSnapshots.S3 != nil
	if err := checkCreds(hasS3, in.S3AccessKey, in.S3SecretKey); err != nil {
		return Run{}, rep, err
	}
	members, err := m.members(ctx, in.Members)
	if err != nil {
		return Run{}, rep, err
	}
	nodes, err := kubedist.NodesFromMembers(members)
	if err != nil {
		return Run{}, rep, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	if taken, err := m.q.ProvClusterNameTaken(ctx, in.Name); err != nil {
		return Run{}, rep, err
	} else if taken {
		return Run{}, rep, fmt.Errorf("%w: a Kubernetes cluster named %q exists", ErrConflict, in.Name)
	}
	rep = p.PreflightNodes(ctx, cfg, members, nodes, 0)
	if !rep.OK() {
		return Run{}, rep, &PreflightError{Report: rep}
	}
	plan, err := p.BuildCreate(cfg, nodes)
	if err != nil {
		return Run{}, rep, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	spec, err := json.Marshal(cfg)
	if err != nil {
		return Run{}, rep, err
	}
	clusterID, err := uuid.NewV7()
	if err != nil {
		return Run{}, rep, err
	}
	params := runParams{AgentMode: cfg.AgentMode}
	for _, x := range in.Members {
		params.Members = append(params.Members, memberParam(x))
	}
	var sec *secrets
	if hasS3 {
		sec = &secrets{S3AccessKey: in.S3AccessKey, S3SecretKey: in.S3SecretKey}
	}
	run, err := m.insertRun(ctx, clusterID, in.Name, in.Distribution, plan, params, spec, sec, a)
	return run, rep, err
}

func checkCreds(hasS3 bool, ak, sk string) error {
	switch {
	case hasS3 && (ak == "" || sk == ""):
		return invalidf("etcd_snapshots.s3 requires the S3 access key and secret key")
	case !hasS3 && (ak != "" || sk != ""):
		return invalidf("S3 credentials given without etcd_snapshots.s3")
	case len(ak) > 256 || len(sk) > 256 || strings.ContainsAny(ak+sk, "\x00\n\r"):
		return invalidf("invalid S3 credentials")
	}
	return nil
}

func (m *Manager) insertRun(ctx context.Context, clusterID uuid.UUID, name, dist string, plan kubedist.Plan, params runParams,
	spec []byte, sec *secrets, a Actor) (Run, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return Run{}, err
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return Run{}, err
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return Run{}, err
	}
	var enc []byte
	if sec != nil {
		raw, err := json.Marshal(sec)
		if err != nil {
			return Run{}, err
		}
		if enc, err = m.d.Sealer.Seal(raw, runAAD(id)); err != nil {
			return Run{}, err
		}
	}
	row, err := m.q.ProvInsertRun(ctx, sqlc.ProvInsertRunParams{
		ID: id, ClusterID: clusterID, ClusterName: name, Distribution: dist, Operation: string(plan.Operation),
		Plan: planJSON, Params: paramsJSON, Spec: spec, SecretsEnc: enc, Destructive: plan.Destructive,
		CreatedBy: a.Username, CreatedByUserID: uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil},
		ExpiresAt: m.now().Add(m.cfg.PlanTTL.Duration),
	})
	if err != nil {
		return Run{}, err
	}
	return decodeRun(row)
}

func decodeRun(r sqlc.K8sProvisioningRun) (Run, error) {
	out := Run{ID: r.ID, ClusterID: r.ClusterID, ClusterName: r.ClusterName, Distribution: r.Distribution,
		Operation: kubedist.Operation(r.Operation), Status: r.Status, Destructive: r.Destructive,
		CurrentBatch: int(r.CurrentBatch), Failures: int(r.Failures), Error: r.Error, JobID: r.JobID,
		CreatedBy: r.CreatedBy, ConfirmedBy: r.ConfirmedBy, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt}
	if err := json.Unmarshal(r.Plan, &out.Plan); err != nil {
		return out, fmt.Errorf("decode plan of run %s: %w", r.ID, err)
	}
	return out, nil
}

// GetCluster returns a provisioned cluster with its nodes (init server first,
// then control-plane servers, then workers, each by join time).
func (m *Manager) GetCluster(ctx context.Context, id uuid.UUID) (Cluster, error) {
	row, err := m.q.ProvGetProvisioning(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Cluster{}, fmt.Errorf("%w: provisioned cluster", ErrNotFound)
	}
	if err != nil {
		return Cluster{}, err
	}
	c := Cluster{ID: row.ClusterID, Name: row.ClusterName, Distribution: row.Distribution, Version: row.Version,
		AgentMode: row.AgentMode, State: row.State, Error: row.Error, RawConfig: row.Spec, InitServerID: row.InitServerID,
		S3Configured: len(row.SecretsEnc) > 0, SnapshotsSyncedAt: row.SnapshotsSyncedAt, CreatedAt: row.CreatedAt}
	if err := json.Unmarshal(row.Spec, &c.Config); err != nil {
		return Cluster{}, fmt.Errorf("decode spec of cluster %s: %w", id, err)
	}
	if c.S3Configured {
		sec, err := m.clusterSecrets(row.ClusterID, row.SecretsEnc)
		if err != nil {
			return Cluster{}, err
		}
		c.S3Configured = sec.S3AccessKey != ""
	}
	nodes, err := m.q.ProvListNodes(ctx, id)
	if err != nil {
		return Cluster{}, err
	}
	for _, n := range nodes {
		c.Nodes = append(c.Nodes, ClusterNode{ServerID: n.ServerID, ServerName: n.ServerName, Role: n.Role, NodeName: n.NodeName,
			Online: n.ServerStatus == "online", JoinedAt: n.JoinedAt})
	}
	rank := func(n ClusterNode) int {
		switch {
		case c.InitServerID.Valid && n.ServerID == c.InitServerID.UUID:
			return 0
		case n.Role == kubedist.RoleControlPlane:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(c.Nodes, func(a, b ClusterNode) int { return rank(a) - rank(b) })
	return c, nil
}

func (m *Manager) clusterSecrets(id uuid.UUID, enc []byte) (secrets, error) {
	var s secrets
	if len(enc) == 0 {
		return s, nil
	}
	raw, err := m.d.Sealer.Open(enc, clusterAAD(id))
	if err != nil {
		return s, fmt.Errorf("decrypt secrets of cluster %s: %w", id, err)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, fmt.Errorf("decode secrets of cluster %s: %w", id, err)
	}
	return s, nil
}

// clusterMembers returns the nodes of a cluster as clustertypes members
// (facts from the server rows), in GetCluster order.
func (m *Manager) clusterMembers(ctx context.Context, c Cluster) ([]clustertypes.Member, error) {
	in := make([]MemberInput, len(c.Nodes))
	for i, n := range c.Nodes {
		in[i] = MemberInput{ServerID: n.ServerID, Role: n.Role}
	}
	if len(in) == 0 {
		return nil, nil
	}
	return m.members(ctx, in)
}

// ClusterType returns the clustertypes view of a provisioned cluster (for
// Provider.Status and the generic plan methods).
func (m *Manager) ClusterType(ctx context.Context, c Cluster) (clustertypes.Cluster, error) {
	members, err := m.clusterMembers(ctx, c)
	if err != nil {
		return clustertypes.Cluster{}, err
	}
	return clustertypes.Cluster{ID: c.ID.String(), Name: c.Name, Type: c.Distribution, Config: c.RawConfig, Members: members}, nil
}

// nodesOf converts the cluster members; preferConnected moves the first
// reachable control-plane server to the front.
func (m *Manager) nodesOf(ctx context.Context, p *kubedist.Provider, c Cluster, preferConnected bool) ([]kubedist.Node, error) {
	members, err := m.clusterMembers(ctx, c)
	if err != nil {
		return nil, err
	}
	nodes, err := kubedist.NodesFromMembers(members)
	if err != nil {
		return nil, err
	}
	if preferConnected {
		i := slices.IndexFunc(nodes, func(n kubedist.Node) bool {
			return n.Role == kubedist.RoleControlPlane && m.d.Agent.Connected(n.ServerID)
		})
		if i > 0 {
			nodes = append([]kubedist.Node{nodes[i]}, append(nodes[:i:i], nodes[i+1:]...)...)
		}
	}
	return nodes, nil
}

func (m *Manager) loadForChange(ctx context.Context, id uuid.UUID, states ...string) (Cluster, *kubedist.Provider, error) {
	c, err := m.GetCluster(ctx, id)
	if err != nil {
		return c, nil, err
	}
	if !slices.Contains(states, c.State) {
		return c, nil, preconditionf("cluster is %s", c.State)
	}
	p, err := m.Provider(c.Distribution)
	return c, p, err
}

// PlanJoin plans adding servers to a cluster.
func (m *Manager) PlanJoin(ctx context.Context, clusterID uuid.UUID, in []MemberInput, a Actor) (Run, clustertypes.PreflightReport, error) {
	var rep clustertypes.PreflightReport
	c, p, err := m.loadForChange(ctx, clusterID, StateActive)
	if err != nil {
		return Run{}, rep, err
	}
	members, err := m.members(ctx, in)
	if err != nil {
		return Run{}, rep, err
	}
	add, err := kubedist.NodesFromMembers(members)
	if err != nil {
		return Run{}, rep, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	existing, err := m.nodesOf(ctx, p, c, true)
	if err != nil {
		return Run{}, rep, err
	}
	cps := 0
	for _, n := range existing {
		if n.Role == kubedist.RoleControlPlane {
			cps++
		}
	}
	cfg, err := p.Config(c.RawConfig, true)
	if err != nil {
		return Run{}, rep, err
	}
	plan, err := p.BuildJoin(cfg, existing, add)
	if err != nil {
		return Run{}, rep, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	rep = p.PreflightNodes(ctx, cfg, members, add, cps)
	if !rep.OK() {
		return Run{}, rep, &PreflightError{Report: rep}
	}
	params := runParams{}
	for _, x := range in {
		params.Members = append(params.Members, memberParam(x))
	}
	run, err := m.insertRun(ctx, c.ID, c.Name, c.Distribution, plan, params, nil, nil, a)
	return run, rep, err
}

// PlanRemove plans removing servers from a cluster (destructive).
func (m *Manager) PlanRemove(ctx context.Context, clusterID uuid.UUID, serverIDs []uuid.UUID, a Actor) (Run, error) {
	c, p, err := m.loadForChange(ctx, clusterID, StateActive, StateFailed)
	if err != nil {
		return Run{}, err
	}
	nodes, err := m.nodesOf(ctx, p, c, true)
	if err != nil {
		return Run{}, err
	}
	rm := make([]kubedist.Node, len(serverIDs))
	for i, id := range serverIDs {
		rm[i] = kubedist.Node{ServerID: id}
	}
	plan, err := p.BuildRemove(nodes, rm)
	if err != nil {
		return Run{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	if plan, err = m.withDrains(plan); err != nil {
		return Run{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	return m.insertRun(ctx, c.ID, c.Name, c.Distribution, plan, runParams{ServerIDs: serverIDs}, nil, nil, a)
}

// PlanUpgrade plans an upgrade.
func (m *Manager) PlanUpgrade(ctx context.Context, clusterID uuid.UUID, target string, s StrategyInput, a Actor) (Run, error) {
	c, p, err := m.loadForChange(ctx, clusterID, StateActive)
	if err != nil {
		return Run{}, err
	}
	nodes, err := m.nodesOf(ctx, p, c, true)
	if err != nil {
		return Run{}, err
	}
	cfg, err := p.Config(c.RawConfig, true)
	if err != nil {
		return Run{}, err
	}
	if s.PauseBetweenSeconds < 0 || s.HealthWaitSeconds < 0 || s.HealthWaitSeconds > 24*3600 {
		return Run{}, invalidf("invalid rollout strategy")
	}
	rs := clustertypes.RolloutStrategy{BatchSize: s.BatchSize, MaxFailures: s.MaxFailures,
		PauseBetween: time.Duration(s.PauseBetweenSeconds) * time.Second}
	if s.HealthWaitSeconds > 0 {
		rs.HealthCheck = &clustertypes.HealthCheck{RequireOnline: true, Wait: time.Duration(s.HealthWaitSeconds) * time.Second}
	}
	plan, err := p.BuildUpgrade(cfg, nodes, target, rs)
	if err != nil {
		return Run{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	if plan, err = m.withDrains(plan); err != nil {
		return Run{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	return m.insertRun(ctx, c.ID, c.Name, c.Distribution, plan, runParams{TargetVersion: target, Strategy: &s}, nil, nil, a)
}

// PlanBackup plans a manual etcd snapshot (storage "local" or "s3").
func (m *Manager) PlanBackup(ctx context.Context, clusterID uuid.UUID, storage string, a Actor) (Run, error) {
	c, p, err := m.loadForChange(ctx, clusterID, StateActive)
	if err != nil {
		return Run{}, err
	}
	nodes, err := m.nodesOf(ctx, p, c, true)
	if err != nil {
		return Run{}, err
	}
	params := kubedist.SnapshotParams{Name: "manual", Storage: storage}
	switch storage {
	case kubedist.StorageLocal:
	case kubedist.StorageS3:
		if c.Config.EtcdSnapshots == nil || c.Config.EtcdSnapshots.S3 == nil || !c.S3Configured {
			return Run{}, preconditionf("the cluster has no S3 snapshot target")
		}
		t := *c.Config.EtcdSnapshots.S3
		params.S3 = &t
	default:
		return Run{}, invalidf("storage must be local or s3")
	}
	plan, err := p.BuildBackup(nodes, params)
	if err != nil {
		return Run{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	return m.insertRun(ctx, c.ID, c.Name, c.Distribution, plan, runParams{SnapshotName: params.Name, Storage: storage}, nil, nil, a)
}

// PlanRestore plans restoring a snapshot (destructive).
func (m *Manager) PlanRestore(ctx context.Context, clusterID, snapshotID uuid.UUID, a Actor) (Run, Snapshot, error) {
	c, p, err := m.loadForChange(ctx, clusterID, StateActive, StateFailed)
	if err != nil {
		return Run{}, Snapshot{}, err
	}
	row, err := m.q.ProvGetSnapshot(ctx, snapshotID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.K8sClusterID != clusterID) {
		return Run{}, Snapshot{}, fmt.Errorf("%w: snapshot", ErrNotFound)
	}
	if err != nil {
		return Run{}, Snapshot{}, err
	}
	snap := snapshotFromRow(row)
	src, err := kubedist.ParseSnapshotLocation(row.Location)
	if err != nil {
		return Run{}, snap, preconditionf("snapshot location: %s", err.Error())
	}
	if src.Storage == kubedist.StorageS3 && !c.S3Configured {
		return Run{}, snap, preconditionf("no S3 credentials stored for this cluster")
	}
	nodes, err := m.nodesOf(ctx, p, c, false)
	if err != nil {
		return Run{}, snap, err
	}
	plan, err := p.BuildRestore(nodes, src)
	if err != nil {
		return Run{}, snap, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	run, err := m.insertRun(ctx, c.ID, c.Name, c.Distribution, plan, runParams{SnapshotID: snapshotID}, nil, nil, a)
	return run, snap, err
}

func snapshotFromRow(r sqlc.EtcdSnapshot) Snapshot {
	return Snapshot{ID: r.ID, ClusterID: r.K8sClusterID, Name: r.Name, Location: r.Location, Storage: r.Storage, ServerID: r.ServerID,
		Size: r.Size, Kind: r.Kind, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt}
}

// runPayload is the payload of KindRun.
type runPayload struct {
	RunID uuid.UUID `json:"run_id"`
}

// Confirm confirms a planned run inside tx (commit it together with the
// audit entry): for create runs the k8s_clusters and k8s_provisioning rows
// are inserted, the steps stored and the job enqueued. op guards against
// confirming a plan of another operation.
func (m *Manager) Confirm(ctx context.Context, tx pgx.Tx, runID uuid.UUID, op kubedist.Operation, a Actor) (Run, error) {
	q := m.q.WithTx(tx)
	row, err := q.ProvGetRunForUpdate(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, fmt.Errorf("%w: plan", ErrNotFound)
	}
	if err != nil {
		return Run{}, err
	}
	run, err := decodeRun(row)
	if err != nil {
		return Run{}, err
	}
	switch {
	case run.Operation != op:
		return run, invalidf("the plan is a %s plan, not %s", run.Operation, op)
	case run.Status != RunPlanned:
		return run, preconditionf("the plan is %s", run.Status)
	case !m.now().Before(run.ExpiresAt):
		return run, preconditionf("the plan has expired; plan again")
	}
	if op == kubedist.OperationCreate {
		if err := m.confirmCreate(ctx, q, row, run); err != nil {
			return run, err
		}
	} else {
		pr, err := q.ProvGetProvisioning(ctx, run.ClusterID)
		if errors.Is(err, pgx.ErrNoRows) {
			return run, fmt.Errorf("%w: provisioned cluster", ErrNotFound)
		}
		if err != nil {
			return run, err
		}
		allowed := []string{StateActive}
		if op == kubedist.OperationRemove || op == kubedist.OperationRestore {
			allowed = append(allowed, StateFailed)
		}
		if !slices.Contains(allowed, pr.State) {
			return run, preconditionf("cluster is %s", pr.State)
		}
	}
	for i, s := range run.Plan.Steps {
		var sid uuid.NullUUID
		if id, err := uuid.Parse(s.ServerID); err == nil {
			sid = uuid.NullUUID{UUID: id, Valid: true}
		}
		if err := q.ProvInsertStep(ctx, sqlc.ProvInsertStepParams{RunID: run.ID, Idx: int32(i), Batch: int32(s.Batch),
			Kind: string(s.Kind), Name: clip(s.Name, 300), ServerID: sid}); err != nil {
			return run, err
		}
	}
	job, err := m.d.Jobs.Enqueue(ctx, tx, KindRun, runPayload{RunID: run.ID}, jobs.EnqueueOptions{
		DedupeKey: "k8s.provision:" + run.ClusterID.String(), CreatedBy: a.Username, CreatedByID: a.UserID,
		TargetKind: "k8s_cluster", TargetID: run.ClusterID.String()})
	var dup *jobs.DuplicateError
	if errors.As(err, &dup) {
		return run, fmt.Errorf("%w: another operation is running on this cluster", ErrConflict)
	}
	if err != nil {
		return run, err
	}
	queued, err := q.ProvQueueRun(ctx, sqlc.ProvQueueRunParams{ID: run.ID, JobID: uuid.NullUUID{UUID: job.ID, Valid: true}, ConfirmedBy: a.Username})
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		return run, fmt.Errorf("%w: another operation is running on this cluster", ErrConflict)
	case errors.Is(err, pgx.ErrNoRows):
		return run, preconditionf("the plan has expired; plan again")
	case err != nil:
		return run, err
	}
	return decodeRun(queued)
}

func (m *Manager) confirmCreate(ctx context.Context, q *sqlc.Queries, row sqlc.K8sProvisioningRun, run Run) error {
	var params runParams
	if err := json.Unmarshal(row.Params, &params); err != nil {
		return err
	}
	if taken, err := q.ProvClusterNameTaken(ctx, run.ClusterName); err != nil {
		return err
	} else if taken {
		return fmt.Errorf("%w: a Kubernetes cluster named %q exists", ErrConflict, run.ClusterName)
	}
	ids := make([]uuid.UUID, len(params.Members))
	var initID uuid.NullUUID
	for i, x := range params.Members {
		ids[i] = x.ServerID
		if !initID.Valid && x.Role == kubedist.RoleControlPlane {
			initID = uuid.NullUUID{UUID: x.ServerID, Valid: true}
		}
	}
	rows, err := q.ProvServerMemberships(ctx, ids)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		return preconditionf("server %s became a Kubernetes node in the meantime; plan again", rows[0].ServerID)
	}
	var cfg kubedist.ClusterConfig
	if err := json.Unmarshal(row.Spec, &cfg); err != nil {
		return err
	}
	if _, err := q.ProvInsertK8sCluster(ctx, sqlc.ProvInsertK8sClusterParams{ID: run.ClusterID, Name: run.ClusterName,
		Distribution: run.Distribution, Version: cfg.Version, AgentMode: cfg.AgentMode, Config: row.Spec,
		CreatedBy: row.CreatedByUserID}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("%w: a Kubernetes cluster named %q exists", ErrConflict, run.ClusterName)
		}
		return err
	}
	// Move the S3 credentials from the run to the cluster (other AAD).
	var enc []byte
	if len(row.SecretsEnc) > 0 {
		raw, err := m.d.Sealer.Open(row.SecretsEnc, runAAD(run.ID))
		if err != nil {
			return fmt.Errorf("decrypt plan secrets: %w", err)
		}
		if enc, err = m.d.Sealer.Seal(raw, clusterAAD(run.ClusterID)); err != nil {
			return err
		}
	}
	if _, err := q.ProvInsertProvisioning(ctx, sqlc.ProvInsertProvisioningParams{ClusterID: run.ClusterID, Distribution: run.Distribution,
		Spec: row.Spec, SecretsEnc: enc, InitServerID: initID, CreatedBy: run.CreatedBy}); err != nil {
		return err
	}
	return q.ProvClearRunSecrets(ctx, run.ID)
}

// GetRun returns a run with its steps.
func (m *Manager) GetRun(ctx context.Context, id uuid.UUID) (Run, error) {
	row, err := m.q.ProvGetRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, fmt.Errorf("%w: run", ErrNotFound)
	}
	if err != nil {
		return Run{}, err
	}
	run, err := decodeRun(row)
	if err != nil {
		return run, err
	}
	steps, err := m.q.ProvListSteps(ctx, id)
	if err != nil {
		return run, err
	}
	byIdx := map[int]sqlc.K8sProvisioningStep{}
	for _, s := range steps {
		byIdx[int(s.Idx)] = s
	}
	for i, s := range run.Plan.Steps {
		st := StepState{Step: s, Index: i, Status: StepPending}
		if r, ok := byIdx[i]; ok {
			st.Status, st.Message, st.Error, st.StartedAt, st.FinishedAt = r.Status, r.Message, r.Error, r.StartedAt, r.FinishedAt
		}
		run.Steps = append(run.Steps, st)
	}
	return run, nil
}

// ListRuns lists runs (newest first), optionally of one cluster.
func (m *Manager) ListRuns(ctx context.Context, clusterID uuid.NullUUID, limit int) ([]Run, error) {
	rows, err := m.q.ProvListRuns(ctx, sqlc.ProvListRunsParams{ClusterID: clusterID, MaxRows: int32(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Run, 0, len(rows))
	for _, r := range rows {
		run, err := decodeRun(r)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, nil
}

// ListSnapshots lists the snapshot records of a cluster (newest first).
func (m *Manager) ListSnapshots(ctx context.Context, clusterID uuid.UUID, limit int) ([]Snapshot, error) {
	if _, err := m.GetCluster(ctx, clusterID); err != nil {
		return nil, err
	}
	rows, err := m.q.ProvListSnapshots(ctx, sqlc.ProvListSnapshotsParams{K8sClusterID: clusterID, MaxRows: int32(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Snapshot, len(rows))
	for i, r := range rows {
		out[i] = snapshotFromRow(r)
	}
	return out, nil
}

// Register registers the job kinds (KindRun, KindSweep).
func (m *Manager) Register(r JobRegistrar) error {
	// A run must not be repeated blindly after a crash (installs, restores):
	// lease expiry fails the job; the sweeper fails the run.
	if err := r.Register(KindRun, m.handleRun, jobs.KindOptions{MaxAttempts: 1, Timeout: m.cfg.RunTimeout.Duration,
		OnLeaseExpiry: jobs.LeaseFail}); err != nil {
		return err
	}
	return r.Register(KindSweep, m.handleSweep, jobs.KindOptions{MaxAttempts: 1, Timeout: m.cfg.SweepInterval.Duration + time.Minute,
		OnLeaseExpiry: jobs.LeaseRequeue})
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
