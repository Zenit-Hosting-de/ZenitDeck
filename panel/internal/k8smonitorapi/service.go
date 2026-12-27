// Package k8smonitorapi implements the Connect handlers of
// K8sMonitoringService (proto/zenitdeck/api/v1/k8smonitoring.proto) on top of
// panel/internal/k8s/k8smonitor. All calls are reads (role readonly) and
// therefore not audited.
package k8smonitorapi

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smonitor"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy (merge into api.Policy()).
func Policy() map[string]auth.Access {
	ro := auth.Access{MinRole: auth.RoleReadonly}
	return map[string]auth.Access{
		apiv1connect.K8SMonitoringServiceGetClusterHealthProcedure:    ro,
		apiv1connect.K8SMonitoringServiceListProblemsProcedure:        ro,
		apiv1connect.K8SMonitoringServiceQueryClusterMetricsProcedure: ro,
		apiv1connect.K8SMonitoringServiceWatchClusterHealthProcedure:  ro,
	}
}

// Monitor is the monitoring (*k8smonitor.Monitor).
type Monitor interface {
	Config() k8smonitor.Config
	Health(id uuid.UUID) (k8smonitor.Health, bool)
	Problems(id uuid.UUID, f k8smonitor.ProblemFilter) ([]k8smonitor.Problem, time.Time, bool)
	QueryMetrics(ctx context.Context, q k8smonitor.MetricsQuery) (k8smonitor.MetricsResult, error)
	Subscribe(id uuid.UUID) (<-chan k8smonitor.Health, func())
}

var _ Monitor = (*k8smonitor.Monitor)(nil)

// Clusters checks that a cluster exists (*sqlc.Queries).
type Clusters interface {
	GetK8sClusterMode(ctx context.Context, id uuid.UUID) (sqlc.GetK8sClusterModeRow, error)
}

// Deps are the collaborators.
type Deps struct {
	Monitor  Monitor
	Clusters Clusters
	Log      *slog.Logger
}

// Service implements apiv1connect.K8SMonitoringServiceHandler.
type Service struct{ d Deps }

var _ apiv1connect.K8SMonitoringServiceHandler = (*Service)(nil)

// New returns the service.
func New(d Deps) (*Service, error) {
	if d.Monitor == nil || d.Clusters == nil || d.Log == nil {
		return nil, errors.New("k8smonitorapi: monitor, clusters and logger are required")
	}
	return &Service{d: d}, nil
}

// cluster parses and checks the cluster id; it returns the cluster name.
func (s *Service) cluster(ctx context.Context, raw string) (uuid.UUID, string, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, "", connect.NewError(connect.CodeInvalidArgument, errors.New("invalid cluster id"))
	}
	row, err := s.d.Clusters.GetK8sClusterMode(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", connect.NewError(connect.CodeNotFound, errors.New("cluster not found"))
	} else if err != nil {
		s.d.Log.Error("k8s monitoring: load cluster", "err", err)
		return uuid.Nil, "", connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return id, row.Name, nil
}

func (s *Service) health(id uuid.UUID, name string) *apiv1.K8SClusterHealth {
	h, ok := s.d.Monitor.Health(id)
	if !ok {
		h = k8smonitor.Health{ClusterID: id, State: k8smonitor.StateUnknown}
	}
	h.ClusterName = name
	return HealthProto(h)
}

// GetClusterHealth implements K8sMonitoringService.GetClusterHealth.
func (s *Service) GetClusterHealth(ctx context.Context, req *connect.Request[apiv1.GetK8SClusterHealthRequest]) (*connect.Response[apiv1.GetK8SClusterHealthResponse], error) {
	id, name, err := s.cluster(ctx, req.Msg.GetClusterId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetK8SClusterHealthResponse{Health: s.health(id, name)}), nil
}

