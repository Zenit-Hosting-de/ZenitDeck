package kubedist

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// OpKind is the kind of a node agent operation. Each kind maps to one variant
// of agentv1.KubernetesAction (proto/zenitdeck/agent/v1/kubernetes.proto,
// ActionEnvelope oneof 70); see panel/internal/provisioning.GatewayAgent.
type OpKind string

// Operation kinds.
const (
	// OpPreflight checks a node before install/join (KubernetesPreflight).
	OpPreflight OpKind = "preflight"
	// OpInstall installs and starts the distribution (KubernetesInstallServer
	// for control-plane, KubernetesInstallAgent for workers). ClusterInit =
	// first server; otherwise joins ServerURL with Token.
	OpInstall OpKind = "install"
	// OpReadJoinToken reads the join token of a server (KubernetesReadJoinToken).
	OpReadJoinToken OpKind = "read_join_token"
	// OpApplyBootstrapManifest applies a manifest with the local admin
	// kubeconfig of a server (cluster agent installation, ARCHITECTURE 4.3).
	OpApplyBootstrapManifest OpKind = "apply_bootstrap_manifest"
	// OpNodeStatus reports the local state of the distribution on the server
	// (installed, unit state, API server ready).
	OpNodeStatus OpKind = "node_status"
	// OpUninstall removes the distribution from the server.
	OpUninstall OpKind = "uninstall"
	// OpUpgrade installs another version in place and restarts the service.
	OpUpgrade OpKind = "upgrade"
	// OpEtcdSnapshot takes an on-demand etcd snapshot (local or S3).
	OpEtcdSnapshot OpKind = "etcd_snapshot"
	// OpEtcdSnapshotList lists the snapshots (local, or S3 when S3 is set).
	OpEtcdSnapshotList OpKind = "etcd_snapshot_list"
	// OpStop / OpStart control the distribution's unit (KubernetesServiceControl).
	OpStop  OpKind = "stop"
	OpStart OpKind = "start"
	// OpEtcdRestore resets the cluster from a snapshot (restore mode RESTORE);
	// the unit must be stopped on all servers.
	OpEtcdRestore OpKind = "etcd_restore"
	// OpRejoin moves the local etcd data aside and starts the unit so the
	// server rejoins the restored cluster (restore mode REJOIN).
	OpRejoin OpKind = "rejoin"
)

// Snapshot storages.
const (
	StorageLocal = "local"
	StorageS3    = "s3"
)

// EtcdConfig configures the distribution's own scheduled etcd snapshots
// (written into the node configuration of every control-plane server).
type EtcdConfig struct {
	// Schedule is a five-field cron expression ("" = distribution default).
	Schedule  string    `json:"schedule,omitempty"`
	Retention int       `json:"retention,omitempty"`
	Disabled  bool      `json:"disabled,omitempty"`
	S3        *S3Target `json:"s3,omitempty"`
}

// InstallConfig are the cluster wide installer settings (control-plane).
type InstallConfig struct {
	CNI               string      `json:"cni"`
	ClusterCIDR       string      `json:"cluster_cidr"`
	ServiceCIDR       string      `json:"service_cidr"`
	ClusterDNS        string      `json:"cluster_dns,omitempty"`
	Ingress           string      `json:"ingress"`
	StorageClass      string      `json:"storage_class"`
	TLSSANs           []string    `json:"tls_sans,omitempty"`
	SecretsEncryption bool        `json:"secrets_encryption"`
	Etcd              *EtcdConfig `json:"etcd,omitempty"`
}

// S3Target is an S3 location for etcd snapshots. Credentials are runtime only.
type S3Target struct {
	// Endpoint is host or host:port without scheme.
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
	Region   string `json:"region,omitempty"`
	Folder   string `json:"folder,omitempty"`
	// Insecure uses plain HTTP (only for endpoints in a trusted network).
	Insecure bool `json:"insecure,omitempty"`

	AccessKey string `json:"-"`
	SecretKey string `json:"-"`
}

// SnapshotParams are the parameters of OpEtcdSnapshot.
type SnapshotParams struct {
	// Name is the snapshot name prefix (the distribution appends node and time).
	Name    string    `json:"name"`
	Storage string    `json:"storage"`
	S3      *S3Target `json:"s3,omitempty"`
}

