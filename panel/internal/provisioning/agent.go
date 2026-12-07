package provisioning

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ActionExecutor is the subset of *gateway.Gateway used by GatewayAgent.
type ActionExecutor interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ ActionExecutor = (*gateway.Gateway)(nil)

// GatewayAgent implements kubedist.NodeAgent with signed KubernetesAction
// messages (proto/zenitdeck/agent/v1/kubernetes.proto, ActionEnvelope field
// 70, ActionResult fields 70-76). Validation happens twice: NodeOp.Validate /
// ValidateRuntime here and again in the agent (SECURITY.md 4.3).
type GatewayAgent struct {
	gw ActionExecutor
}

var (
	_ kubedist.NodeAgent     = (*GatewayAgent)(nil)
	_ kubedist.ActionEncoder = (*GatewayAgent)(nil)
)

// NewGatewayAgent returns the adapter.
func NewGatewayAgent(gw ActionExecutor) *GatewayAgent { return &GatewayAgent{gw: gw} }

// Connected implements kubedist.NodeAgent.
func (a *GatewayAgent) Connected(id uuid.UUID) bool { return a.gw.IsConnected(id) }

// Run implements kubedist.NodeAgent.
func (a *GatewayAgent) Run(ctx context.Context, serverID uuid.UUID, op kubedist.NodeOp, meta kubedist.RunMeta) (kubedist.OpResult, error) {
	if err := op.Validate(); err != nil {
		return kubedist.OpResult{}, err
	}
	if err := op.ValidateRuntime(); err != nil {
		return kubedist.OpResult{}, err
	}
	act, err := ToAction(op)
	if err != nil {
		return kubedist.OpResult{}, err
	}
	res, err := a.gw.Execute(ctx, gateway.Request{AgentID: serverID, RequestedBy: meta.RequestedBy, AuditID: meta.AuditID,
		Set: func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Kubernetes{Kubernetes: act} }})
	if err != nil {
		return kubedist.OpResult{}, err
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := res.GetError()
		if msg == "" {
			msg = res.GetStatus().String()
		}
		return kubedist.OpResult{}, fmt.Errorf("agent: %s", clip(msg, 500))
	}
	return FromResult(op.Kind, res)
}

// Encode implements kubedist.ActionEncoder (unsigned, for display).
func (a *GatewayAgent) Encode(serverID uuid.UUID, op kubedist.NodeOp) (*agentv1.ActionEnvelope, error) {
	act, err := ToAction(op)
	if err != nil {
		return nil, err
	}
	return &agentv1.ActionEnvelope{AgentId: serverID.String(), Action: &agentv1.ActionEnvelope_Kubernetes{Kubernetes: act}}, nil
}

func distribution(d string) agentv1.KubernetesDistribution {
	if d == kubedist.TypeRKE2 {
		return agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_RKE2
	}
	return agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_K3S
}

func role(r string) agentv1.KubernetesNodeRole {
	if r == kubedist.RoleControlPlane {
		return agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER
	}
	return agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_AGENT
}

func s3Config(t *kubedist.S3Target) *agentv1.KubernetesS3Config {
	if t == nil {
		return nil
	}
	return &agentv1.KubernetesS3Config{Endpoint: t.Endpoint, Bucket: t.Bucket, Folder: t.Folder, Region: t.Region,
		AccessKey: t.AccessKey, SecretKey: t.SecretKey, InsecureHttp: t.Insecure}
}

// disabledComponents maps "none" choices to the packaged components the
// distribution must not deploy.
func disabledComponents(dist string, c *kubedist.InstallConfig) []string {
	var out []string
	if c.Ingress == "none" {
		if dist == kubedist.TypeRKE2 {
			out = append(out, "rke2-ingress-nginx")
		} else {
			out = append(out, "traefik")
		}
	}
	if dist == kubedist.TypeK3s && c.StorageClass == "none" {
		out = append(out, "local-storage")
	}
	return out
}

