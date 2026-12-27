// Package provisioningapi implements the Connect handlers of
// ProvisioningService (proto/zenitdeck/api/v1/provisioning.proto) on top of
// panel/internal/provisioning.
//
// Access (Policy, SECURITY.md 3): reads (distributions, snapshots, runs)
// read-only; preflight, upgrade and on-demand snapshots operator (routine
// operation of an existing cluster, the upgrade is guarded by health checks
// and a safety snapshot); create, join, remove and restore admin (they change
// which servers run Kubernetes, or roll the whole cluster back).
//
// Destructive plans (remove, restore) are dangerous actions (SECURITY.md
// 4.6): confirm_name == cluster name and a fresh second factor are checked
// here, in the backend, from the stored plan (not from the request). Every
// state-changing call (plan, confirm, preflight with agent actions) is
// audited with its result; S3 credentials never appear in audit details.
package provisioningapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioning"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of ProvisioningService (merge into
// api.Policy()).
func Policy() map[string]auth.Access {
	return map[string]auth.Access{
		apiv1connect.ProvisioningServiceGetDistributionsProcedure:     {MinRole: auth.RoleReadonly},
		apiv1connect.ProvisioningServiceListSnapshotsProcedure:        {MinRole: auth.RoleReadonly},
		apiv1connect.ProvisioningServiceGetProvisioningRunProcedure:   {MinRole: auth.RoleReadonly},
		apiv1connect.ProvisioningServiceListProvisioningRunsProcedure: {MinRole: auth.RoleReadonly},
		apiv1connect.ProvisioningServicePreflightClusterProcedure:     {MinRole: auth.RoleOperator},
		apiv1connect.ProvisioningServicePlanUpgradeProcedure:          {MinRole: auth.RoleOperator},
		apiv1connect.ProvisioningServiceUpgradeClusterProcedure:       {MinRole: auth.RoleOperator},
		apiv1connect.ProvisioningServiceCreateSnapshotProcedure:       {MinRole: auth.RoleOperator},
		apiv1connect.ProvisioningServicePlanCreateClusterProcedure:    {MinRole: auth.RoleAdmin},
		apiv1connect.ProvisioningServiceCreateClusterProcedure:        {MinRole: auth.RoleAdmin},
		apiv1connect.ProvisioningServicePlanJoinProcedure:             {MinRole: auth.RoleAdmin},
		apiv1connect.ProvisioningServiceJoinNodesProcedure:            {MinRole: auth.RoleAdmin},
		apiv1connect.ProvisioningServicePlanRemoveProcedure:           {MinRole: auth.RoleAdmin},
		apiv1connect.ProvisioningServiceRemoveNodesProcedure:          {MinRole: auth.RoleAdmin},
		apiv1connect.ProvisioningServiceRestoreSnapshotProcedure:      {MinRole: auth.RoleAdmin},
	}
}

// Backend is the subset of *provisioning.Manager used by the handlers.
type Backend interface {
	Config() provisioning.Config
	Distributions() []provisioning.DistributionInfo
	Preflight(ctx context.Context, dist string, raw json.RawMessage, in []provisioning.MemberInput) (clustertypes.PreflightReport, error)
	PlanCreate(ctx context.Context, in provisioning.CreateInput, a provisioning.Actor) (provisioning.Run, clustertypes.PreflightReport, error)
	PlanJoin(ctx context.Context, clusterID uuid.UUID, in []provisioning.MemberInput, a provisioning.Actor) (provisioning.Run, clustertypes.PreflightReport, error)
	PlanRemove(ctx context.Context, clusterID uuid.UUID, serverIDs []uuid.UUID, a provisioning.Actor) (provisioning.Run, error)
	PlanUpgrade(ctx context.Context, clusterID uuid.UUID, target string, s provisioning.StrategyInput, a provisioning.Actor) (provisioning.Run, error)
	PlanBackup(ctx context.Context, clusterID uuid.UUID, storage string, a provisioning.Actor) (provisioning.Run, error)
	PlanRestore(ctx context.Context, clusterID, snapshotID uuid.UUID, a provisioning.Actor) (provisioning.Run, provisioning.Snapshot, error)
	Confirm(ctx context.Context, tx pgx.Tx, runID uuid.UUID, op kubedist.Operation, a provisioning.Actor) (provisioning.Run, error)
	GetRun(ctx context.Context, id uuid.UUID) (provisioning.Run, error)
	ListRuns(ctx context.Context, clusterID uuid.NullUUID, limit int) ([]provisioning.Run, error)
	GetCluster(ctx context.Context, id uuid.UUID) (provisioning.Cluster, error)
	ListSnapshots(ctx context.Context, clusterID uuid.UUID, limit int) ([]provisioning.Snapshot, error)
}