// RestoreParams are the parameters of OpEtcdRestore.
type RestoreParams struct {
	Storage string `json:"storage"`
	// Snapshot is the snapshot file name (local snapshot directory) or the
	// S3 object name.
	Snapshot string    `json:"snapshot"`
	S3       *S3Target `json:"s3,omitempty"`
}

// NodeOp is one operation for a node agent. Fields tagged json:"-" are secret
// or large and only set by the executor at run time; plans never contain them.
type NodeOp struct {
	Kind         OpKind `json:"kind"`
	Distribution string `json:"distribution"`
	Version      string `json:"version,omitempty"`
	Role         string `json:"role,omitempty"`
	NodeName     string `json:"node_name,omitempty"`
	ClusterInit  bool   `json:"cluster_init,omitempty"`
	// ServerURL is the registration address for joins. Plans set it only when
	// it is fixed in the configuration; otherwise JoinServerID names the
	// server whose address the executor resolves at run time.
	ServerURL    string          `json:"server_url,omitempty"`
	JoinServerID string          `json:"join_server_id,omitempty"`
	Install      *InstallConfig  `json:"install,omitempty"`
	Ports        []Port          `json:"ports,omitempty"`
	Snapshot     *SnapshotParams `json:"snapshot,omitempty"`
	Restore      *RestoreParams  `json:"restore,omitempty"`
	// S3 of OpEtcdSnapshotList (nil = local snapshots).
	S3 *S3Target `json:"s3,omitempty"`

	// Runtime only.
	Token    string `json:"-"` // join token (joins)
	Manifest []byte `json:"-"` // OpApplyBootstrapManifest
}

// NeedsToken reports whether the executor must fill Token (joins of servers
// and workers; k3s/RKE2 use the same token for both).
func (o NodeOp) NeedsToken() bool { return o.Kind == OpInstall && !o.ClusterInit }

// NeedsServerURL reports whether the op joins an existing cluster.
func (o NodeOp) NeedsServerURL() bool { return o.Kind == OpInstall && !o.ClusterInit }

// S3Targets returns the S3 targets of the op (credentials filled at run time).
func (o *NodeOp) S3Targets() []*S3Target {
	var out []*S3Target
	if o.Snapshot != nil && o.Snapshot.S3 != nil {
		out = append(out, o.Snapshot.S3)
	}
	if o.Restore != nil && o.Restore.S3 != nil {
		out = append(out, o.Restore.S3)
	}
	if o.Install != nil && o.Install.Etcd != nil && o.Install.Etcd.S3 != nil {
		out = append(out, o.Install.Etcd.S3)
	}
	if o.S3 != nil {
		out = append(out, o.S3)
	}
	return out
}

var (
	snapNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	bucketRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe   = regexp.MustCompile(`^[a-z0-9-]{0,32}$`)
	folderRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	// snapFileRe: snapshot file / S3 object names reported by the agent.
	snapFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	tokenRe    = regexp.MustCompile(`^[A-Za-z0-9:._-]{16,512}$`)
	cronField  = regexp.MustCompile(`^[0-9*/,-]{1,32}$`)
)

// Validate checks an S3 target (credentials are checked by ValidateRuntime).
func (t S3Target) Validate() error {
	if _, err := normalizeHostPort(t.Endpoint); err != nil {
		return fmt.Errorf("s3 endpoint: %w", err)
	}
	if !bucketRe.MatchString(t.Bucket) {
		return errors.New("invalid s3 bucket")
	}
	if !regionRe.MatchString(t.Region) {
		return errors.New("invalid s3 region")
	}
	if t.Folder != "" && (!folderRe.MatchString(t.Folder) || strings.Contains(t.Folder, "..") || strings.Contains(t.Folder, "//") || strings.HasSuffix(t.Folder, "/")) {
		return errors.New("invalid s3 folder")
	}
	return nil
}

// normalizeHostPort accepts host or host:port (S3 endpoints).
func normalizeHostPort(s string) (string, error) {
	host, port := s, ""
	if i := strings.LastIndex(s, ":"); i > 0 && !strings.Contains(s[:i], ":") {
		host, port = s[:i], s[i+1:]
	}
	h, err := normalizeHost(host)
	if err != nil {
		return "", err
	}
	if port != "" {
		if len(port) > 5 || strings.Trim(port, "0123456789") != "" {
			return "", errors.New("invalid port")
		}
		return h + ":" + port, nil
	}
	return h, nil
}

