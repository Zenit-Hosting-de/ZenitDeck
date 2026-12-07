package kubedist

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

// Operation is a planned cluster operation (k8s_provisioning_runs.operation).
type Operation string

// Operations.
const (
	OperationCreate  Operation = "create"
	OperationJoin    Operation = "join"
	OperationRemove  Operation = "remove"
	OperationUpgrade Operation = "upgrade"
	OperationBackup  Operation = "backup"
	OperationRestore Operation = "restore"
)

// StepKind is the kind of a plan step.
type StepKind string

// Step kinds.
const (
	// StepAgent runs Op on ServerID.
	StepAgent StepKind = "agent"
	// StepWaitReady polls OpNodeStatus on ServerID until the node is Ready
	// (LocalStatus.Ready: installed, unit active, API server ready on
	// control-plane servers) or the timeout passes (health check,
	// ARCHITECTURE 7).
	StepWaitReady StepKind = "wait_ready"
	// StepBootstrap renders the cluster agent manifest (ManifestRenderer) and
	// applies it with OpApplyBootstrapManifest on ServerID.
	StepBootstrap StepKind = "bootstrap"
	// StepDeleteNode deletes the Kubernetes node object NodeName through the
	// Kubernetes API of the cluster (panel/internal/k8s tunnel); k3s/RKE2
	// remove the etcd member of a deleted server node.
	StepDeleteNode StepKind = "delete_node"
	// StepMembershipAdd / StepMembershipRemove change k8s_memberships (panel).
	StepMembershipAdd    StepKind = "membership_add"
	StepMembershipRemove StepKind = "membership_remove"
	// StepFinalize updates the provisioning state (panel): cluster active,
	// version after an upgrade.
	StepFinalize StepKind = "finalize"
)