var _ Backend = (*provisioning.Manager)(nil)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Options configures the handlers.
type Options struct {
	// FreshMFAWindow is auth.fresh_mfa_window of the panel configuration.
	FreshMFAWindow time.Duration
}

// Service implements apiv1connect.ProvisioningServiceHandler.
type Service struct {
	b     Backend
	audit Auditor
	inTx  func(ctx context.Context, fn func(pgx.Tx) error) error
	opts  Options
	log   *slog.Logger
	now   func() time.Time
}

var _ apiv1connect.ProvisioningServiceHandler = (*Service)(nil)

// NewService returns the handlers.
func NewService(pool *pgxpool.Pool, b Backend, al Auditor, log *slog.Logger, opts Options) (*Service, error) {
	if pool == nil {
		return nil, errors.New("provisioningapi: pool is required")
	}
	return newService(b, al, log, opts, func(ctx context.Context, fn func(pgx.Tx) error) error { return pgx.BeginFunc(ctx, pool, fn) })
}

func newService(b Backend, al Auditor, log *slog.Logger, opts Options, inTx func(context.Context, func(pgx.Tx) error) error) (*Service, error) {
	if b == nil || al == nil || inTx == nil {
		return nil, errors.New("provisioningapi: backend, auditor and transaction runner are required")
	}
	if opts.FreshMFAWindow <= 0 {
		return nil, errors.New("provisioningapi: FreshMFAWindow must be positive")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{b: b, audit: al, opts: opts, log: log.With("component", "provisioningapi"), now: time.Now, inTx: inTx}, nil
}

// Input limits (SECURITY.md 4.3).
const (
	maxConfigJSON = 64 << 10
	maxListLimit  = 500
	maxVersionLen = 64
)

// GetDistributions implements ProvisioningServiceHandler.
func (s *Service) GetDistributions(context.Context, *connect.Request[apiv1.ProvGetDistributionsRequest]) (*connect.Response[apiv1.ProvGetDistributionsResponse], error) {
	out := &apiv1.ProvGetDistributionsResponse{}
	for _, d := range s.b.Distributions() {
		out.Distributions = append(out.Distributions, &apiv1.ProvDistribution{Name: d.Name, Versions: d.Versions,
			DefaultVersion: d.DefaultVersion, ConfigSchemaJson: string(d.ConfigSchema), Cnis: d.CNIs, Ingresses: d.Ingresses,
			StorageClasses: d.StorageClasses, Capabilities: d.Capabilities, ArtifactMirrorUrl: d.ArtifactMirrorURL})
	}
	return connect.NewResponse(out), nil
}

// PreflightCluster implements ProvisioningServiceHandler.
func (s *Service) PreflightCluster(ctx context.Context, req *connect.Request[apiv1.ProvPreflightClusterRequest]) (*connect.Response[apiv1.ProvPreflightClusterResponse], error) {
	m := req.Msg
	p := principal(ctx)
	entry := actorEntry(ctx, p, "k8s.provision.preflight", "k8s_cluster", "")
	entry.Details["distribution"] = m.GetDistribution()
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	dist, raw, members, err := s.specInput(m.GetDistribution(), m.GetConfigJson(), m.GetMembers())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["members"] = membersDetail(members)
	rep, err := s.b.Preflight(ctx, dist, raw, members)
	if err != nil {
		return nil, s.fail(ctx, entry, s.mapErr("preflight", err))
	}
	entry.Details["ok"] = rep.OK()
	s.write(ctx, entry)
	return connect.NewResponse(&apiv1.ProvPreflightClusterResponse{Report: reportToProto(rep)}), nil
}

// PlanCreateCluster implements ProvisioningServiceHandler. A blocking
// preflight failure is returned as a response with the report and no plan.
func (s *Service) PlanCreateCluster(ctx context.Context, req *connect.Request[apiv1.ProvPlanCreateClusterRequest]) (*connect.Response[apiv1.ProvPlanCreateClusterResponse], error) {
	m := req.Msg
	p := principal(ctx)
	entry := actorEntry(ctx, p, "k8s.provision.plan_create", "k8s_cluster", "")
	entry.Details["name"], entry.Details["distribution"] = m.GetName(), m.GetDistribution()
	if p.Role < auth.RoleAdmin {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "admin role required")
	}
	dist, raw, members, err := s.specInput(m.GetDistribution(), m.GetConfigJson(), m.GetMembers())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["members"], entry.Details["config"] = membersDetail(members), raw
	entry.Details["s3_credentials"] = m.GetS3Credentials() != nil
	in := provisioning.CreateInput{Name: m.GetName(), Distribution: dist, Config: raw, Members: members}
	if c := m.GetS3Credentials(); c != nil {
		in.S3AccessKey, in.S3SecretKey = c.GetAccessKey(), c.GetSecretKey()
	}
	run, rep, err := s.b.PlanCreate(ctx, in, actor(p))
	if resp, ok := s.preflightFailed(ctx, entry, rep, err); ok {
		return connect.NewResponse(&apiv1.ProvPlanCreateClusterResponse{Report: resp}), nil
	}
	if err != nil {
		return nil, s.fail(ctx, entry, s.mapErr("plan create", err))
	}
	s.planned(ctx, entry, run)
	return connect.NewResponse(&apiv1.ProvPlanCreateClusterResponse{Plan: planToProto(run), Report: reportToProto(rep)}), nil
}