func nodeConfig(op kubedist.NodeOp) *agentv1.KubernetesNodeConfig {
	nc := &agentv1.KubernetesNodeConfig{NodeName: op.NodeName}
	c := op.Install
	if c == nil {
		return nc
	}
	nc.ClusterCidr, nc.ServiceCidr = []string{c.ClusterCIDR}, []string{c.ServiceCIDR}
	if c.ClusterDNS != "" {
		nc.ClusterDns = []string{c.ClusterDNS}
	}
	nc.Cni, nc.TlsSan, nc.Disable = c.CNI, append([]string(nil), c.TLSSANs...), disabledComponents(op.Distribution, c)
	nc.SecretsEncryption = c.SecretsEncryption && op.Distribution == kubedist.TypeK3s
	if e := c.Etcd; e != nil {
		nc.Etcd = &agentv1.KubernetesEtcdConfig{SnapshotScheduleCron: e.Schedule, SnapshotRetention: uint32(e.Retention),
			DisableSnapshots: e.Disabled, S3: s3Config(e.S3)}
	}
	return nc
}

// ToAction maps a NodeOp to the agent action.
func ToAction(op kubedist.NodeOp) (*agentv1.KubernetesAction, error) {
	d := distribution(op.Distribution)
	a := &agentv1.KubernetesAction{}
	switch op.Kind {
	case kubedist.OpPreflight:
		p := &agentv1.KubernetesPreflight{Distribution: d, Role: role(op.Role)}
		for _, port := range op.Ports {
			proto := agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_TCP
			if port.Protocol == "udp" {
				proto = agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_UDP
			}
			p.Ports = append(p.Ports, &agentv1.KubernetesPort{Port: uint32(port.From), To: uint32(port.To), Protocol: proto})
		}
		a.Op = &agentv1.KubernetesAction_Preflight{Preflight: p}
	case kubedist.OpInstall:
		if op.Role == kubedist.RoleControlPlane {
			a.Op = &agentv1.KubernetesAction_InstallServer{InstallServer: &agentv1.KubernetesInstallServer{Distribution: d,
				Version: op.Version, ClusterInit: op.ClusterInit, ServerUrl: op.ServerURL, Token: op.Token, Config: nodeConfig(op)}}
		} else {
			a.Op = &agentv1.KubernetesAction_InstallAgent{InstallAgent: &agentv1.KubernetesInstallAgent{Distribution: d,
				Version: op.Version, ServerUrl: op.ServerURL, Token: op.Token, Config: nodeConfig(op)}}
		}
	case kubedist.OpReadJoinToken:
		a.Op = &agentv1.KubernetesAction_ReadJoinToken{ReadJoinToken: &agentv1.KubernetesReadJoinToken{Distribution: d}}
	case kubedist.OpApplyBootstrapManifest:
		a.Op = &agentv1.KubernetesAction_ApplyBootstrapManifest{ApplyBootstrapManifest: &agentv1.KubernetesApplyBootstrapManifest{
			Distribution: d, Yaml: op.Manifest}}
	case kubedist.OpNodeStatus:
		a.Op = &agentv1.KubernetesAction_NodeStatus{NodeStatus: &agentv1.KubernetesNodeStatusRequest{}}
	case kubedist.OpUninstall:
		a.Op = &agentv1.KubernetesAction_Uninstall{Uninstall: &agentv1.KubernetesUninstall{Distribution: d}}
	case kubedist.OpUpgrade:
		a.Op = &agentv1.KubernetesAction_Upgrade{Upgrade: &agentv1.KubernetesUpgrade{Distribution: d, Version: op.Version}}
	case kubedist.OpEtcdSnapshot:
		a.Op = &agentv1.KubernetesAction_EtcdSnapshot{EtcdSnapshot: &agentv1.KubernetesEtcdSnapshot{Distribution: d,
			Name: op.Snapshot.Name, S3: s3Config(op.Snapshot.S3)}}
	case kubedist.OpEtcdSnapshotList:
		a.Op = &agentv1.KubernetesAction_EtcdSnapshotList{EtcdSnapshotList: &agentv1.KubernetesEtcdSnapshotList{Distribution: d, S3: s3Config(op.S3)}}
	case kubedist.OpStop, kubedist.OpStart:
		o := agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_STOP
		if op.Kind == kubedist.OpStart {
			o = agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_START
		}
		a.Op = &agentv1.KubernetesAction_ServiceControl{ServiceControl: &agentv1.KubernetesServiceControl{Distribution: d, Operation: o}}
	case kubedist.OpEtcdRestore:
		a.Op = &agentv1.KubernetesAction_EtcdRestore{EtcdRestore: &agentv1.KubernetesEtcdRestore{Distribution: d,
			Mode: agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_RESTORE, Snapshot: op.Restore.Snapshot, S3: s3Config(op.Restore.S3)}}
	case kubedist.OpRejoin:
		a.Op = &agentv1.KubernetesAction_EtcdRestore{EtcdRestore: &agentv1.KubernetesEtcdRestore{Distribution: d,
			Mode: agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_REJOIN}}
	default:
		return nil, fmt.Errorf("unsupported operation %q", op.Kind)
	}
	return a, nil
}

