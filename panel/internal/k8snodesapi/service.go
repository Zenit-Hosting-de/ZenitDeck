// Package k8snodesapi implements the Connect handlers of K8sNodeService
// (proto/zenitdeck/api/v1/k8snodes.proto) on top of panel/internal/k8s/nodes.
//
// Access (Policy): ListNodes, GetNode readonly; CordonNode, UncordonNode,
// DrainNode, SetNodeLabels, SetNodeTaints operator. Every read and change is
// impersonated as the acting user (Kubernetes RBAC decides as well); changes
// are audited with their result (denied/error included). DrainNode needs
// confirm_name = node name and runs as job k8s.node_drain (progress via
// UpdateService.WatchJob); the job writes a second audit entry with the
// result (k8s.node.drain_result), linked by audit_id.
package k8snodesapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/nodes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy (merge into api.Policy()).
func Policy() map[string]auth.Access {
	ro, op := auth.Access{MinRole: auth.RoleReadonly}, auth.Access{MinRole: auth.RoleOperator}
	return map[string]auth.Access{
		apiv1connect.K8SNodeServiceListNodesProcedure:     ro,
		apiv1connect.K8SNodeServiceGetNodeProcedure:       ro,
		apiv1connect.K8SNodeServiceCordonNodeProcedure:    op,
		apiv1connect.K8SNodeServiceUncordonNodeProcedure:  op,
		apiv1connect.K8SNodeServiceDrainNodeProcedure:     op,
		apiv1connect.K8SNodeServiceSetNodeLabelsProcedure: op,
		apiv1connect.K8SNodeServiceSetNodeTaintsProcedure: op,
	}
}

// NodeService is the node management (*nodes.Service).
type NodeService interface {
	Config() nodes.Config
	ListNodesForUser(ctx context.Context, clusterID uuid.UUID, a nodes.Actor) (nodes.List, error)
	GetNodeForUser(ctx context.Context, clusterID uuid.UUID, a nodes.Actor, name string) (nodes.Detail, error)
	SetSchedulable(ctx context.Context, clusterID uuid.UUID, a nodes.Actor, name string, unschedulable bool) (nodes.NodeView, error)
	SetLabels(ctx context.Context, clusterID uuid.UUID, a nodes.Actor, name string, ch nodes.LabelChange) (nodes.NodeView, error)
	SetTaints(ctx context.Context, clusterID uuid.UUID, a nodes.Actor, name string, desired []corev1.Taint) (nodes.NodeView, error)
}

// Drains enqueues drain jobs (*nodes.DrainJobs).
type Drains interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, p nodes.DrainPayload, createdByID uuid.UUID) (jobs.Record, error)
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

// TxRunner runs fn in a transaction.
type TxRunner interface {
	InTx(ctx context.Context, fn func(tx pgx.Tx) error) error
}

// PoolTx is the TxRunner of a pool.
type PoolTx struct{ Pool *pgxpool.Pool }

// InTx implements TxRunner.
func (p PoolTx) InTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, p.Pool, fn)
}

// Deps are the collaborators.
type Deps struct {
	Nodes  NodeService
	Drains Drains
	Tx     TxRunner
	Audit  Auditor
	Log    *slog.Logger
}

// Service implements apiv1connect.K8SNodeServiceHandler.
type Service struct{ d Deps }

var _ apiv1connect.K8SNodeServiceHandler = (*Service)(nil)

// New returns the service.
func New(d Deps) (*Service, error) {
	if d.Nodes == nil || d.Drains == nil || d.Tx == nil || d.Audit == nil || d.Log == nil {
		return nil, errors.New("k8snodesapi: all dependencies are required")
	}
	return &Service{d: d}, nil
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func actor(ctx context.Context) nodes.Actor {
	p := principal(ctx)
	return nodes.Actor{Username: p.Username, Role: p.Role.String()}
}

func entryFor(ctx context.Context, action, clusterID, node string) audit.Entry {
	p := principal(ctx)
	return audit.Entry{ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil}, Actor: p.Username,
		IP: web.ClientIP(ctx), Action: action, TargetKind: nodes.TargetNode, TargetID: clusterID + "/" + node,
		Details: map[string]any{"cluster_id": clusterID, "node": node}, Result: audit.ResultOK}
}