// CreateCluster implements ProvisioningServiceHandler.
func (s *Service) CreateCluster(ctx context.Context, req *connect.Request[apiv1.ProvCreateClusterRequest]) (*connect.Response[apiv1.ProvCreateClusterResponse], error) {
	run, err := s.confirm(ctx, "k8s.provision.create", auth.RoleAdmin, kubedist.OperationCreate, req.Msg.GetRunId(), req.Msg.GetConfirm(), "")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ProvCreateClusterResponse{Run: runToProto(run)}), nil
}

// PlanJoin implements ProvisioningServiceHandler.
func (s *Service) PlanJoin(ctx context.Context, req *connect.Request[apiv1.ProvPlanJoinRequest]) (*connect.Response[apiv1.ProvPlanJoinResponse], error) {
	m := req.Msg
	p := principal(ctx)
	entry := actorEntry(ctx, p, "k8s.provision.plan_join", "k8s_cluster", m.GetClusterId())
	if p.Role < auth.RoleAdmin {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "admin role required")
	}
	id, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	members, err := s.membersInput(m.GetMembers())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["members"] = membersDetail(members)
	run, rep, err := s.b.PlanJoin(ctx, id, members, actor(p))
	if resp, ok := s.preflightFailed(ctx, entry, rep, err); ok {
		return connect.NewResponse(&apiv1.ProvPlanJoinResponse{Report: resp}), nil
	}
	if err != nil {
		return nil, s.fail(ctx, entry, s.mapErr("plan join", err))
	}
	s.planned(ctx, entry, run)
	return connect.NewResponse(&apiv1.ProvPlanJoinResponse{Plan: planToProto(run), Report: reportToProto(rep)}), nil
}