// Step is one step of a plan. Steps with the same Batch run in parallel;
// batches run in ascending order.
type Step struct {
	Name     string   `json:"name"`
	Batch    int      `json:"batch"`
	Kind     StepKind `json:"kind"`
	ServerID string   `json:"server_id,omitempty"`
	Op       *NodeOp  `json:"op,omitempty"`
	// Role and NodeName of the node concerned (wait, delete, memberships).
	Role     string `json:"role,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	// TimeoutSeconds bounds the step (0 = executor default).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Tolerable failures count against Plan.MaxFailures instead of stopping
	// the run (worker batches of an upgrade, worker checks after a restore).
	Tolerable bool `json:"tolerable,omitempty"`
	// PauseAfterSeconds pauses after the batch of this step.
	PauseAfterSeconds int `json:"pause_after_seconds,omitempty"`
}

// Plan is a planned operation of a k3s/RKE2 cluster.
type Plan struct {
	Operation     Operation `json:"operation"`
	Type          string    `json:"type"`
	Summary       string    `json:"summary"`
	Warnings      []string  `json:"warnings,omitempty"`
	Destructive   bool      `json:"destructive"`
	MaxFailures   int       `json:"max_failures,omitempty"`
	TargetVersion string    `json:"target_version,omitempty"`
	Steps         []Step    `json:"steps"`
}

// Batches returns the number of batches.
func (p Plan) Batches() int {
	n := 0
	for _, s := range p.Steps {
		n = max(n, s.Batch)
	}
	return n
}

// Node is a (planned) cluster node.
type Node struct {
	ServerID   uuid.UUID
	ServerName string
	Role       string
	NodeName   string
}

// NodesFromMembers converts and validates members: valid server ids, roles
// control-plane|worker, node names derived from the server names, no
// duplicates. For existing clusters the first control-plane member must be
// the init server (the one the other servers joined; restores run there).
func NodesFromMembers(members []clustertypes.Member) ([]Node, error) {
	out := make([]Node, 0, len(members))
	seenID := map[uuid.UUID]bool{}
	seenName := map[string]bool{}
	for _, m := range members {
		id, err := uuid.Parse(m.ServerID)
		if err != nil || id == uuid.Nil {
			return nil, fmt.Errorf("invalid server id %q", truncate(m.ServerID, 40))
		}
		if seenID[id] {
			return nil, fmt.Errorf("server %s listed twice", id)
		}
		seenID[id] = true
		if m.Role != RoleControlPlane && m.Role != RoleWorker {
			return nil, fmt.Errorf("role of %s must be %s or %s", serverLabel(m), RoleControlPlane, RoleWorker)
		}
		nn, err := NodeName(m.Facts.Name)
		if err != nil {
			return nil, err
		}
		if seenName[nn] {
			return nil, fmt.Errorf("node name %s used twice", nn)
		}
		seenName[nn] = true
		out = append(out, Node{ServerID: id, ServerName: m.Facts.Name, Role: m.Role, NodeName: nn})
	}
	return out, nil
}

func serverLabel(m clustertypes.Member) string {
	if m.Facts.Name != "" {
		return truncate(m.Facts.Name, 64)
	}
	return truncate(m.ServerID, 40)
}

func split(nodes []Node) (cps, workers []Node) {
	for _, n := range nodes {
		if n.Role == RoleControlPlane {
			cps = append(cps, n)
		} else {
			workers = append(workers, n)
		}
	}
	return cps, workers
}

func secs(d time.Duration) int { return int(d / time.Second) }

// planner builds plans; batch numbers start at 1.
type planner struct {
	d     Distribution
	o     Options
	plan  Plan
	batch int
}

func (p *Provider) newPlanner(op Operation) *planner {
	return &planner{d: p.dist, o: p.opts, plan: Plan{Operation: op, Type: p.dist.Name}}
}

// next starts a new batch.
func (b *planner) next() { b.batch++ }

func (b *planner) add(s Step) {
	if s.Batch == 0 {
		s.Batch = b.batch
	}
	b.plan.Steps = append(b.plan.Steps, s)
}

func (b *planner) op(kind OpKind) *NodeOp {
	return &NodeOp{Kind: kind, Distribution: b.d.Name}
}

func (b *planner) agent(name string, n Node, op *NodeOp, timeout time.Duration) Step {
	return Step{Name: name, Kind: StepAgent, ServerID: n.ServerID.String(), Op: op, Role: n.Role, NodeName: n.NodeName,
		TimeoutSeconds: secs(timeout)}
}

// waitBatch adds one batch with a health check per node (parallel).
func (b *planner) waitBatch(timeout time.Duration, tolerable bool, pause int, nodes ...Node) {
	if len(nodes) == 0 {
		return
	}
	b.next()
	for i, n := range nodes {
		s := Step{Name: "wait until " + n.NodeName + " is Ready", Kind: StepWaitReady, ServerID: n.ServerID.String(),
			Role: n.Role, NodeName: n.NodeName, TimeoutSeconds: secs(timeout), Tolerable: tolerable}
		if i == len(nodes)-1 {
			s.PauseAfterSeconds = pause
		}
		b.add(s)
	}
}

func (b *planner) install(cfg ClusterConfig, n Node, init bool, join Node) Step {
	op := b.op(OpInstall)
	op.Version, op.Role, op.NodeName, op.ClusterInit = cfg.Version, n.Role, n.NodeName, init
	if !init {
		if cfg.ServerURL != "" {
			op.ServerURL = cfg.ServerURL
		} else {
			op.JoinServerID = join.ServerID.String() // address resolved at run time
		}
	}
	if n.Role == RoleControlPlane {
		op.Install = installConfig(cfg)
	}
	what := "agent"
	if n.Role == RoleControlPlane {
		what = "server"
	}
	name := fmt.Sprintf("install %s %s %s on %s", b.d.Name, what, cfg.Version, n.NodeName)
	if init {
		name += " (cluster-init)"
	} else {
		name += " (join)"
	}
	return b.agent(name, n, op, b.o.InstallTimeout)
}

func installConfig(c ClusterConfig) *InstallConfig {
	ic := &InstallConfig{CNI: c.CNI, ClusterCIDR: c.ClusterCIDR, ServiceCIDR: c.ServiceCIDR, ClusterDNS: c.ClusterDNS,
		Ingress: c.Ingress, StorageClass: c.StorageClass, TLSSANs: slices.Clone(c.TLSSANs),
		SecretsEncryption: c.SecretsEncryption == nil || *c.SecretsEncryption}
	if c.EtcdSnapshots != nil {
		e := *c.EtcdSnapshots
		if e.S3 != nil {
			s3 := *e.S3
			e.S3 = &s3
		}
		ic.Etcd = &e
	}
	return ic
}

func (b *planner) memberships(kind StepKind, nodes []Node) {
	if len(nodes) == 0 {
		return
	}
	b.next()
	for _, n := range nodes {
		verb := "add membership"
		if kind == StepMembershipRemove {
			verb = "remove membership"
		}
		b.add(Step{Name: fmt.Sprintf("%s %s (%s)", verb, n.NodeName, n.Role), Kind: kind,
			ServerID: n.ServerID.String(), Role: n.Role, NodeName: n.NodeName})
	}
}

func (b *planner) finalize(name string) {
	b.next()
	b.add(Step{Name: name, Kind: StepFinalize})
}

// done validates every op of the plan (defense in depth).
func (b *planner) done() (Plan, error) {
	for _, s := range b.plan.Steps {
		if s.Op != nil {
			if err := s.Op.Validate(); err != nil {
				return Plan{}, fmt.Errorf("step %q: %w", s.Name, err)
			}
		}
	}
	return b.plan, nil
}

// BuildCreate plans the creation of a cluster (ARCHITECTURE 8.1). cfg must be
// normalized; nodes come from NodesFromMembers, the first control-plane node
// becomes the init server.
func (p *Provider) BuildCreate(cfg ClusterConfig, nodes []Node) (Plan, error) {
	if err := p.checkSize(len(nodes)); err != nil {
		return Plan{}, err
	}
	cps, workers := split(nodes)
	if len(cps) == 0 {
		return Plan{}, errors.New("at least one control-plane server is required")
	}
	b := p.newPlanner(OperationCreate)
	b.plan.TargetVersion = cfg.Version
	b.plan.Summary = fmt.Sprintf("Create %s cluster %s with %d control-plane server(s) and %d worker(s)",
		p.dist.Name, cfg.Version, len(cps), len(workers))
	b.plan.Warnings = quorumWarnings(len(cps))
	first := cps[0]

	b.next()
	b.add(b.install(cfg, first, true, Node{}))
	b.waitBatch(b.o.NodeReadyTimeout, false, 0, first)
	b.next()
	b.add(b.agent("read join token from "+first.NodeName+" (stored encrypted)", first, b.op(OpReadJoinToken), b.o.ActionTimeout))
	// Further servers one by one: etcd membership changes are serialized.
	for _, n := range cps[1:] {
		b.next()
		b.add(b.install(cfg, n, false, first))
		b.waitBatch(b.o.NodeReadyTimeout, false, 0, n)
	}
	if len(workers) > 0 {
		b.next()
		for _, n := range workers {
			b.add(b.install(cfg, n, false, first))
		}
		b.waitBatch(b.o.NodeReadyTimeout, false, 0, workers...)
	}
	b.next()
	b.add(Step{Name: "install the ZenitDeck cluster agent (" + cfg.AgentMode + ") via " + first.NodeName, Kind: StepBootstrap,
		ServerID: first.ServerID.String(), Role: first.Role, NodeName: first.NodeName, TimeoutSeconds: secs(b.o.BootstrapTimeout)})
	b.memberships(StepMembershipAdd, nodes)
	b.finalize("mark cluster active")
	return b.done()
}

// BuildJoin plans adding nodes to a cluster. existing are the current nodes,
// the primary (first reachable control-plane server) first.
func (p *Provider) BuildJoin(cfg ClusterConfig, existing, add []Node) (Plan, error) {
	if len(add) == 0 {
		return Plan{}, errors.New("no nodes to join")
	}
	if err := p.checkSize(len(existing) + len(add)); err != nil {
		return Plan{}, err
	}
	if err := disjoint(existing, add); err != nil {
		return Plan{}, err
	}
	primary, err := primaryOf(existing, nil)
	if err != nil {
		return Plan{}, err
	}
	excps, _ := split(existing)
	cps, workers := split(add)
	b := p.newPlanner(OperationJoin)
	b.plan.Summary = fmt.Sprintf("Join %d control-plane server(s) and %d worker(s) to the %s cluster (%s)",
		len(cps), len(workers), p.dist.Name, cfg.Version)
	b.plan.Warnings = quorumWarnings(len(excps) + len(cps))
	for _, n := range cps {
		b.next()
		b.add(b.install(cfg, n, false, primary))
		b.waitBatch(b.o.NodeReadyTimeout, false, 0, n)
	}
	if len(workers) > 0 {
		b.next()
		for _, n := range workers {
			b.add(b.install(cfg, n, false, primary))
		}
		b.waitBatch(b.o.NodeReadyTimeout, false, 0, workers...)
	}
	b.memberships(StepMembershipAdd, add)
	return b.done()
}

// BuildRemove plans removing nodes (destructive). Draining is not part of
// this plan (node management): the plan carries a warning.
func (p *Provider) BuildRemove(existing, remove []Node) (Plan, error) {
	if len(remove) == 0 {
		return Plan{}, errors.New("no nodes to remove")
	}
	byID := map[uuid.UUID]Node{}
	for _, n := range existing {
		byID[n.ServerID] = n
	}
	rm := make([]Node, 0, len(remove))
	gone := map[uuid.UUID]bool{}
	for _, r := range remove {
		n, ok := byID[r.ServerID]
		if !ok {
			return Plan{}, fmt.Errorf("server %s is not a node of this cluster", r.ServerID)
		}
		if gone[r.ServerID] {
			return Plan{}, fmt.Errorf("server %s listed twice", r.ServerID)
		}
		gone[r.ServerID] = true
		rm = append(rm, n)
	}
	if _, err := primaryOf(existing, gone); err != nil {
		return Plan{}, errors.New("at least one control-plane server must remain; delete the cluster instead")
	}
	excps, _ := split(existing)
	cps, workers := split(rm)
	b := p.newPlanner(OperationRemove)
	b.plan.Destructive = true
	b.plan.Summary = fmt.Sprintf("Remove %d control-plane server(s) and %d worker(s) from the %s cluster", len(cps), len(workers), p.dist.Name)
	b.plan.Warnings = append([]string{"The nodes are not drained: cordon and drain them first, workloads on them are terminated."},
		quorumWarnings(len(excps)-len(cps))...)
	if len(excps) == 2 && len(cps) == 1 {
		b.plan.Warnings = append(b.plan.Warnings, "Removing one of two control-plane servers: etcd needs both until the member is removed; keep both reachable.")
	}
	uninstall := func(n Node) Step {
		op := b.op(OpUninstall)
		op.Role, op.NodeName = n.Role, n.NodeName
		return b.agent("uninstall "+p.dist.Name+" on "+n.NodeName, n, op, b.o.UninstallTimeout)
	}
	deleteNode := func(n Node, what string) Step {
		return Step{Name: "delete node " + n.NodeName + what, Kind: StepDeleteNode, ServerID: n.ServerID.String(),
			Role: n.Role, NodeName: n.NodeName, TimeoutSeconds: secs(b.o.ActionTimeout)}
	}
	// Control-plane servers one by one: delete the node object first (the
	// distribution removes the etcd member while the quorum is intact), then
	// uninstall.
	for _, n := range cps {
		b.next()
		b.add(deleteNode(n, " (removes the etcd member)"))
		b.next()
		b.add(uninstall(n))
	}
	// Workers: uninstall first (a running kubelet would register the node
	// again), then delete the node objects.
	if len(workers) > 0 {
		b.next()
		for _, n := range workers {
			b.add(uninstall(n))
		}
		b.next()
		for _, n := range workers {
			b.add(deleteNode(n, ""))
		}
	}
	b.memberships(StepMembershipRemove, rm)
	return b.done()
}

// BuildUpgrade plans an upgrade: safety snapshot, control-plane servers one
// by one, workers in batches of the strategy, health check (NodeStatus)
// after every batch.
func (p *Provider) BuildUpgrade(cfg ClusterConfig, nodes []Node, target string, s clustertypes.RolloutStrategy) (Plan, error) {
	cur, err := p.dist.ParseVersion(cfg.Version)
	if err != nil {
		return Plan{}, err
	}
	tv, err := p.dist.ParseVersion(target)
	if err != nil {
		return Plan{}, err
	}
	if !slices.Contains(p.opts.Versions, target) {
		return Plan{}, fmt.Errorf("version %s is not allowed by the panel configuration", target)
	}
	if tv.Compare(cur) <= 0 {
		return Plan{}, fmt.Errorf("target %s must be newer than the current version %s (no downgrades)", target, cfg.Version)
	}
	if tv.Minor > cur.Minor+1 {
		return Plan{}, fmt.Errorf("upgrade one minor version at a time (current %s, target %s)", cfg.Version, target)
	}
	if s.BatchSize < 1 || s.BatchSize > 100 {
		return Plan{}, errors.New("batch_size must be between 1 and 100")
	}
	if s.MaxFailures < 0 || s.MaxFailures > len(nodes) || s.PauseBetween < 0 || s.PauseBetween > 24*time.Hour {
		return Plan{}, errors.New("invalid rollout strategy")
	}
	primary, err := primaryOf(nodes, nil)
	if err != nil {
		return Plan{}, err
	}
	cps, workers := split(nodes)
	b := p.newPlanner(OperationUpgrade)
	b.plan.TargetVersion, b.plan.MaxFailures = target, s.MaxFailures
	b.plan.Summary = fmt.Sprintf("Upgrade %s from %s to %s: %d control-plane server(s) one by one, %d worker(s) in batches of %d",
		p.dist.Name, cfg.Version, target, len(cps), len(workers), s.BatchSize)
	if len(cps) == 1 {
		b.plan.Warnings = append(b.plan.Warnings, "Single control-plane server: the Kubernetes API is unavailable while it restarts.")
	}
	b.plan.Warnings = append(b.plan.Warnings, "Nodes are upgraded in place without drain; pods restart with the kubelet.")
	ready := b.o.NodeReadyTimeout
	if s.HealthCheck != nil && s.HealthCheck.Wait > 0 {
		ready = s.HealthCheck.Wait
	}
	pause := secs(s.PauseBetween)

	b.next()
	snap := b.op(OpEtcdSnapshot)
	snap.Snapshot = &SnapshotParams{Name: "pre-upgrade", Storage: StorageLocal}
	b.add(b.agent("etcd snapshot before the upgrade on "+primary.NodeName, primary, snap, b.o.SnapshotTimeout))
	upgrade := func(n Node) Step {
		op := b.op(OpUpgrade)
		op.Version, op.Role, op.NodeName = target, n.Role, n.NodeName
		return b.agent(fmt.Sprintf("upgrade %s on %s to %s", p.dist.Name, n.NodeName, target), n, op, b.o.UpgradeTimeout)
	}
	for i, n := range cps {
		b.next()
		b.add(upgrade(n))
		pauseAfter := 0
		if i == len(cps)-1 && len(workers) > 0 {
			pauseAfter = pause
		}
		b.waitBatch(ready, false, pauseAfter, n)
	}
	for start := 0; start < len(workers); start += s.BatchSize {
		chunk := workers[start:min(start+s.BatchSize, len(workers))]
		b.next()
		for _, n := range chunk {
			st := upgrade(n)
			st.Tolerable = true
			b.add(st)
		}
		pauseAfter := 0
		if start+s.BatchSize < len(workers) {
			pauseAfter = pause
		}
		b.waitBatch(ready, true, pauseAfter, chunk...)
	}
	b.finalize("record version " + target)
	return b.done()
}

// BuildBackup plans one on-demand etcd snapshot on the primary.
func (p *Provider) BuildBackup(nodes []Node, params SnapshotParams) (Plan, error) {
	primary, err := primaryOf(nodes, nil)
	if err != nil {
		return Plan{}, err
	}
	b := p.newPlanner(OperationBackup)
	b.plan.Summary = fmt.Sprintf("etcd snapshot %q (%s) on %s", params.Name, params.Storage, primary.NodeName)
	op := b.op(OpEtcdSnapshot)
	ps := params
	op.Snapshot = &ps
	b.next()
	b.add(b.agent("etcd snapshot on "+primary.NodeName, primary, op, b.o.SnapshotTimeout))
	return b.done()
}

// RestoreSource names the snapshot to restore.
type RestoreSource struct {
	// ServerID holds a local snapshot; uuid.Nil for S3.
	ServerID uuid.UUID
	Storage  string
	// Snapshot is the file / object name.
	Snapshot string
	S3       *S3Target
}

// BuildRestore plans an etcd restore (destructive). nodes must list the init
// server as first control-plane node: the other servers rejoin it with their
// existing configuration, so the restore runs there. Local snapshots must
// therefore be stored on the init server.
func (p *Provider) BuildRestore(nodes []Node, src RestoreSource) (Plan, error) {
	cps, workers := split(nodes)
	if len(cps) == 0 {
		return Plan{}, errors.New("the cluster has no control-plane server")
	}
	target := cps[0]
	if src.Storage == StorageLocal && src.ServerID != target.ServerID {
		if !slices.ContainsFunc(nodes, func(n Node) bool { return n.ServerID == src.ServerID }) {
			return Plan{}, errors.New("the snapshot is stored on a server that is no node of this cluster")
		}
		return Plan{}, fmt.Errorf("local snapshots can only be restored on the init server %s (the other servers rejoin it); use a snapshot taken there or an S3 snapshot", target.NodeName)
	}
	b := p.newPlanner(OperationRestore)
	b.plan.Destructive = true
	b.plan.Summary = fmt.Sprintf("Restore the %s cluster from etcd snapshot %s on %s", p.dist.Name, src.Snapshot, target.NodeName)
	b.plan.Warnings = []string{
		"All cluster changes made after the snapshot are lost.",
		"The Kubernetes API is unavailable until the restore has finished.",
		"Workers keep running and reconnect; workloads are reconciled to the snapshot state.",
	}
	b.plan.MaxFailures = len(workers)

	b.next()
	for _, n := range cps {
		op := b.op(OpStop)
		op.Role, op.NodeName = n.Role, n.NodeName
		b.add(b.agent("stop "+p.dist.Name+" on "+n.NodeName, n, op, b.o.ActionTimeout))
	}
	b.next()
	ro := b.op(OpEtcdRestore)
	ro.NodeName, ro.Role = target.NodeName, target.Role
	ro.Restore = &RestoreParams{Storage: src.Storage, Snapshot: src.Snapshot, S3: src.S3}
	b.add(b.agent("restore etcd snapshot on "+target.NodeName, target, ro, b.o.RestoreTimeout))
	b.next()
	start := b.op(OpStart)
	start.Role, start.NodeName = target.Role, target.NodeName
	b.add(b.agent("start "+p.dist.Name+" on "+target.NodeName, target, start, b.o.ActionTimeout))
	b.waitBatch(b.o.NodeReadyTimeout, false, 0, target)
	for _, n := range cps[1:] {
		b.next()
		op := b.op(OpRejoin)
		op.Role, op.NodeName = n.Role, n.NodeName
		b.add(b.agent("move local etcd data aside and rejoin "+n.NodeName, n, op, b.o.InstallTimeout))
		b.waitBatch(b.o.NodeReadyTimeout, false, 0, n)
	}
	b.waitBatch(b.o.NodeReadyTimeout, true, 0, workers...)
	b.finalize("mark cluster active")
	return b.done()
}

func (p *Provider) checkSize(n int) error {
	if n > p.opts.MaxNodes {
		return fmt.Errorf("at most %d nodes per cluster", p.opts.MaxNodes)
	}
	return nil
}

func disjoint(existing, add []Node) error {
	ids := map[uuid.UUID]bool{}
	names := map[string]bool{}
	for _, n := range existing {
		ids[n.ServerID], names[n.NodeName] = true, true
	}
	for _, n := range add {
		if ids[n.ServerID] {
			return fmt.Errorf("server %s is already a node of this cluster", n.NodeName)
		}
		if names[n.NodeName] {
			return fmt.Errorf("node name %s is already used in this cluster", n.NodeName)
		}
	}
	return nil
}

// primaryOf returns the first control-plane node not in excluded.
func primaryOf(nodes []Node, excluded map[uuid.UUID]bool) (Node, error) {
	for _, n := range nodes {
		if n.Role == RoleControlPlane && !excluded[n.ServerID] {
			return n, nil
		}
	}
	return Node{}, errors.New("the cluster has no control-plane server")
}

func quorumWarnings(cps int) []string {
	if cps > 1 && cps%2 == 0 {
		return []string{fmt.Sprintf("%d control-plane servers: an even number does not improve etcd fault tolerance; use an odd number.", cps)}
	}
	return nil
}