// ListProblems implements K8sMonitoringService.ListProblems.
func (s *Service) ListProblems(ctx context.Context, req *connect.Request[apiv1.ListK8SProblemsRequest]) (*connect.Response[apiv1.ListK8SProblemsResponse], error) {
	m := req.Msg
	id, _, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, err
	}
	if sv := m.GetMinSeverity(); sv != "" && k8smonitor.SeverityRank(sv) < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("min_severity must be info, warning or critical"))
	}
	if len(m.GetKinds()) > len(k8smonitor.ProblemKinds) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many kinds"))
	}
	for _, k := range m.GetKinds() {
		if !slices.Contains(k8smonitor.ProblemKinds, k) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unknown problem kind"))
		}
	}
	probs, checked, truncated := s.d.Monitor.Problems(id, k8smonitor.ProblemFilter{MinSeverity: m.GetMinSeverity(), Kinds: m.GetKinds()})
	out := &apiv1.ListK8SProblemsResponse{CheckedAt: ts(checked), Truncated: truncated}
	for _, p := range probs {
		out.Problems = append(out.Problems, ProblemProto(p))
	}
	return connect.NewResponse(out), nil
}

var scopes = map[apiv1.K8SMetricScope]string{
	apiv1.K8SMetricScope_K8S_METRIC_SCOPE_CLUSTER: k8smonitor.ScopeCluster,
	apiv1.K8SMetricScope_K8S_METRIC_SCOPE_NODE:    k8smonitor.ScopeNode,
	apiv1.K8SMetricScope_K8S_METRIC_SCOPE_POD:     k8smonitor.ScopePod,
}

var fields = map[apiv1.K8SMetricField]string{
	apiv1.K8SMetricField_K8S_METRIC_FIELD_CPU_CORES:                 k8smonitor.FieldCPUCores,
	apiv1.K8SMetricField_K8S_METRIC_FIELD_MEMORY_BYTES:              k8smonitor.FieldMemoryBytes,
	apiv1.K8SMetricField_K8S_METRIC_FIELD_CPU_PERCENT:               k8smonitor.FieldCPUPercent,
	apiv1.K8SMetricField_K8S_METRIC_FIELD_MEMORY_PERCENT:            k8smonitor.FieldMemoryPercent,
	apiv1.K8SMetricField_K8S_METRIC_FIELD_NODES_READY:               k8smonitor.FieldNodesReady,
	apiv1.K8SMetricField_K8S_METRIC_FIELD_PODS_RUNNING:              k8smonitor.FieldPodsRunning,
	apiv1.K8SMetricField_K8S_METRIC_FIELD_PODS_FAILING:              k8smonitor.FieldPodsFailing,
	apiv1.K8SMetricField_K8S_METRIC_FIELD_WARNING_EVENTS_PER_MINUTE: k8smonitor.FieldWarningEventsPerMinute,
}

// QueryClusterMetrics implements K8sMonitoringService.QueryClusterMetrics.
func (s *Service) QueryClusterMetrics(ctx context.Context, req *connect.Request[apiv1.QueryK8SClusterMetricsRequest]) (*connect.Response[apiv1.QueryK8SClusterMetricsResponse], error) {
	m := req.Msg
	id, _, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, err
	}
	scope, ok := scopes[m.GetScope()]
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid scope"))
	}
	if m.GetFrom() == nil || m.GetTo() == nil || m.GetFrom().CheckValid() != nil || m.GetTo().CheckValid() != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from and to are required"))
	}
	q := k8smonitor.MetricsQuery{ClusterID: id, From: m.GetFrom().AsTime(), To: m.GetTo().AsTime(),
		Step: time.Duration(m.GetStepSeconds()) * time.Second, Scope: scope, Objects: m.GetObjects()}
	if len(m.GetFields()) > len(fields) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many fields"))
	}
	for _, f := range m.GetFields() {
		name, ok := fields[f]
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid field"))
		}
		q.Fields = append(q.Fields, name)
	}
	res, err := s.d.Monitor.QueryMetrics(ctx, q)
	switch {
	case errors.Is(err, k8smonitor.ErrInvalidQuery):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case err != nil:
		s.d.Log.Error("k8s metrics query", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	out := &apiv1.QueryK8SClusterMetricsResponse{StepSeconds: uint32(res.Step / time.Second), Truncated: res.Truncated}
	for _, se := range res.Series {
		ps := &apiv1.K8SMetricSeries{Field: se.Field, Object: se.Object, Unit: se.Unit, Points: make([]*apiv1.K8SMetricPoint, 0, len(se.Points))}
		for _, p := range se.Points {
			ps.Points = append(ps.Points, &apiv1.K8SMetricPoint{Time: timestamppb.New(p.Time), Value: p.Value})
		}
		out.Series = append(out.Series, ps)
	}
	return connect.NewResponse(out), nil
}

// WatchClusterHealth implements K8sMonitoringService.WatchClusterHealth:
// the current health, then every new collection until the client leaves.
func (s *Service) WatchClusterHealth(ctx context.Context, req *connect.Request[apiv1.WatchK8SClusterHealthRequest], stream *connect.ServerStream[apiv1.WatchK8SClusterHealthResponse]) error {
	id, name, err := s.cluster(ctx, req.Msg.GetClusterId())
	if err != nil {
		return err
	}
	ch, cancel := s.d.Monitor.Subscribe(id)
	defer cancel()
	if err := stream.Send(&apiv1.WatchK8SClusterHealthResponse{Health: s.health(id, name)}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case h, ok := <-ch:
			if !ok {
				return nil
			}
			h.ClusterName = name
			if err := stream.Send(&apiv1.WatchK8SClusterHealthResponse{Health: HealthProto(h)}); err != nil {
				return err
			}
		}
	}
}

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