// JoinNodes implements ProvisioningServiceHandler.
func (s *Service) JoinNodes(ctx context.Context, req *connect.Request[apiv1.ProvJoinNodesRequest]) (*connect.Response[apiv1.ProvJoinNodesResponse], error) {
	run, err := s.confirm(ctx, "k8s.provision.join", auth.RoleAdmin, kubedist.OperationJoin, req.Msg.GetRunId(), req.Msg.GetConfirm(), "")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ProvJoinNodesResponse{Run: runToProto(run)}), nil
}

// PlanRemove implements ProvisioningServiceHandler.
func (s *Service) PlanRemove(ctx context.Context, req *connect.Request[apiv1.ProvPlanRemoveRequest]) (*connect.Response[apiv1.ProvPlanRemoveResponse], error) {
	m := req.Msg
	p := principal(ctx)
	entry := actorEntry(ctx, p, "k8s.provision.plan_remove", "k8s_cluster", m.GetClusterId())
	if p.Role < auth.RoleAdmin {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "admin role required")
	}
	id, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	if n := len(m.GetServerIds()); n == 0 || n > s.b.Config().MaxNodes {
		return nil, s.fail(ctx, entry, invalid(fmt.Errorf("between 1 and %d server ids", s.b.Config().MaxNodes)))
	}
	ids := make([]uuid.UUID, len(m.GetServerIds()))
	for i, x := range m.GetServerIds() {
		if ids[i], err = parseID(x, "server id"); err != nil {
			return nil, s.fail(ctx, entry, err)
		}
	}
	entry.Details["server_ids"] = m.GetServerIds()
	run, err := s.b.PlanRemove(ctx, id, ids, actor(p))
	if err != nil {
		return nil, s.fail(ctx, entry, s.mapErr("plan remove", err))
	}
	s.planned(ctx, entry, run)
	return connect.NewResponse(&apiv1.ProvPlanRemoveResponse{Plan: planToProto(run)}), nil
}

// RemoveNodes implements ProvisioningServiceHandler (destructive).
func (s *Service) RemoveNodes(ctx context.Context, req *connect.Request[apiv1.ProvRemoveNodesRequest]) (*connect.Response[apiv1.ProvRemoveNodesResponse], error) {
	m := req.Msg
	run, err := s.confirm(ctx, "k8s.provision.remove", auth.RoleAdmin, kubedist.OperationRemove, m.GetRunId(), m.GetConfirm(), m.GetConfirmName())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ProvRemoveNodesResponse{Run: runToProto(run)}), nil
}

// PlanUpgrade implements ProvisioningServiceHandler.
func (s *Service) PlanUpgrade(ctx context.Context, req *connect.Request[apiv1.ProvPlanUpgradeRequest]) (*connect.Response[apiv1.ProvPlanUpgradeResponse], error) {
	m := req.Msg
	p := principal(ctx)
	entry := actorEntry(ctx, p, "k8s.provision.plan_upgrade", "k8s_cluster", m.GetClusterId())
	entry.Details["target_version"] = m.GetTargetVersion()
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	id, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	if v := m.GetTargetVersion(); v == "" || len(v) > maxVersionLen {
		return nil, s.fail(ctx, entry, invalid(errors.New("invalid target version")))
	}
	st := m.GetStrategy()
	si := provisioning.StrategyInput{BatchSize: 1}
	if st != nil {
		si = provisioning.StrategyInput{BatchSize: int(st.GetBatchSize()), MaxFailures: int(st.GetMaxFailures()),
			PauseBetweenSeconds: int(st.GetPauseBetweenSeconds()), HealthWaitSeconds: int(st.GetHealthWaitSeconds())}
	}
	entry.Details["strategy"] = map[string]int{"batch_size": si.BatchSize, "max_failures": si.MaxFailures,
		"pause_between_seconds": si.PauseBetweenSeconds, "health_wait_seconds": si.HealthWaitSeconds}
	run, err := s.b.PlanUpgrade(ctx, id, m.GetTargetVersion(), si, actor(p))
	if err != nil {
		return nil, s.fail(ctx, entry, s.mapErr("plan upgrade", err))
	}
	s.planned(ctx, entry, run)
	return connect.NewResponse(&apiv1.ProvPlanUpgradeResponse{Plan: planToProto(run)}), nil
}