// SnapshotName validates a snapshot name prefix.
func SnapshotName(s string) error {
	if !snapNameRe.MatchString(s) {
		return errors.New("snapshot name: lower case letters, digits and '-', max 63")
	}
	return nil
}

// ValidateCron checks a five-field cron expression syntactically (the agent
// and the distribution validate the semantics).
func ValidateCron(s string) error {
	f := strings.Fields(s)
	if len(f) != 5 || len(s) > 100 {
		return errors.New("schedule must be a five-field cron expression")
	}
	for _, x := range f {
		if !cronField.MatchString(x) {
			return errors.New("schedule must be a five-field cron expression (digits, '*', '/', ',', '-')")
		}
	}
	return nil
}

// Validate checks the etcd snapshot configuration.
func (e EtcdConfig) Validate() error {
	if e.Schedule != "" {
		if err := ValidateCron(e.Schedule); err != nil {
			return err
		}
	}
	if e.Retention < 0 || e.Retention > 1000 {
		return errors.New("etcd snapshot retention must be between 0 and 1000")
	}
	if e.S3 != nil {
		return e.S3.Validate()
	}
	return nil
}

// Validate checks the op strictly before it is planned or sent
// (SECURITY.md 4.3; the agent validates again).
func (o NodeOp) Validate() error {
	if o.Distribution != TypeK3s && o.Distribution != TypeRKE2 {
		return errors.New("invalid distribution")
	}
	if o.NodeName != "" && !nodeNameRe.MatchString(o.NodeName) {
		return errors.New("invalid node name")
	}
	if o.Role != "" && o.Role != RoleControlPlane && o.Role != RoleWorker {
		return errors.New("invalid role")
	}
	if o.ServerURL != "" {
		if _, err := NormalizeServerURL(o.ServerURL); err != nil {
			return err
		}
	}
	if o.JoinServerID != "" {
		if id, err := uuid.Parse(o.JoinServerID); err != nil || id == uuid.Nil {
			return errors.New("invalid join server id")
		}
	}
	for _, t := range o.S3Targets() {
		if err := t.Validate(); err != nil {
			return err
		}
	}
	switch o.Kind {
	case OpPreflight:
		if o.Role == "" || len(o.Ports) == 0 || len(o.Ports) > 32 {
			return errors.New("preflight requires a role and 1..32 ports")
		}
		for _, p := range o.Ports {
			if p.From < 1 || p.From > 65535 || (p.To != 0 && (p.To < p.From || p.To > 65535 || p.To-p.From >= 64)) || (p.Protocol != "tcp" && p.Protocol != "udp") {
				return fmt.Errorf("invalid port %s", p)
			}
		}
	case OpInstall:
		if o.Version == "" || o.Role == "" || o.NodeName == "" {
			return errors.New("install requires version, role and node name")
		}
		if o.ClusterInit && o.Role != RoleControlPlane {
			return errors.New("cluster_init requires the control-plane role")
		}
		if o.Role == RoleControlPlane && o.Install == nil {
			return errors.New("install of a control-plane server requires the cluster settings")
		}
		if o.Role == RoleWorker && o.Install != nil {
			return errors.New("workers take no cluster settings")
		}
		if !o.ClusterInit && o.ServerURL == "" && o.JoinServerID == "" {
			return errors.New("a join requires server_url or join_server_id")
		}
		if o.Install != nil && o.Install.Etcd != nil {
			if err := o.Install.Etcd.Validate(); err != nil {
				return err
			}
		}
	case OpUpgrade:
		if o.Version == "" {
			return errors.New("upgrade requires a version")
		}
	case OpEtcdSnapshot:
		s := o.Snapshot
		if s == nil || SnapshotName(s.Name) != nil {
			return errors.New("invalid snapshot parameters")
		}
		if err := validateStorage(s.Storage, s.S3); err != nil {
			return err
		}
	case OpEtcdRestore:
		r := o.Restore
		if r == nil || !snapFileRe.MatchString(r.Snapshot) {
			return errors.New("invalid restore parameters")
		}
		if err := validateStorage(r.Storage, r.S3); err != nil {
			return err
		}
	case OpReadJoinToken, OpApplyBootstrapManifest, OpNodeStatus, OpUninstall, OpStop, OpStart, OpRejoin, OpEtcdSnapshotList:
	default:
		return fmt.Errorf("unknown operation %q", truncate(string(o.Kind), 32))
	}
	return nil
}

