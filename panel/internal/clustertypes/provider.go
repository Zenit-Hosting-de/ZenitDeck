// Package clustertypes is the build-time plugin interface for cluster types
// (docs/ARCHITECTURE.md 8): a Provider plans the operations of its cluster
// type (create, join, remove, upgrade, backup, restore) as workflow steps and
// reports the cluster status. Providers are compiled in and registered in a
// Registry; there are no Go plugin .so files.
//
// Phase 1 step 5 implements the "generic" type (logical clusters): it only
// implements Status (and drift, via panel/internal/drift); creating, joining
// and removing are pure database operations, so its Plan* methods return
// plans of panel-internal steps without agent actions. k3s/rke2 (Phase 2) and
// proxmox/ceph/ha-* (Phase 3) implement the remaining operations.
package clustertypes

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Provider implements one cluster type.
type Provider interface {
	Type() string               // "generic", "k3s", "rke2", "proxmox", "ceph", …
	Capabilities() Capabilities // which operations are supported
	ConfigSchema() []byte       // JSON schema of the type configuration (for the UI wizard)

	Preflight(ctx context.Context, spec Spec, members []Member) (PreflightReport, error)
	PlanCreate(ctx context.Context, spec Spec, members []Member) (Plan, error)
	PlanJoin(ctx context.Context, c Cluster, add []Member) (Plan, error)
	PlanRemove(ctx context.Context, c Cluster, remove []Member) (Plan, error)
	PlanUpgrade(ctx context.Context, c Cluster, target string, s RolloutStrategy) (Plan, error)
	PlanBackup(ctx context.Context, c Cluster, target BackupTarget) (Plan, error)
	PlanRestore(ctx context.Context, c Cluster, backup BackupRef) (Plan, error)

	Status(ctx context.Context, c Cluster) (Status, error)
}

// ConfigValidator is optionally implemented by providers that validate (and
// normalize) their type configuration beyond the JSON schema.
type ConfigValidator interface {
	ValidateConfig(cfg json.RawMessage) (json.RawMessage, error)
}

// ErrUnsupported is returned by Plan* methods the type does not implement.
var ErrUnsupported = errors.New("operation not supported by this cluster type")

// Capabilities lists the supported operations.
type Capabilities struct {
	Create  bool
	Join    bool
	Remove  bool
	Upgrade bool
	Backup  bool
	Restore bool
	Status  bool
	// Drift: shared configuration items with drift detection.
	Drift bool
	// Members may belong to other clusters of any type at the same time.
	SharedMembers bool
}

// List returns the capability names (for the API).
func (c Capabilities) List() []string {
	var out []string
	for _, e := range []struct {
		ok   bool
		name string
	}{
		{c.Create, "create"}, {c.Join, "join"}, {c.Remove, "remove"}, {c.Upgrade, "upgrade"},
		{c.Backup, "backup"}, {c.Restore, "restore"}, {c.Status, "status"}, {c.Drift, "drift"},
		{c.SharedMembers, "shared_members"},
	} {
		if e.ok {
			out = append(out, e.name)
		}
	}
	return out
}

// Spec describes a cluster to be created.
type Spec struct {
	Name        string
	Type        string
	Description string
	// Config is the type configuration (validated against ConfigSchema).
	Config json.RawMessage
}

// Member is a server in a cluster.
type Member struct {
	ServerID string
	Role     string // type specific, e.g. "control-plane", "worker", "etcd", "osd"
	// Roles are the free-form roles of a logical (generic) cluster member.
	Roles []string
	Facts ServerFacts // OS, resources, ports, time sync, swap … (from the agent inventory)
}

// ServerFacts are the facts about a member known to the panel.
type ServerFacts struct {
	Name          string
	OS            string
	Kernel        string
	Arch          string
	CPUCount      int
	MemoryBytes   uint64
	Online        bool
	InMaintenance bool
	// AlertsFiring is the number of firing alerts of the server.
	AlertsFiring int
	// DriftedItems is the number of configuration items out of sync (last check).
	DriftedItems int
	// DriftErrors is the number of items whose last observation failed.
	DriftErrors int
}

// PreflightCheck is one result of Preflight.
type PreflightCheck struct {
	Name     string
	ServerID string // empty = cluster wide
	OK       bool
	// Blocking checks prevent the operation; others are warnings.
	Blocking bool
	Message  string
}

// PreflightReport is the result of Preflight.
type PreflightReport struct {
	Checks []PreflightCheck
}

// OK reports whether no blocking check failed.
func (r PreflightReport) OK() bool {
	for _, c := range r.Checks {
		if !c.OK && c.Blocking {
			return false
		}
	}
	return true
}

// Plan is the result of planning an operation; the workflow engine executes
// its steps after confirmation.
type Plan struct {
	Summary     string
	Steps       []Step // executed by the workflow engine
	Warnings    []string
	Destructive bool // enforces confirmation by name
}

// StepTargetKind is what a step operates on.
type StepTargetKind string

// Step target kinds.
const (
	TargetServer     StepTargetKind = "server"
	TargetK8sCluster StepTargetKind = "k8s_cluster"
	TargetPanel      StepTargetKind = "panel" // panel internal (database) operation
)

// StepTarget names the target of a step.
type StepTarget struct {
	Kind StepTargetKind
	ID   string
}

// Step is one step of a plan. Steps with the same Batch run in parallel.
type Step struct {
	Name        string
	Batch       int        // same batch number = parallel
	Target      StepTarget // server, Kubernetes cluster or panel internal
	Action      *agentv1.ActionEnvelope
	K8sOp       *K8sOperation
	HealthCheck *HealthCheck
	// Internal is a panel internal operation (Target.Kind == TargetPanel).
	Internal *InternalOp
}

// K8sOperation is a Kubernetes operation step (Phase 2: cordon, drain,
// uncordon, wait-node-ready).
type K8sOperation struct {
	Op   string
	Node string
	// Timeout of the operation (e.g. drain).
	Timeout time.Duration
}

// InternalOp is a database operation of the panel.
type InternalOp struct {
	// Op: "create_cluster", "add_member", "remove_member".
	Op       string
	ServerID string
	Roles    []string
}

// HealthCheck is run after a step / batch.
type HealthCheck struct {
	RequireOnline bool
	UnitsActive   []string
	MaxCPUPercent *float64
	Wait          time.Duration
}

// RolloutStrategy controls staged execution.
type RolloutStrategy struct {
	BatchSize    int
	MaxFailures  int
	PauseBetween time.Duration
	HealthCheck  *HealthCheck
}

// Cluster is an existing cluster.
type Cluster struct {
	ID      string
	Name    string
	Type    string
	Config  json.RawMessage
	Members []Member
}

// BackupTarget is where a backup goes (Phase 2: etcd snapshots to S3).
type BackupTarget struct {
	Kind     string
	Location string
}

// BackupRef identifies a backup.
type BackupRef struct {
	ID       string
	Location string
}

// State is the aggregated cluster state.
type State string

// States.
const (
	StateHealthy  State = "healthy"
	StateDegraded State = "degraded"
	StateCritical State = "critical"
	StateEmpty    State = "empty"
	StateUnknown  State = "unknown"
)

// MemberStatus is the status of one member.
type MemberStatus struct {
	ServerID string
	Healthy  bool
	Reasons  []string
}

// Status is the cluster status reported by a provider.
type Status struct {
	State   State
	Reasons []string
	Members []MemberStatus
}