// fail audits a failed change (denied for client errors) and returns err.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	var cerr *connect.Error
	e.Result, e.Error = audit.ResultError, "internal error"
	if errors.As(err, &cerr) {
		e.Error = cerr.Message()
		switch cerr.Code() {
		case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists, connect.CodeFailedPrecondition,
			connect.CodePermissionDenied, connect.CodeResourceExhausted, connect.CodeAborted:
			e.Result = audit.ResultDenied
		}
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if aerr := s.d.Audit.Write(actx, e); aerr != nil {
		s.d.Log.Error("audit failed request", "action", e.Action, "err", aerr)
	}
	return err
}

func (s *Service) ok(ctx context.Context, e audit.Entry) error {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.d.Audit.Write(actx, e); err != nil {
		s.d.Log.Error("audit", "action", e.Action, "err", err)
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return nil
}

func parseCluster(id string) (uuid.UUID, error) {
	u, err := uuid.Parse(id)
	if err != nil || u == uuid.Nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid cluster id"))
	}
	return u, nil
}

// toConnect maps node management errors to Connect codes.
func (s *Service) toConnect(err error) error {
	var cerr *connect.Error
	var dup *jobs.DuplicateError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cerr):
		return err
	case errors.As(err, &dup):
		return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("a drain of this node is already running (job %s)", dup.ExistingID))
	case errors.Is(err, nodes.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, nodes.ErrClusterNotFound), errors.Is(err, nodes.ErrNodeNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, nodes.ErrReadonly), errors.Is(err, nodes.ErrActorDisabled):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, nodes.ErrClusterOffline):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, nodes.ErrForbidden):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, nodes.ErrConflict):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the cluster did not answer in time"))
	}
	s.d.Log.Error("k8s node request failed", "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// ListNodes implements K8sNodeService.ListNodes.
func (s *Service) ListNodes(ctx context.Context, req *connect.Request[apiv1.ListK8SNodesRequest]) (*connect.Response[apiv1.ListK8SNodesResponse], error) {
	p := principal(ctx)
	if p.Username == "" || p.Role == auth.RoleNone {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	id, err := parseCluster(req.Msg.GetClusterId())
	if err != nil {
		return nil, err
	}
	l, err := s.d.Nodes.ListNodesForUser(ctx, id, nodes.Actor{Username: p.Username, Role: p.Role.String()})
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListK8SNodesResponse{MetricsAvailable: l.MetricsAvailable, MetricsError: l.MetricsError, Readonly: l.Cluster.Readonly}
	for i := range l.Nodes {
		out.Nodes = append(out.Nodes, NodeProto(&l.Nodes[i]))
	}
	return connect.NewResponse(out), nil
}

// GetNode implements K8sNodeService.GetNode.
func (s *Service) GetNode(ctx context.Context, req *connect.Request[apiv1.GetK8SNodeRequest]) (*connect.Response[apiv1.GetK8SNodeResponse], error) {
	p := principal(ctx)
	if p.Username == "" || p.Role == auth.RoleNone {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	id, err := parseCluster(req.Msg.GetClusterId())
	if err != nil {
		return nil, err
	}
	d, err := s.d.Nodes.GetNodeForUser(ctx, id, nodes.Actor{Username: p.Username, Role: p.Role.String()}, req.Msg.GetName())
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.GetK8SNodeResponse{Node: NodeProto(&d.Node), Annotations: d.Node.Annotations, Readonly: d.Cluster.Readonly}
	for _, p := range d.Pods {
		out.Pods = append(out.Pods, &apiv1.K8SNodePodItem{Namespace: p.Namespace, Name: p.Name, Phase: p.Phase, Reason: p.Reason,
			Restarts: uint32(max(p.Restarts, 0)), Ready: p.Ready, OwnerKind: p.OwnerKind, OwnerName: p.OwnerName,
			UsesEmptyDir: p.UsesEmptyDir, Mirror: p.Mirror, CreatedAt: ts(p.CreatedAt)})
	}
	return connect.NewResponse(out), nil
}

func (s *Service) schedulable(ctx context.Context, clusterID, name string, cordon bool) (*apiv1.K8SNodeItem, error) {
	action := nodes.ActionUncordon
	if cordon {
		action = nodes.ActionCordon
	}
	e := entryFor(ctx, action, clusterID, name)
	id, err := parseCluster(clusterID)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	v, err := s.d.Nodes.SetSchedulable(ctx, id, actor(ctx), name, cordon)
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return NodeProto(&v), nil
}

// CordonNode implements K8sNodeService.CordonNode.
func (s *Service) CordonNode(ctx context.Context, req *connect.Request[apiv1.CordonK8SNodeRequest]) (*connect.Response[apiv1.CordonK8SNodeResponse], error) {
	n, err := s.schedulable(ctx, req.Msg.GetClusterId(), req.Msg.GetName(), true)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CordonK8SNodeResponse{Node: n}), nil
}

// UncordonNode implements K8sNodeService.UncordonNode.
func (s *Service) UncordonNode(ctx context.Context, req *connect.Request[apiv1.UncordonK8SNodeRequest]) (*connect.Response[apiv1.UncordonK8SNodeResponse], error) {
	n, err := s.schedulable(ctx, req.Msg.GetClusterId(), req.Msg.GetName(), false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.UncordonK8SNodeResponse{Node: n}), nil
}

// DrainNode implements K8sNodeService.DrainNode.
func (s *Service) DrainNode(ctx context.Context, req *connect.Request[apiv1.DrainK8SNodeRequest]) (*connect.Response[apiv1.DrainK8SNodeResponse], error) {
	m := req.Msg
	e := entryFor(ctx, nodes.ActionDrain, m.GetClusterId(), m.GetName())
	auditID := audit.NewActionID()
	e.Details[audit.DetailAuditID] = auditID
	e.Details["delete_emptydir_data"] = m.GetDeleteEmptydirData()
	e.Details["force"] = m.GetForce()
	e.Details["timeout_seconds"] = m.GetTimeoutSeconds()
	e.Details["grace_period_seconds"] = m.GetGracePeriodSeconds()
	id, err := parseCluster(m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := nodes.ValidateNodeName(m.GetName()); err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	if m.GetConfirmName() != m.GetName() {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition, errors.New("confirm_name must equal the node name")))
	}
	if m.GetTimeoutSeconds() > 1<<20 {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeInvalidArgument, errors.New("timeout_seconds too large")))
	}
	grace := int(m.GetGracePeriodSeconds())
	switch {
	case grace == 0:
		grace = -1 // the pods' own grace period
	case grace < 0 || grace > 3600:
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeInvalidArgument, errors.New("grace_period_seconds must be between 0 and 3600")))
	}
	p := principal(ctx)
	payload := nodes.DrainPayload{ClusterID: id, Node: m.GetName(), Actor: p.Username, DeleteEmptyDirData: m.GetDeleteEmptydirData(),
		Force: m.GetForce(), TimeoutSeconds: int(m.GetTimeoutSeconds()), GracePeriodSeconds: grace, AuditID: auditID}
	var job jobs.Record
	err = s.d.Tx.InTx(ctx, func(tx pgx.Tx) error {
		var err error
		job, err = s.d.Drains.Enqueue(ctx, tx, payload, p.UserID)
		if err != nil {
			return err
		}
		ok := e
		ok.Details["job_id"] = job.ID.String()
		return s.d.Audit.WriteTx(ctx, tx, ok)
	})
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	return connect.NewResponse(&apiv1.DrainK8SNodeResponse{JobId: job.ID.String()}), nil
}