var states = map[string]apiv1.K8SHealthState{
	k8smonitor.StateUnknown:     apiv1.K8SHealthState_K8S_HEALTH_STATE_UNKNOWN,
	k8smonitor.StateHealthy:     apiv1.K8SHealthState_K8S_HEALTH_STATE_HEALTHY,
	k8smonitor.StateWarning:     apiv1.K8SHealthState_K8S_HEALTH_STATE_WARNING,
	k8smonitor.StateCritical:    apiv1.K8SHealthState_K8S_HEALTH_STATE_CRITICAL,
	k8smonitor.StateUnreachable: apiv1.K8SHealthState_K8S_HEALTH_STATE_UNREACHABLE,
}

func u32(n int) uint32 { return uint32(max(n, 0)) }

// ProblemProto converts a problem.
func ProblemProto(p k8smonitor.Problem) *apiv1.K8SProblem {
	return &apiv1.K8SProblem{Kind: p.Kind, Severity: p.Severity, Namespace: p.Namespace, Name: p.Name, Node: p.Node, Reason: p.Reason,
		Message: p.Message, Since: ts(p.Since), Value: p.Value}
}

// HealthProto converts a health document (problems are served by
// ListProblems).
func HealthProto(h k8smonitor.Health) *apiv1.K8SClusterHealth {
	st, ok := states[h.State]
	if !ok {
		st = apiv1.K8SHealthState_K8S_HEALTH_STATE_UNKNOWN
	}
	pb := &apiv1.K8SClusterHealth{ClusterId: h.ClusterID.String(), ClusterName: h.ClusterName, State: st, CheckedAt: ts(h.CheckedAt),
		AgentConnected: h.AgentConnected, ApiServerReachable: h.APIServerReachable, Error: h.Error, KubernetesVersion: h.KubernetesVersion,
		Distribution: h.Distribution, NodesTotal: u32(h.NodesTotal), NodesReady: u32(h.NodesReady), NodesUnschedulable: u32(h.NodesUnschedulable),
		PodsTotal: u32(h.PodsTotal), PodsRunning: u32(h.PodsRunning), PodsPending: u32(h.PodsPending), PodsFailing: u32(h.PodsFailing),
		PvcsPending: u32(h.PVCsPending), WarningEventsPerMinute: h.WarningEventsPerMinute, MetricsAvailable: h.MetricsAvailable,
		MetricsError: h.MetricsError, CpuUsageCores: h.CPUUsageCores, CpuAllocatableCores: h.CPUAllocatableCores,
		MemoryUsageBytes: h.MemoryUsageBytes, MemoryAllocatableBytes: h.MemoryAllocatableBytes, ProblemsTotal: u32(h.ProblemsTotal)}
	for _, c := range h.Certificates {
		pb.Certificates = append(pb.Certificates, &apiv1.K8SCertificateExpiry{Source: c.Source, Subject: c.Subject, NotAfter: ts(c.NotAfter),
			DaysLeft: int32(c.DaysLeft), IsCa: c.IsCA})
	}
	for _, k := range k8smonitor.ProblemKinds {
		if n := h.ProblemCounts[k]; n > 0 {
			pb.ProblemCounts = append(pb.ProblemCounts, &apiv1.K8SProblemCount{Kind: k, Count: u32(n)})
		}
	}
	return pb
}