// Result size limits (answers of a possibly compromised agent, SECURITY.md 5.2).
const (
	maxChecks    = 64
	maxSnapshots = 1000
	maxText      = 500
)

var errNoResult = errors.New("agent returned no result for the operation")

// FromResult maps the agent result of an op.
func FromResult(kind kubedist.OpKind, res *agentv1.ActionResult) (kubedist.OpResult, error) {
	var out kubedist.OpResult
	switch kind {
	case kubedist.OpPreflight:
		pr := res.GetKubernetesPreflight()
		if pr == nil {
			return out, errNoResult
		}
		for _, c := range pr.GetChecks()[:min(len(pr.GetChecks()), maxChecks)] {
			st := kubedist.CheckStatusFailed
			switch c.GetStatus() {
			case agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_OK:
				st = kubedist.CheckStatusOK
			case agentv1.KubernetesCheckStatus_KUBERNETES_CHECK_STATUS_WARNING:
				st = kubedist.CheckStatusWarning
			}
			out.Preflight = append(out.Preflight, kubedist.PreflightItem{Name: clip(c.GetName(), 48), Status: st, Message: clip(c.GetMessage(), maxText)})
		}
		if len(out.Preflight) == 0 {
			st := kubedist.CheckStatusOK
			if !pr.GetPassed() {
				st = kubedist.CheckStatusFailed
			}
			out.Preflight = []kubedist.PreflightItem{{Name: "passed", Status: st}}
		}
	case kubedist.OpInstall, kubedist.OpUpgrade:
		ir := res.GetKubernetesInstall()
		if ir == nil {
			return out, errNoResult
		}
		out.Version, out.Message = clip(ir.GetVersion(), 64), "unit "+clip(ir.GetUnitState(), 32)
	case kubedist.OpReadJoinToken:
		jt := res.GetKubernetesJoinToken()
		if jt == nil || jt.GetToken() == "" {
			return out, errNoResult
		}
		out.Token = jt.GetToken() // validated by the executor before it is stored
	case kubedist.OpNodeStatus:
		ns := res.GetKubernetesNodeStatus()
		if ns == nil {
			return out, errNoResult
		}
		r := ""
		switch ns.GetRole() {
		case agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER:
			r = kubedist.RoleControlPlane
		case agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_AGENT:
			r = kubedist.RoleWorker
		}
		out.Status = &kubedist.LocalStatus{Installed: ns.GetInstalled(), Role: r, Version: clip(ns.GetVersion(), 64),
			UnitState: clip(ns.GetUnitState(), 32), APIReady: ns.GetApiReady(), NodeName: clip(ns.GetNodeName(), 253)}
	case kubedist.OpEtcdSnapshot, kubedist.OpEtcdSnapshotList:
		sr := res.GetKubernetesEtcdSnapshots()
		if sr == nil {
			return out, errNoResult
		}
		for _, s := range sr.GetSnapshots()[:min(len(sr.GetSnapshots()), maxSnapshots)] {
			info := kubedist.SnapshotInfo{Name: clip(s.GetName(), 255), Location: clip(s.GetLocation(), 1024), Size: int64(min(s.GetSizeBytes(), 1<<62))}
			if t, err := time.Parse(time.RFC3339, s.GetCreated()); err == nil {
				info.Created = t
			}
			out.Snapshots = append(out.Snapshots, info)
		}
		out.CreatedName = clip(sr.GetCreatedName(), 255)
		if kind == kubedist.OpEtcdSnapshot && out.CreatedName == "" {
			return out, errors.New("agent reported no created snapshot")
		}
	case kubedist.OpEtcdRestore, kubedist.OpRejoin:
		rr := res.GetKubernetesEtcdRestore()
		if rr == nil {
			return out, errNoResult
		}
		out.Message = "unit " + clip(rr.GetUnitState(), 32)
	case kubedist.OpApplyBootstrapManifest:
		mr := res.GetKubernetesManifest()
		if mr == nil {
			return out, errNoResult
		}
		out.Message = fmt.Sprintf("%d object(s) applied", len(mr.GetObjects()))
	case kubedist.OpUninstall, kubedist.OpStop, kubedist.OpStart:
		// The agent answers with an install/node status result or none.
	}
	return out, nil
}