// UpgradeCluster implements ProvisioningServiceHandler.
func (s *Service) UpgradeCluster(ctx context.Context, req *connect.Request[apiv1.ProvUpgradeClusterRequest]) (*connect.Response[apiv1.ProvUpgradeClusterResponse], error) {
	run, err := s.confirm(ctx, "k8s.provision.upgrade", auth.RoleOperator, kubedist.OperationUpgrade, req.Msg.GetRunId(), req.Msg.GetConfirm(), "")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ProvUpgradeClusterResponse{Run: runToProto(run)}), nil
}

// ListSnapshots implements ProvisioningServiceHandler.
func (s *Service) ListSnapshots(ctx context.Context, req *connect.Request[apiv1.ProvListSnapshotsRequest]) (*connect.Response[apiv1.ProvListSnapshotsResponse], error) {
	id, err := parseID(req.Msg.GetClusterId(), "cluster id")
	if err != nil {
		return nil, err
	}
	limit, err := listLimit(req.Msg.GetLimit(), 100)
	if err != nil {
		return nil, err
	}
	c, err := s.b.GetCluster(ctx, id)
	if err != nil {
		return nil, s.mapErr("get cluster", err)
	}
	snaps, err := s.b.ListSnapshots(ctx, id, limit)
	if err != nil {
		return nil, s.mapErr("list snapshots", err)
	}
	out := &apiv1.ProvListSnapshotsResponse{SyncedAt: ts(c.SnapshotsSyncedAt)}
	for _, sn := range snaps {
		out.Snapshots = append(out.Snapshots, snapshotToProto(sn))
	}
	return connect.NewResponse(out), nil
}

// CreateSnapshot implements ProvisioningServiceHandler: plans and confirms
// an on-demand snapshot in one call (not destructive).
func (s *Service) CreateSnapshot(ctx context.Context, req *connect.Request[apiv1.ProvCreateSnapshotRequest]) (*connect.Response[apiv1.ProvCreateSnapshotResponse], error) {
	m := req.Msg
	p := principal(ctx)
	entry := actorEntry(ctx, p, "k8s.provision.snapshot", "k8s_cluster", m.GetClusterId())
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	id, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	storage := m.GetStorage()
	if storage == "" {
		storage = kubedist.StorageLocal
	}
	if storage != kubedist.StorageLocal && storage != kubedist.StorageS3 {
		return nil, s.fail(ctx, entry, invalid(errors.New("storage must be local or s3")))
	}
	entry.Details["storage"] = storage
	planned, err := s.b.PlanBackup(ctx, id, storage, actor(p))
	if err != nil {
		return nil, s.fail(ctx, entry, s.mapErr("plan backup", err))
	}
	entry.Details["run_id"] = planned.ID.String()
	run, err := s.confirmTx(ctx, entry, planned.ID, kubedist.OperationBackup, p)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ProvCreateSnapshotResponse{Run: runToProto(run)}), nil
}