func validateStorage(storage string, s3 *S3Target) error {
	switch storage {
	case StorageLocal:
		if s3 != nil {
			return errors.New("s3 target given for local storage")
		}
	case StorageS3:
		if s3 == nil {
			return errors.New("s3 target required")
		}
	default:
		return errors.New("storage must be local or s3")
	}
	return nil
}

// ValidateRuntime checks the runtime fields filled by the executor.
func (o NodeOp) ValidateRuntime() error {
	if o.NeedsToken() && !tokenRe.MatchString(o.Token) {
		return errors.New("join token missing or invalid")
	}
	if o.NeedsServerURL() {
		if _, err := NormalizeServerURL(o.ServerURL); err != nil {
			return errors.New("server url missing or invalid")
		}
	}
	if o.Kind == OpApplyBootstrapManifest && (len(o.Manifest) == 0 || len(o.Manifest) > 4<<20) {
		return errors.New("bootstrap manifest missing or larger than 4 MiB")
	}
	for _, t := range o.S3Targets() {
		if t.AccessKey == "" || t.SecretKey == "" || len(t.AccessKey) > 256 || len(t.SecretKey) > 256 {
			return errors.New("s3 credentials missing")
		}
	}
	return nil
}

// Preflight check status reported by the agent.
const (
	CheckStatusOK      = "ok"
	CheckStatusWarning = "warning"
	CheckStatusFailed  = "failed"
)

// PreflightItem is one check reported by the agent (names: os, arch,
// kernel, swap, time_sync, ports, existing_install, cgroup, cpu, memory,
// disk).
type PreflightItem struct {
	Name    string
	Status  string // CheckStatus*
	Message string
}

// LocalStatus is the result of OpNodeStatus.
type LocalStatus struct {
	Installed bool
	Role      string // RoleControlPlane | RoleWorker | ""
	Version   string
	UnitState string // systemd ActiveState
	// APIReady: control-plane servers, /readyz of the local API server.
	APIReady bool
	NodeName string
}

// Ready reports whether the node is up: installed, unit active and, for
// control-plane servers, the local API server ready.
func (s LocalStatus) Ready(role string) bool {
	return s.Installed && s.UnitState == "active" && (role != RoleControlPlane || s.APIReady)
}

// SnapshotInfo is one etcd snapshot reported by the agent.
type SnapshotInfo struct {
	Name     string
	Location string // file:///… or s3://… as reported by the distribution
	Size     int64
	Created  time.Time // zero if unknown
}

// OpResult is the structured result of an op.
type OpResult struct {
	Preflight []PreflightItem
	// Token is the join token read by OpReadJoinToken.
	Token  string
	Status *LocalStatus
	// Snapshots: OpEtcdSnapshot (with CreatedName) and OpEtcdSnapshotList.
	Snapshots   []SnapshotInfo
	CreatedName string
	// Version installed by OpInstall/OpUpgrade.
	Version string
	Message string
}

// RunMeta are informative fields for the signed envelope and audit.
type RunMeta struct {
	RequestedBy string
	AuditID     string
}

// NodeAgent executes ops on node agents. The production implementation is
// panel/internal/provisioning.GatewayAgent (signs agentv1.KubernetesAction
// via *gateway.Gateway). An agent rejection or a non-success status is
// returned as error.
type NodeAgent interface {
	Connected(serverID uuid.UUID) bool
	Run(ctx context.Context, serverID uuid.UUID, op NodeOp, meta RunMeta) (OpResult, error)
}

// ActionEncoder optionally builds the unsigned envelope of a planned op for
// clustertypes.Step.Action (display/inspection by generic workflow views).
// Without it Step.Action stays nil; execution never uses it.
type ActionEncoder interface {
	Encode(serverID uuid.UUID, op NodeOp) (*agentv1.ActionEnvelope, error)
}
