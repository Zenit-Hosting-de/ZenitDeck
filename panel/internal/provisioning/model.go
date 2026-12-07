// Package provisioning stores, confirms and executes the plans of the k3s and
// RKE2 cluster types (panel/internal/clustertypes/kubedist), owns their
// secrets and the etcd snapshot records (docs/ARCHITECTURE.md 4.3, 6.2, 7, 8.1;
// migration 00013_k8s_provisioning.sql).
//
//   - Plan* validates the input, builds a kubedist.Plan and stores it as a
//     run with status "planned" (expires after Config.PlanTTL). S3 credentials
//     given with a create request are stored encrypted with the run.
//   - Confirm (in the caller's transaction, together with the audit entry)
//     inserts the k8s_clusters/k8s_provisioning rows of a create run, the
//     steps, and enqueues the job "k8s.provision" (KindRun).
//   - The job executes the steps batch by batch (steps of a batch in
//     parallel), with health checks (NodeStatus) and MaxFailures for tolerable
//     steps; the join token read from the first server is stored encrypted
//     (k8s_provisioning.secrets_enc) and only sent to joining servers.
//   - The job "k8s.etcd_snapshot_sweep" (KindSweep, enqueued by Sweeper)
//     expires old plans, fails orphaned runs and syncs the snapshots the
//     distributions take on their schedule into etcd_snapshots.
package provisioning

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
)

// Job kinds.
const (
	KindRun   = "k8s.provision"
	KindSweep = "k8s.etcd_snapshot_sweep"
)

// Run states (k8s_provisioning_runs.status).
const (
	RunPlanned   = "planned"
	RunQueued    = "queued"
	RunRunning   = "running"
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
	RunCanceled  = "canceled"
	RunExpired   = "expired"
)

// Step states (k8s_provisioning_steps.status).
const (
	StepPending   = "pending"
	StepRunning   = "running"
	StepSucceeded = "succeeded"
	StepFailed    = "failed"
	StepSkipped   = "skipped"
)

// Cluster states (k8s_provisioning.state).
const (
	StateProvisioning = "provisioning"
	StateActive       = "active"
	StateChanging     = "changing"
	StateUpgrading    = "upgrading"
	StateRestoring    = "restoring"
	StateFailed       = "failed"
)

// Snapshot kinds (etcd_snapshots.kind).
const (
	SnapshotManual     = "manual"
	SnapshotScheduled  = "scheduled"
	SnapshotPreUpgrade = "pre_upgrade"
)

// ManifestRenderer renders the cluster agent manifest for a provisioned
// cluster (ARCHITECTURE 4.3): the same YAML as the import of 4.2 (namespace,
// RBAC per mode, bootstrap secret with a fresh single-use registration token,
// deployment). Implemented by the import YAML renderer of
// panel/internal/k8s/importer (wiring). The result may contain the
// registration token: it is only sent in the signed action, never stored.
type ManifestRenderer interface {
	RenderBootstrapManifest(ctx context.Context, req BootstrapRequest) ([]byte, error)
}

// BootstrapRequest describes the cluster agent to render.
type BootstrapRequest struct {
	ClusterID   uuid.UUID
	ClusterName string
	AgentMode   string // full | readonly
	RequestedBy string
}

// NodeDeleter deletes a Kubernetes node object through the Kubernetes API of
// a cluster (panel/internal/k8s tunnel, client-go). It must return nil when
// the node does not exist (idempotent).
type NodeDeleter interface {
	DeleteNode(ctx context.Context, clusterID uuid.UUID, nodeName string) error
}

// Sealer encrypts secrets (*crypto.Sealer).
type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// secrets is the plaintext of k8s_provisioning.secrets_enc and
// k8s_provisioning_runs.secrets_enc.
type secrets struct {
	// Token is the join token read from the first server.
	Token string `json:"token,omitempty"`
	// S3 credentials of the etcd snapshot target.
	S3AccessKey string `json:"s3_access_key,omitempty"`
	S3SecretKey string `json:"s3_secret_key,omitempty"`
}

func clusterAAD(id uuid.UUID) []byte { return []byte("k8s_provisioning:" + id.String()) }
func runAAD(id uuid.UUID) []byte     { return []byte("k8s_provisioning_runs:" + id.String()) }

// MemberInput is a requested node.
type MemberInput struct {
	ServerID uuid.UUID
	Role     string
}

// StrategyInput is the rollout strategy of an upgrade.
type StrategyInput struct {
	BatchSize           int
	MaxFailures         int
	PauseBetweenSeconds int
	// HealthWaitSeconds overrides the node ready timeout (0 = default).
	HealthWaitSeconds int
}

// runParams is stored in k8s_provisioning_runs.params.
type runParams struct {
	Members       []memberParam  `json:"members,omitempty"`
	ServerIDs     []uuid.UUID    `json:"server_ids,omitempty"`
	TargetVersion string         `json:"target_version,omitempty"`
	Strategy      *StrategyInput `json:"strategy,omitempty"`
	SnapshotID    uuid.UUID      `json:"snapshot_id,omitzero"`
	SnapshotName  string         `json:"snapshot_name,omitempty"`
	Storage       string         `json:"storage,omitempty"`
	AgentMode     string         `json:"agent_mode,omitempty"`
}

type memberParam struct {
	ServerID uuid.UUID `json:"server_id"`
	Role     string    `json:"role"`
}

// Actor identifies the acting user.
type Actor struct {
	UserID   uuid.UUID
	Username string
}

// Run is the decoded view of a run.
type Run struct {
	ID           uuid.UUID
	ClusterID    uuid.UUID
	ClusterName  string
	Distribution string
	Operation    kubedist.Operation
	Status       string
	Plan         kubedist.Plan
	Destructive  bool
	CurrentBatch int
	Failures     int
	Error        string
	JobID        uuid.NullUUID
	CreatedBy    string
	ConfirmedBy  string
	CreatedAt    time.Time
	ExpiresAt    time.Time
	StartedAt    *time.Time
	FinishedAt   *time.Time
	// Steps is set by GetRun.
	Steps []StepState
}

// StepState is a step of a run with its state.
type StepState struct {
	kubedist.Step
	Index      int
	Status     string
	Message    string
	Error      string
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// Cluster is a provisioned cluster with its nodes (init server first).
type Cluster struct {
	ID           uuid.UUID
	Name         string
	Distribution string
	Version      string
	AgentMode    string
	State        string
	Error        string
	Config       kubedist.ClusterConfig
	RawConfig    json.RawMessage
	InitServerID uuid.NullUUID
	Nodes        []ClusterNode
	// S3Configured reports whether S3 credentials are stored.
	S3Configured      bool
	SnapshotsSyncedAt *time.Time
	CreatedAt         time.Time
}

// ClusterNode is a node of a provisioned cluster.
type ClusterNode struct {
	ServerID   uuid.UUID
	ServerName string
	Role       string
	NodeName   string
	Online     bool
	JoinedAt   time.Time
}

// Snapshot is an etcd snapshot record.
type Snapshot struct {
	ID        uuid.UUID
	ClusterID uuid.UUID
	Name      string
	Location  string
	Storage   string
	ServerID  uuid.NullUUID
	Size      int64
	Kind      string
	CreatedBy string
	CreatedAt time.Time
}

func clip(s string, n int) string {
	b := []rune(s)
	out := make([]rune, 0, min(len(b), n))
	for _, r := range b {
		if r < 0x20 || r == 0x7f || r == '�' {
			continue
		}
		out = append(out, r)
	}
	if len(out) > n {
		return string(out[:n]) + "…"
	}
	return string(out)
}