// RestoreSnapshot implements ProvisioningServiceHandler (destructive).
func (s *Service) RestoreSnapshot(ctx context.Context, req *connect.Request[apiv1.ProvRestoreSnapshotRequest]) (*connect.Response[apiv1.ProvRestoreSnapshotResponse], error) {
	m := req.Msg
	p := principal(ctx)
	if !m.GetPlanOnly() {
		if p.Role < auth.RoleAdmin {
			return nil, s.deny(ctx, actorEntry(ctx, p, "k8s.provision.restore", "k8s_cluster", m.GetClusterId()), connect.CodePermissionDenied, "admin role required")
		}
		clusterID, err := parseID(m.GetClusterId(), "cluster id")
		if err != nil {
			return nil, err
		}
		run, err := s.confirm(ctx, "k8s.provision.restore", auth.RoleAdmin, kubedist.OperationRestore, m.GetRunId(), m.GetConfirm(), m.GetConfirmName(),
			func(r provisioning.Run) error {
				if r.ClusterID != clusterID {
					return invalid(errors.New("the plan belongs to another cluster"))
				}
				return nil
			})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&apiv1.ProvRestoreSnapshotResponse{Plan: planToProto(run), Run: runToProto(run)}), nil
	}
	entry := actorEntry(ctx, p, "k8s.provision.plan_restore", "k8s_cluster", m.GetClusterId())
	entry.Details["snapshot_id"] = m.GetSnapshotId()
	if p.Role < auth.RoleAdmin {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "admin role required")
	}
	id, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	sid, err := parseID(m.GetSnapshotId(), "snapshot id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	run, snap, err := s.b.PlanRestore(ctx, id, sid, actor(p))
	if err != nil {
		return nil, s.fail(ctx, entry, s.mapErr("plan restore", err))
	}
	entry.Details["snapshot_location"] = snap.Location
	s.planned(ctx, entry, run)
	return connect.NewResponse(&apiv1.ProvRestoreSnapshotResponse{Plan: planToProto(run)}), nil
}

// GetProvisioningRun implements ProvisioningServiceHandler.
func (s *Service) GetProvisioningRun(ctx context.Context, req *connect.Request[apiv1.GetProvisioningRunRequest]) (*connect.Response[apiv1.GetProvisioningRunResponse], error) {
	id, err := parseID(req.Msg.GetRunId(), "run id")
	if err != nil {
		return nil, err
	}
	run, err := s.b.GetRun(ctx, id)
	if err != nil {
		return nil, s.mapErr("get run", err)
	}
	return connect.NewResponse(&apiv1.GetProvisioningRunResponse{Run: runToProto(run)}), nil
}

// ListProvisioningRuns implements ProvisioningServiceHandler.
func (s *Service) ListProvisioningRuns(ctx context.Context, req *connect.Request[apiv1.ListProvisioningRunsRequest]) (*connect.Response[apiv1.ListProvisioningRunsResponse], error) {
	var cid uuid.NullUUID
	if x := req.Msg.GetClusterId(); x != "" {
		id, err := parseID(x, "cluster id")
		if err != nil {
			return nil, err
		}
		cid = uuid.NullUUID{UUID: id, Valid: true}
	}
	limit, err := listLimit(req.Msg.GetLimit(), 50)
	if err != nil {
		return nil, err
	}
	runs, err := s.b.ListRuns(ctx, cid, limit)
	if err != nil {
		return nil, s.mapErr("list runs", err)
	}
	out := &apiv1.ListProvisioningRunsResponse{}
	for _, r := range runs {
		out.Runs = append(out.Runs, runToProto(r))
	}
	return connect.NewResponse(out), nil
}