// SetNodeLabels implements K8sNodeService.SetNodeLabels.
func (s *Service) SetNodeLabels(ctx context.Context, req *connect.Request[apiv1.SetK8SNodeLabelsRequest]) (*connect.Response[apiv1.SetK8SNodeLabelsResponse], error) {
	m := req.Msg
	e := entryFor(ctx, nodes.ActionLabels, m.GetClusterId(), m.GetName())
	id, err := parseCluster(m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	ch, err := s.d.Nodes.Config().ValidateLabels(m.GetSet(), m.GetRemove())
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	e.Details["set"] = ch.Set
	e.Details["remove"] = ch.Remove
	v, err := s.d.Nodes.SetLabels(ctx, id, actor(ctx), m.GetName(), ch)
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SetK8SNodeLabelsResponse{Node: NodeProto(&v)}), nil
}

// SetNodeTaints implements K8sNodeService.SetNodeTaints.
func (s *Service) SetNodeTaints(ctx context.Context, req *connect.Request[apiv1.SetK8SNodeTaintsRequest]) (*connect.Response[apiv1.SetK8SNodeTaintsResponse], error) {
	m := req.Msg
	e := entryFor(ctx, nodes.ActionTaints, m.GetClusterId(), m.GetName())
	id, err := parseCluster(m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	in := make([]nodes.Taint, 0, len(m.GetTaints()))
	for _, t := range m.GetTaints() {
		in = append(in, nodes.Taint{Key: t.GetKey(), Value: t.GetValue(), Effect: t.GetEffect()})
	}
	desired, err := s.d.Nodes.Config().ValidateTaints(in)
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	var details []string
	for _, t := range desired {
		details = append(details, t.ToString())
	}
	e.Details["taints"] = details
	v, err := s.d.Nodes.SetTaints(ctx, id, actor(ctx), m.GetName(), desired)
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SetK8SNodeTaintsResponse{Node: NodeProto(&v)}), nil
}

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// NodeProto converts a node view.
func NodeProto(n *nodes.NodeView) *apiv1.K8SNodeItem {
	res := func(r nodes.Resources) *apiv1.K8SNodeResourceList {
		return &apiv1.K8SNodeResourceList{CpuCores: r.CPUCores, MemoryBytes: r.MemoryBytes, Pods: r.Pods, EphemeralStorageBytes: r.EphemeralStorageBytes}
	}
	pb := &apiv1.K8SNodeItem{Name: n.Name, Roles: n.Roles, Ready: n.Ready, Unschedulable: n.Unschedulable, KubeletVersion: n.KubeletVersion,
		KubeProxyVersion: n.KubeProxyVersion, ContainerRuntimeVersion: n.ContainerRuntimeVersion, OsImage: n.OSImage,
		KernelVersion: n.KernelVersion, Architecture: n.Architecture, OperatingSystem: n.OperatingSystem, InternalIp: n.InternalIP,
		ExternalIp: n.ExternalIP, Hostname: n.Hostname, Labels: n.Labels, Capacity: res(n.Capacity), Allocatable: res(n.Allocatable),
		CreatedAt: ts(n.CreatedAt), PodCidr: n.PodCIDR, ProviderId: n.ProviderID, PodCount: uint32(max(n.PodCount, 0))}
	for _, c := range n.Conditions {
		pb.Conditions = append(pb.Conditions, &apiv1.K8SNodeConditionItem{Type: c.Type, Status: c.Status, Reason: c.Reason, Message: c.Message,
			LastTransitionTime: ts(c.LastTransition), LastHeartbeatTime: ts(c.LastHeartbeat)})
	}
	for _, t := range n.Taints {
		pb.Taints = append(pb.Taints, &apiv1.K8SNodeTaintItem{Key: t.Key, Value: t.Value, Effect: t.Effect, Protected: t.Protected})
	}
	if u := n.Usage; u != nil {
		pb.Usage = &apiv1.K8SNodeUsage{CpuCores: u.CPUCores, MemoryBytes: u.MemoryBytes, CpuPercent: u.CPUPercent, MemoryPercent: u.MemoryPercent, Time: ts(u.Time)}
	}
	if sv := n.Server; sv != nil {
		pb.Server = &apiv1.K8SNodeLinkedServer{ServerId: sv.ServerID.String(), ServerName: sv.ServerName, Role: sv.Role, Status: sv.Status,
			AgentConnected: sv.AgentConnected, HasMetrics: sv.HasMetrics, CpuPercent: sv.CPUPercent, MemoryUsedPercent: sv.MemoryPercent,
			Load1: sv.Load1, DiskUsedPercentMax: sv.DiskUsedPctMax}
		if sv.LastSeenAt != nil {
			pb.Server.LastSeenAt = ts(*sv.LastSeenAt)
		}
		if sv.HasMetrics {
			pb.Server.MetricsTime = ts(sv.MetricsTime)
		}
	}
	return pb
}

var (
	_ NodeService = (*nodes.Service)(nil)
	_ Drains      = (*nodes.DrainJobs)(nil)
)