// confirm confirms a stored plan. Destructive plans (decided by the stored
// plan) require confirmName == cluster name and a fresh second factor.
func (s *Service) confirm(ctx context.Context, action string, minRole auth.Role, op kubedist.Operation, runID string, confirmed bool, confirmName string,
	checks ...func(provisioning.Run) error) (provisioning.Run, error) {
	p := principal(ctx)
	entry := actorEntry(ctx, p, action, "k8s_cluster", "")
	entry.Details["run_id"] = runID
	if p.Role < minRole {
		return provisioning.Run{}, s.deny(ctx, entry, connect.CodePermissionDenied, minRole.String()+" role required")
	}
	id, err := parseID(runID, "run id")
	if err != nil {
		return provisioning.Run{}, s.fail(ctx, entry, err)
	}
	if !confirmed {
		return provisioning.Run{}, s.fail(ctx, entry, invalid(errors.New("confirm must be true")))
	}
	run, err := s.b.GetRun(ctx, id)
	if err != nil {
		return provisioning.Run{}, s.fail(ctx, entry, s.mapErr("get run", err))
	}
	entry.TargetID = run.ClusterID.String()
	entry.Details["cluster_name"] = run.ClusterName
	entry.Details["operation"] = string(run.Operation)
	entry.Details["summary"] = run.Plan.Summary
	entry.Details["destructive"] = run.Plan.Destructive || run.Destructive
	if run.Operation != op {
		return run, s.fail(ctx, entry, invalid(fmt.Errorf("the plan is a %s plan", run.Operation)))
	}
	for _, c := range checks {
		if err := c(run); err != nil {
			return run, s.fail(ctx, entry, err)
		}
	}
	if run.Plan.Destructive || run.Destructive {
		entry.Details["confirm_name"] = confirmName
		switch {
		case run.ClusterName == "" || confirmName != run.ClusterName:
			return run, s.deny(ctx, entry, connect.CodeFailedPrecondition, "confirm_name does not match the cluster name")
		case !freshMFACtx(ctx, p, s.now(), s.opts.FreshMFAWindow):
			return run, s.deny(ctx, entry, connect.CodePermissionDenied, auth.FreshMFAMessage)
		}
	}
	return s.confirmTx(ctx, entry, id, op, p)
}

// freshMFACtx checks Principal.FreshMFA and additionally rejects non-dangerous
// API tokens even if a caller constructed a principal with a recent MFAAt.
func freshMFACtx(ctx context.Context, p auth.Principal, now time.Time, window time.Duration) bool {
	if tok, ok := auth.APITokenFrom(ctx); ok && !tok.Dangerous {
		return false
	}
	return p.FreshMFA(now, window)
}

// confirmTx confirms the run and writes the audit entry in one transaction.
func (s *Service) confirmTx(ctx context.Context, entry audit.Entry, id uuid.UUID, op kubedist.Operation, p auth.Principal) (provisioning.Run, error) {
	var run provisioning.Run
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		if run, err = s.b.Confirm(ctx, tx, id, op, actor(p)); err != nil {
			return err
		}
		entry.TargetID = run.ClusterID.String()
		if run.JobID.Valid {
			entry.Details["job_id"] = run.JobID.UUID.String()
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return run, s.fail(ctx, entry, s.mapErr("confirm run", err))
	}
	return run, nil
}

// specInput validates distribution, configuration and members.
func (s *Service) specInput(dist, cfg string, ms []*apiv1.ProvMember) (string, json.RawMessage, []provisioning.MemberInput, error) {
	if dist != kubedist.TypeK3s && dist != kubedist.TypeRKE2 {
		return "", nil, nil, invalid(errors.New("distribution must be k3s or rke2"))
	}
	trimmed := strings.TrimSpace(cfg)
	if len(cfg) == 0 || len(cfg) > maxConfigJSON || !strings.HasPrefix(trimmed, "{") || strings.ContainsRune(cfg, 0) || !json.Valid([]byte(cfg)) {
		return "", nil, nil, invalid(fmt.Errorf("config_json must be a JSON object of at most %d bytes", maxConfigJSON))
	}
	members, err := s.membersInput(ms)
	if err != nil {
		return "", nil, nil, err
	}
	return dist, json.RawMessage(cfg), members, nil
}

func (s *Service) membersInput(ms []*apiv1.ProvMember) ([]provisioning.MemberInput, error) {
	limit := s.b.Config().MaxNodes
	if len(ms) == 0 || len(ms) > limit {
		return nil, invalid(fmt.Errorf("between 1 and %d members", limit))
	}
	out := make([]provisioning.MemberInput, len(ms))
	for i, m := range ms {
		id, err := parseID(m.GetServerId(), "server id")
		if err != nil {
			return nil, err
		}
		var role string
		switch m.GetRole() {
		case apiv1.ProvNodeRole_PROV_NODE_ROLE_CONTROL_PLANE:
			role = kubedist.RoleControlPlane
		case apiv1.ProvNodeRole_PROV_NODE_ROLE_WORKER:
			role = kubedist.RoleWorker
		default:
			return nil, invalid(errors.New("member role must be control-plane or worker"))
		}
		out[i] = provisioning.MemberInput{ServerID: id, Role: role}
	}
	return out, nil
}

// preflightFailed audits and converts a blocking preflight failure.
func (s *Service) preflightFailed(ctx context.Context, entry audit.Entry, rep clustertypes.PreflightReport, err error) (*apiv1.ProvPreflightReport, bool) {
	var pe *provisioning.PreflightError
	if !errors.As(err, &pe) {
		return nil, false
	}
	entry.Result, entry.Error = audit.ResultError, clipMsg(pe.Error())
	entry.Details["failed_checks"] = failedChecks(pe.Report)
	s.write(ctx, entry)
	return reportToProto(pe.Report), true
}

// planned audits a stored plan.
func (s *Service) planned(ctx context.Context, entry audit.Entry, run provisioning.Run) {
	entry.TargetID = run.ClusterID.String()
	entry.Details["run_id"] = run.ID.String()
	entry.Details["summary"] = run.Plan.Summary
	entry.Details["destructive"] = run.Plan.Destructive || run.Destructive
	entry.Details["steps"] = len(run.Plan.Steps)
	s.write(ctx, entry)
}

func (s *Service) write(ctx context.Context, e audit.Entry) {
	if err := s.audit.Write(ctx, e); err != nil {
		s.log.Error("audit", "action", e.Action, "err", err)
	}
}

// fail audits a failed request (result error) and returns err.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	msg := "internal error"
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		msg = cerr.Message()
	}
	e.Result, e.Error = audit.ResultError, clipMsg(msg)
	s.write(ctx, e)
	return err
}

// deny audits a refused request (result denied).
func (s *Service) deny(ctx context.Context, e audit.Entry, code connect.Code, msg string) error {
	e.Result, e.Error = audit.ResultDenied, msg
	s.write(ctx, e)
	return connect.NewError(code, errors.New(msg))
}

// mapErr maps manager errors to Connect errors (internal errors are logged
// and hidden).
func (s *Service) mapErr(what string, err error) error {
	var cerr *connect.Error
	switch {
	case errors.As(err, &cerr):
		return err
	case errors.Is(err, provisioning.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New(clipMsg(err.Error())))
	case errors.Is(err, provisioning.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, errors.New(clipMsg(err.Error())))
	case errors.Is(err, provisioning.ErrPrecondition):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(clipMsg(err.Error())))
	case errors.Is(err, provisioning.ErrConflict):
		return connect.NewError(connect.CodeAlreadyExists, errors.New(clipMsg(err.Error())))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New(what+": timed out"))
	}
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func clipMsg(s string) string {
	clean := textutil.Clean(s, 0)
	if len(clean) > 1000 {
		return textutil.Truncate(clean, 1000) + "…"
	}
	return clean
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil || len(s) != 36 {
		return uuid.Nil, invalid(fmt.Errorf("invalid %s", what))
	}
	return id, nil
}

func listLimit(v int32, def int) (int, error) {
	switch {
	case v == 0:
		return def, nil
	case v < 0 || v > maxListLimit:
		return 0, invalid(fmt.Errorf("limit must be between 1 and %d", maxListLimit))
	}
	return int(v), nil
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func actor(p auth.Principal) provisioning.Actor {
	return provisioning.Actor{UserID: p.UserID, Username: p.Username}
}

func actorEntry(ctx context.Context, p auth.Principal, action, kind, id string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}

func membersDetail(ms []provisioning.MemberInput) []map[string]string {
	out := make([]map[string]string, len(ms))
	for i, m := range ms {
		out[i] = map[string]string{"server_id": m.ServerID.String(), "role": m.Role}
	}
	return out
}

func failedChecks(r clustertypes.PreflightReport) []string {
	var out []string
	for _, c := range r.Checks {
		if !c.OK && c.Blocking {
			out = append(out, clipMsg(c.Name+" "+c.ServerID+": "+c.Message))
		}
	}
	return out
}
