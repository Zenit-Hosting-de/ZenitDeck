package clusterapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// --- conversions -----------------------------------------------------------------

func clusterToProto(c sqlc.LogicalCluster, members int) *apiv1.LogicalCluster {
	return &apiv1.LogicalCluster{Id: c.ID.String(), Name: c.Name, Type: c.Type, Description: c.Description,
		ConfigJson: string(c.Config), MemberCount: clampU32(members), CreatedBy: c.CreatedBy,
		CreatedAt: ts(c.CreatedAt), UpdatedAt: ts(c.UpdatedAt)}
}

func serverStatus(dbStatus string, connected bool) apiv1.ServerStatus {
	if connected {
		return apiv1.ServerStatus_SERVER_STATUS_ONLINE
	}
	switch dbStatus {
	case "online", "offline":
		return apiv1.ServerStatus_SERVER_STATUS_OFFLINE
	}
	return apiv1.ServerStatus_SERVER_STATUS_UNSPECIFIED
}

func (s *Service) memberToProto(m sqlc.ListClusterMembersRow, now time.Time) *apiv1.ClusterMember {
	connected := s.d.Agents.IsConnected(m.ServerID)
	out := &apiv1.ClusterMember{ServerId: m.ServerID.String(), ServerName: m.ServerName, Roles: m.Roles,
		Status: serverStatus(m.ServerStatus, connected), Connected: connected, AddedAt: ts(m.AddedAt)}
	if m.MaintenanceUntil != nil && m.MaintenanceUntil.After(now) {
		out.MaintenanceUntil, out.MaintenanceReason = ts(*m.MaintenanceUntil), m.MaintenanceReason
	}
	return out
}

func itemToProto(it sqlc.ClusterConfigItem) *apiv1.ConfigItem {
	return &apiv1.ConfigItem{Id: it.ID.String(), ClusterId: it.ClusterID.String(), Name: it.Name, Kind: it.Kind,
		SpecJson: string(it.Spec), Roles: it.Roles, Version: clampU32(int(it.Version)), UpdatedBy: it.UpdatedBy,
		UpdatedAt: ts(it.UpdatedAt)}
}

func healthStateToProto(st clustertypes.State) apiv1.ClusterHealthState {
	switch st {
	case clustertypes.StateHealthy:
		return apiv1.ClusterHealthState_CLUSTER_HEALTH_STATE_HEALTHY
	case clustertypes.StateDegraded:
		return apiv1.ClusterHealthState_CLUSTER_HEALTH_STATE_DEGRADED
	case clustertypes.StateCritical:
		return apiv1.ClusterHealthState_CLUSTER_HEALTH_STATE_CRITICAL
	case clustertypes.StateEmpty:
		return apiv1.ClusterHealthState_CLUSTER_HEALTH_STATE_EMPTY
	}
	return apiv1.ClusterHealthState_CLUSTER_HEALTH_STATE_UNSPECIFIED
}

// --- validation ------------------------------------------------------------------

type memberInput struct {
	ID    uuid.UUID
	Roles []string
}

// membersFromProto validates member specs (ids, duplicates, roles).
func membersFromProto(in []*apiv1.MemberSpec, maxN int) ([]memberInput, error) {
	if len(in) > maxN {
		return nil, invalidf("at most %d members", maxN)
	}
	seen := map[uuid.UUID]bool{}
	out := make([]memberInput, 0, len(in))
	for _, m := range in {
		id, err := parseID(m.GetServerId(), "server id")
		if err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, invalidf("server %s listed twice", id)
		}
		seen[id] = true
		roles, err := clustertypes.NormalizeRoles(m.GetRoles())
		if err != nil {
			return nil, invalid(err)
		}
		if roles == nil {
			roles = []string{}
		}
		out = append(out, memberInput{ID: id, Roles: roles})
	}
	return out, nil
}

// checkServersExist reports a NotFound error naming the first missing server.
func (s *Service) checkServersExist(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.q.GetServersByIDs(ctx, ids)
	if err != nil {
		return s.internal("get servers", err)
	}
	have := map[uuid.UUID]bool{}
	for _, r := range rows {
		have[r.ID] = true
	}
	for _, id := range ids {
		if !have[id] {
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("server %s not found", id))
		}
	}
	return nil
}

// validateConfig validates the type configuration with the provider.
func (s *Service) validateConfig(p clustertypes.Provider, raw string) ([]byte, error) {
	if raw == "" {
		raw = "{}"
	}
	if len(raw) > s.cfg.MaxConfigBytes {
		return nil, invalidf("config_json larger than %d bytes", s.cfg.MaxConfigBytes)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return nil, invalidf("config_json must be a JSON object")
	}
	if cv, ok := p.(clustertypes.ConfigValidator); ok {
		out, err := cv.ValidateConfig(json.RawMessage(raw))
		if err != nil {
			return nil, invalid(fmt.Errorf("config_json: %w", err))
		}
		return out, nil
	}
	return []byte(raw), nil
}

func (s *Service) validateClusterName(name string) (string, error) {
	if !clusterNameRe.MatchString(name) {
		return "", invalidf("name must match %s", clusterNameRe)
	}
	return name, nil
}

func (s *Service) getCluster(ctx context.Context, raw string) (sqlc.LogicalCluster, error) {
	id, err := parseID(raw, "cluster id")
	if err != nil {
		return sqlc.LogicalCluster{}, err
	}
	c, err := s.q.GetLogicalCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.LogicalCluster{}, notFound("cluster")
	}
	if err != nil {
		return sqlc.LogicalCluster{}, s.internal("get cluster", err)
	}
	return c, nil
}

func (s *Service) provider(typ string) (clustertypes.Provider, error) {
	p, ok := s.d.Types.Get(typ)
	if !ok {
		return nil, invalidf("unknown cluster type %q", typ)
	}
	return p, nil
}

func (s *Service) membersProto(ctx context.Context, clusterID uuid.UUID) ([]*apiv1.ClusterMember, error) {
	rows, err := s.q.ListClusterMembers(ctx, clusterID)
	if err != nil {
		return nil, s.internal("list members", err)
	}
	now := s.now()
	out := make([]*apiv1.ClusterMember, 0, len(rows))
	for _, m := range rows {
		out = append(out, s.memberToProto(m, now))
	}
	return out, nil
}

// --- clusters ----------------------------------------------------------------------

// ListClusters implements LogicalClusterServiceHandler.
func (s *Service) ListClusters(ctx context.Context, req *connect.Request[apiv1.ListClustersRequest]) (*connect.Response[apiv1.ListClustersResponse], error) {
	var only map[uuid.UUID]bool
	if raw := req.Msg.GetServerId(); raw != "" {
		id, err := parseID(raw, "server id")
		if err != nil {
			return nil, err
		}
		rows, err := s.q.ListClustersOfServer(ctx, id)
		if err != nil {
			return nil, s.internal("list clusters of server", err)
		}
		only = map[uuid.UUID]bool{}
		for _, r := range rows {
			only[r.ID] = true
		}
	}
	rows, err := s.q.ListLogicalClusters(ctx)
	if err != nil {
		return nil, s.internal("list clusters", err)
	}
	out := &apiv1.ListClustersResponse{}
	for _, r := range rows {
		if only != nil && !only[r.ID] {
			continue
		}
		out.Clusters = append(out.Clusters, clusterToProto(sqlc.LogicalCluster{ID: r.ID, Name: r.Name, Type: r.Type,
			Description: r.Description, Config: r.Config, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt},
			int(r.MemberCount)))
	}
	for _, p := range s.d.Types.Providers() {
		out.Types = append(out.Types, &apiv1.ClusterType{Type: p.Type(), ConfigSchemaJson: string(p.ConfigSchema()),
			Capabilities: p.Capabilities().List()})
	}
	return connect.NewResponse(out), nil
}

// GetCluster implements LogicalClusterServiceHandler.
func (s *Service) GetCluster(ctx context.Context, req *connect.Request[apiv1.GetClusterRequest]) (*connect.Response[apiv1.GetClusterResponse], error) {
	c, err := s.getCluster(ctx, req.Msg.GetClusterId())
	if err != nil {
		return nil, err
	}
	ms, err := s.membersProto(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetClusterResponse{Cluster: clusterToProto(c, len(ms)), Members: ms}), nil
}

// CreateCluster implements LogicalClusterServiceHandler.
func (s *Service) CreateCluster(ctx context.Context, req *connect.Request[apiv1.CreateClusterRequest]) (*connect.Response[apiv1.CreateClusterResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.create", "cluster", "")
	e.Details["name"] = textutil.Clean(m.GetName(), audit.MaxDetailValueLen)
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	c, n, err := s.createCluster(ctx, e, m)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.CreateClusterResponse{Cluster: clusterToProto(c, n)}), nil
}

func (s *Service) createCluster(ctx context.Context, e audit.Entry, m *apiv1.CreateClusterRequest) (sqlc.LogicalCluster, int, error) {
	name, err := s.validateClusterName(m.GetName())
	if err != nil {
		return sqlc.LogicalCluster{}, 0, err
	}
	typ := m.GetType()
	if typ == "" {
		typ = clustertypes.TypeGeneric
	}
	p, err := s.provider(typ)
	if err != nil {
		return sqlc.LogicalCluster{}, 0, err
	}
	desc, err := validateText(m.GetDescription(), "description", s.cfg.MaxDescriptionLength)
	if err != nil {
		return sqlc.LogicalCluster{}, 0, err
	}
	cfg, err := s.validateConfig(p, m.GetConfigJson())
	if err != nil {
		return sqlc.LogicalCluster{}, 0, err
	}
	members, err := membersFromProto(m.GetMembers(), s.cfg.MaxMembers)
	if err != nil {
		return sqlc.LogicalCluster{}, 0, err
	}
	ids := make([]uuid.UUID, 0, len(members))
	for _, mi := range members {
		ids = append(ids, mi.ID)
	}
	if err := s.checkServersExist(ctx, ids); err != nil {
		return sqlc.LogicalCluster{}, 0, err
	}
	e.Details["type"], e.Details["description"], e.Details["config"] = typ, desc, json.RawMessage(cfg)
	e.Details["members"] = members
	var c sqlc.LogicalCluster
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		n, err := q.CountLogicalClusters(ctx)
		if err != nil {
			return err
		}
		if n >= int64(s.cfg.MaxClusters) {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("at most %d clusters", s.cfg.MaxClusters))
		}
		c, err = q.CreateLogicalCluster(ctx, sqlc.CreateLogicalClusterParams{ID: uuid.New(), Name: name, Type: typ,
			Description: desc, Config: cfg, CreatedBy: e.Actor})
		if err != nil {
			return err
		}
		for _, mi := range members {
			if err := q.UpsertClusterMember(ctx, sqlc.UpsertClusterMemberParams{ClusterID: c.ID, ServerID: mi.ID, Roles: mi.Roles}); err != nil {
				return err
			}
		}
		e.TargetID = c.ID.String()
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return sqlc.LogicalCluster{}, 0, s.writeErr("create cluster", err, "a cluster with this name already exists")
	}
	return c, len(members), nil
}

// writeErr maps errors of a write transaction.
func (s *Service) writeErr(what string, err error, uniqueMsg string) error {
	var cerr *connect.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cerr):
		return cerr
	case isUniqueViolation(err):
		return connect.NewError(connect.CodeAlreadyExists, errors.New(uniqueMsg))
	case errors.Is(err, pgx.ErrNoRows):
		return notFound("cluster")
	}
	return s.internal(what, err)
}

// UpdateCluster implements LogicalClusterServiceHandler (name, description,
// type configuration; the type itself is immutable).
func (s *Service) UpdateCluster(ctx context.Context, req *connect.Request[apiv1.UpdateClusterRequest]) (*connect.Response[apiv1.UpdateClusterResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.update", "cluster", m.GetClusterId())
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	c, err := s.getCluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	upd, n, err := s.updateCluster(ctx, e, c, m)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.UpdateClusterResponse{Cluster: clusterToProto(upd, n)}), nil
}

func (s *Service) updateCluster(ctx context.Context, e audit.Entry, c sqlc.LogicalCluster, m *apiv1.UpdateClusterRequest) (sqlc.LogicalCluster, int, error) {
	name, err := s.validateClusterName(m.GetName())
	if err != nil {
		return c, 0, err
	}
	desc, err := validateText(m.GetDescription(), "description", s.cfg.MaxDescriptionLength)
	if err != nil {
		return c, 0, err
	}
	cfg := c.Config
	if m.GetConfigJson() != "" {
		p, err := s.provider(c.Type)
		if err != nil {
			return c, 0, err
		}
		if cfg, err = s.validateConfig(p, m.GetConfigJson()); err != nil {
			return c, 0, err
		}
	}
	e.Details["previous"] = map[string]any{"name": c.Name, "description": c.Description, "config": json.RawMessage(c.Config)}
	e.Details["name"], e.Details["description"], e.Details["config"] = name, desc, json.RawMessage(cfg)
	var upd sqlc.LogicalCluster
	var n int64
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		var err error
		if upd, err = q.UpdateLogicalCluster(ctx, sqlc.UpdateLogicalClusterParams{ID: c.ID, Name: name, Description: desc, Config: cfg}); err != nil {
			return err
		}
		if n, err = q.CountClusterMembers(ctx, c.ID); err != nil {
			return err
		}
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return c, 0, s.writeErr("update cluster", err, "a cluster with this name already exists")
	}
	return upd, int(n), nil
}

var activeStatuses = []rollout.Status{rollout.StatusPending, rollout.StatusRunning, rollout.StatusPaused, rollout.StatusPausedOnFailure}

// DeleteCluster implements LogicalClusterServiceHandler (admin + fresh MFA):
// confirm_name must equal the cluster name; clusters with active rollouts
// cannot be deleted.
func (s *Service) DeleteCluster(ctx context.Context, req *connect.Request[apiv1.DeleteClusterRequest]) (*connect.Response[apiv1.DeleteClusterResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.delete", "cluster", m.GetClusterId())
	p := principal(ctx)
	if p.Role < auth.RoleAdmin {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("deleting a cluster requires the admin role")))
	}
	if !freshMFACtx(ctx, p, s.now(), s.cfg.FreshMFAWindow) {
		return nil, s.fail(ctx, e, auth.FreshMFAError())
	}
	c, err := s.getCluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["name"] = c.Name
	if m.GetConfirmName() != c.Name {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition, errors.New("confirm_name does not match the cluster name")))
	}
	active, err := s.d.Rollouts.List(ctx, rollout.ListFilter{ClusterID: c.ID, Statuses: activeStatuses, Limit: 1})
	if err != nil {
		return nil, s.fail(ctx, e, s.internal("list rollouts", err))
	}
	if len(active) > 0 {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("rollout %s of this cluster is still active; abort it first", active[0].ID)))
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		members, err := q.ListClusterMemberIDs(ctx, c.ID)
		if err != nil {
			return err
		}
		e.Details["members"] = members
		n, err := q.DeleteLogicalCluster(ctx, c.ID)
		if err != nil {
			return err
		}
		if n == 0 {
			return notFound("cluster")
		}
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return nil, s.fail(ctx, e, s.writeErr("delete cluster", err, ""))
	}
	return connect.NewResponse(&apiv1.DeleteClusterResponse{}), nil
}

// --- members -------------------------------------------------------------------------

// AddMembers implements LogicalClusterServiceHandler. Existing members get the
// given roles.
func (s *Service) AddMembers(ctx context.Context, req *connect.Request[apiv1.AddMembersRequest]) (*connect.Response[apiv1.AddMembersResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.members.add", "cluster", m.GetClusterId())
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	err := func() error {
		c, err := s.getCluster(ctx, m.GetClusterId())
		if err != nil {
			return err
		}
		e.Details["name"] = c.Name
		if len(m.GetMembers()) == 0 {
			return invalidf("members is empty")
		}
		members, err := membersFromProto(m.GetMembers(), s.cfg.MaxMembers)
		if err != nil {
			return err
		}
		ids := make([]uuid.UUID, 0, len(members))
		for _, mi := range members {
			ids = append(ids, mi.ID)
		}
		if err := s.checkServersExist(ctx, ids); err != nil {
			return err
		}
		e.Details["members"] = members
		return s.writeErr("add members", s.inTx(ctx, func(tx pgx.Tx) error {
			q := s.q.WithTx(tx)
			for _, mi := range members {
				if err := q.UpsertClusterMember(ctx, sqlc.UpsertClusterMemberParams{ClusterID: c.ID, ServerID: mi.ID, Roles: mi.Roles}); err != nil {
					return err
				}
			}
			n, err := q.CountClusterMembers(ctx, c.ID)
			if err != nil {
				return err
			}
			if n > int64(s.cfg.MaxMembers) {
				return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("at most %d members per cluster", s.cfg.MaxMembers))
			}
			return s.d.Audit.WriteTx(ctx, tx, e)
		}), "")
	}()
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	ms, err := s.membersProto(ctx, uuid.MustParse(m.GetClusterId()))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.AddMembersResponse{Members: ms}), nil
}

// RemoveMembers implements LogicalClusterServiceHandler. Drift reports of
// removed members are deleted.
func (s *Service) RemoveMembers(ctx context.Context, req *connect.Request[apiv1.RemoveMembersRequest]) (*connect.Response[apiv1.RemoveMembersResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.members.remove", "cluster", m.GetClusterId())
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	err := func() error {
		c, err := s.getCluster(ctx, m.GetClusterId())
		if err != nil {
			return err
		}
		e.Details["name"] = c.Name
		if len(m.GetServerIds()) == 0 {
			return invalidf("server_ids is empty")
		}
		ids, err := parseIDs(m.GetServerIds(), "server id", s.cfg.MaxMembers)
		if err != nil {
			return err
		}
		e.Details["server_ids"] = ids
		return s.writeErr("remove members", s.inTx(ctx, func(tx pgx.Tx) error {
			q := s.q.WithTx(tx)
			for _, id := range ids {
				n, err := q.DeleteClusterMember(ctx, sqlc.DeleteClusterMemberParams{ClusterID: c.ID, ServerID: id})
				if err != nil {
					return err
				}
				if n == 0 {
					return connect.NewError(connect.CodeNotFound, fmt.Errorf("server %s is not a member", id))
				}
			}
			if _, err := q.DeleteDriftReportsOfNonMembers(ctx, c.ID); err != nil {
				return err
			}
			return s.d.Audit.WriteTx(ctx, tx, e)
		}), "")
	}()
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	ms, err := s.membersProto(ctx, uuid.MustParse(m.GetClusterId()))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RemoveMembersResponse{Members: ms}), nil
}

// UpdateMemberRoles implements LogicalClusterServiceHandler.
func (s *Service) UpdateMemberRoles(ctx context.Context, req *connect.Request[apiv1.UpdateMemberRolesRequest]) (*connect.Response[apiv1.UpdateMemberRolesResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.member.roles", "cluster", m.GetClusterId())
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	var serverID uuid.UUID
	err := func() error {
		c, err := s.getCluster(ctx, m.GetClusterId())
		if err != nil {
			return err
		}
		e.Details["name"] = c.Name
		if serverID, err = parseID(m.GetServerId(), "server id"); err != nil {
			return err
		}
		roles, err := clustertypes.NormalizeRoles(m.GetRoles())
		if err != nil {
			return invalid(err)
		}
		if roles == nil {
			roles = []string{}
		}
		e.Details["server_id"], e.Details["roles"] = serverID, roles
		return s.writeErr("update member roles", s.inTx(ctx, func(tx pgx.Tx) error {
			n, err := s.q.WithTx(tx).SetClusterMemberRoles(ctx, sqlc.SetClusterMemberRolesParams{ClusterID: c.ID, ServerID: serverID, Roles: roles})
			if err != nil {
				return err
			}
			if n == 0 {
				return connect.NewError(connect.CodeNotFound, errors.New("server is not a member of the cluster"))
			}
			return s.d.Audit.WriteTx(ctx, tx, e)
		}), "")
	}()
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	ms, err := s.membersProto(ctx, uuid.MustParse(m.GetClusterId()))
	if err != nil {
		return nil, err
	}
	for _, mm := range ms {
		if mm.GetServerId() == serverID.String() {
			return connect.NewResponse(&apiv1.UpdateMemberRolesResponse{Member: mm}), nil
		}
	}
	return nil, notFound("member")
}

// --- health ------------------------------------------------------------------------------

type aggregate struct {
	sum, max float64
	n        int
}

func (a *aggregate) add(v float64) {
	a.sum += v
	if a.n == 0 || v > a.max {
		a.max = v
	}
	a.n++
}

func (a aggregate) proto() *apiv1.MetricAggregate {
	if a.n == 0 {
		return &apiv1.MetricAggregate{}
	}
	return &apiv1.MetricAggregate{Avg: a.sum / float64(a.n), Max: a.max, Samples: clampU32(a.n)}
}

// GetClusterHealth implements LogicalClusterServiceHandler: member
// connectivity, maintenance, latest metrics, firing alerts and drift, rated by
// the cluster type provider.
func (s *Service) GetClusterHealth(ctx context.Context, req *connect.Request[apiv1.GetClusterHealthRequest]) (*connect.Response[apiv1.GetClusterHealthResponse], error) {
	c, err := s.getCluster(ctx, req.Msg.GetClusterId())
	if err != nil {
		return nil, err
	}
	members, err := s.q.ListClusterMembers(ctx, c.ID)
	if err != nil {
		return nil, s.internal("list members", err)
	}
	now := s.now()
	ids := make([]uuid.UUID, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.ServerID)
	}
	metrics := map[uuid.UUID]sqlc.ServerMetric{}
	if len(ids) > 0 {
		rows, err := s.q.LatestServerMetrics(ctx, sqlc.LatestServerMetricsParams{ServerIds: ids, Since: now.Add(-s.cfg.MetricsMaxAge.Duration)})
		if err != nil {
			return nil, s.internal("latest metrics", err)
		}
		for _, r := range rows {
			metrics[r.ServerID] = r
		}
	}
	alerts := map[uuid.UUID]int{}
	arows, err := s.q.ClusterFiringAlerts(ctx, c.ID)
	if err != nil {
		return nil, s.internal("cluster alerts", err)
	}
	for _, a := range arows {
		alerts[a.ServerID] = int(a.Firing)
	}
	reports, err := s.q.ListDriftReports(ctx, c.ID)
	if err != nil {
		return nil, s.internal("drift reports", err)
	}
	h := &apiv1.ClusterHealth{ClusterId: c.ID.String(), MembersTotal: clampU32(len(members))}
	drifted, driftErrs := map[uuid.UUID]int{}, map[uuid.UUID]int{}
	var oldest time.Time
	for _, r := range reports {
		switch {
		case r.Error != "":
			driftErrs[r.ServerID]++
			h.DriftErrors++
		case !r.InSync:
			drifted[r.ServerID]++
			h.DriftOutOfSync++
		default:
			h.DriftInSync++
		}
		if oldest.IsZero() || r.CheckedAt.Before(oldest) {
			oldest = r.CheckedAt
		}
	}
	h.DriftCheckedAt = ts(oldest)
	var cpu, mem, disk aggregate
	cl := clustertypes.Cluster{ID: c.ID.String(), Name: c.Name, Type: c.Type, Config: c.Config}
	for _, m := range members {
		online := s.d.Agents.IsConnected(m.ServerID)
		inMaint := m.MaintenanceUntil != nil && m.MaintenanceUntil.After(now)
		mh := &apiv1.MemberHealth{ServerId: m.ServerID.String(), ServerName: m.ServerName, Online: online, InMaintenance: inMaint,
			AlertsFiring: clampU32(alerts[m.ServerID]), DriftedItems: clampU32(drifted[m.ServerID]), Roles: m.Roles}
		switch {
		case inMaint:
			h.MembersInMaintenance++
		case online:
			h.MembersOnline++
		default:
			h.MembersOffline++
		}
		h.AlertsFiring += clampU32(alerts[m.ServerID])
		if mt, ok := metrics[m.ServerID]; ok {
			mh.HasMetrics, mh.CpuPercent, mh.DiskPercent = true, mt.Cpu, mt.DiskUsedPercentMax
			if mt.MemTotal > 0 {
				mh.MemPercent = float64(mt.MemUsed) * 100 / float64(mt.MemTotal)
			}
			cpu.add(mh.CpuPercent)
			mem.add(mh.MemPercent)
			disk.add(mh.DiskPercent)
		}
		h.Members = append(h.Members, mh)
		cl.Members = append(cl.Members, clustertypes.Member{ServerID: m.ServerID.String(), Roles: m.Roles,
			Facts: clustertypes.ServerFacts{Name: m.ServerName, Online: online, InMaintenance: inMaint,
				AlertsFiring: alerts[m.ServerID], DriftedItems: drifted[m.ServerID], DriftErrors: driftErrs[m.ServerID]}})
	}
	h.Cpu, h.Memory, h.Disk = cpu.proto(), mem.proto(), disk.proto()
	if p, ok := s.d.Types.Get(c.Type); ok {
		st, err := p.Status(ctx, cl)
		if err != nil {
			h.Reasons = append(h.Reasons, "status: "+err.Error())
		} else {
			h.State, h.Reasons = healthStateToProto(st.State), append(h.Reasons, st.Reasons...)
		}
	} else {
		h.Reasons = append(h.Reasons, fmt.Sprintf("unknown cluster type %q", c.Type))
	}
	return connect.NewResponse(&apiv1.GetClusterHealthResponse{Health: h}), nil
}

// --- config items ---------------------------------------------------------------------------

// ListConfigItems implements LogicalClusterServiceHandler (also returns the
// available kinds with their JSON schema).
func (s *Service) ListConfigItems(ctx context.Context, req *connect.Request[apiv1.ListConfigItemsRequest]) (*connect.Response[apiv1.ListConfigItemsResponse], error) {
	c, err := s.getCluster(ctx, req.Msg.GetClusterId())
	if err != nil {
		return nil, err
	}
	items, err := s.q.ListConfigItems(ctx, c.ID)
	if err != nil {
		return nil, s.internal("list config items", err)
	}
	out := &apiv1.ListConfigItemsResponse{}
	for _, it := range items {
		out.Items = append(out.Items, itemToProto(it))
	}
	for _, k := range s.d.Drift.Registry().Kinds() {
		out.Kinds = append(out.Kinds, &apiv1.ConfigItemKind{Kind: k.Name(), Description: k.Description(), SchemaJson: string(k.Schema())})
	}
	return connect.NewResponse(out), nil
}

// PutConfigItem implements LogicalClusterServiceHandler: creates an item
// (item_id empty) or updates it with optimistic concurrency (expected_version
// required; the kind is immutable).
func (s *Service) PutConfigItem(ctx context.Context, req *connect.Request[apiv1.PutConfigItemRequest]) (*connect.Response[apiv1.PutConfigItemResponse], error) {
	m := req.Msg
	action := "cluster.config_item.create"
	if m.GetItemId() != "" {
		action = "cluster.config_item.update"
	}
	e := actorEntry(ctx, action, "cluster", m.GetClusterId())
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	it, err := s.putConfigItem(ctx, e, m)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.PutConfigItemResponse{Item: itemToProto(it)}), nil
}

func (s *Service) putConfigItem(ctx context.Context, e audit.Entry, m *apiv1.PutConfigItemRequest) (sqlc.ClusterConfigItem, error) {
	var none sqlc.ClusterConfigItem
	c, err := s.getCluster(ctx, m.GetClusterId())
	if err != nil {
		return none, err
	}
	e.Details["cluster"] = c.Name
	if !itemNameRe.MatchString(m.GetName()) {
		return none, invalidf("name must match %s", itemNameRe)
	}
	roles, err := clustertypes.NormalizeRoles(m.GetRoles())
	if err != nil {
		return none, invalid(err)
	}
	if roles == nil {
		roles = []string{}
	}
	e.Details["name"], e.Details["roles"] = m.GetName(), roles

	var cur sqlc.ClusterConfigItem
	kind := m.GetKind()
	if m.GetItemId() != "" {
		id, err := parseID(m.GetItemId(), "item id")
		if err != nil {
			return none, err
		}
		cur, err = s.q.GetConfigItem(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.ClusterID != c.ID) {
			return none, notFound("config item")
		}
		if err != nil {
			return none, s.internal("get config item", err)
		}
		if kind == "" {
			kind = cur.Kind
		}
		if kind != cur.Kind {
			return none, invalidf("the kind of a config item cannot be changed")
		}
		if m.GetExpectedVersion() == 0 {
			return none, invalidf("expected_version is required for updates")
		}
		if m.GetExpectedVersion() > math32 {
			return none, invalidf("expected_version out of range")
		}
		e.Details["item_id"], e.Details["previous_spec"], e.Details["previous_version"] = id, json.RawMessage(cur.Spec), cur.Version
	}
	if len(m.GetSpecJson()) > s.d.Drift.Config().MaxSpecBytes {
		return none, invalidf("spec_json larger than %d bytes", s.d.Drift.Config().MaxSpecBytes)
	}
	spec, err := s.d.Drift.ValidateSpec(kind, json.RawMessage(m.GetSpecJson()))
	if err != nil {
		return none, invalid(err)
	}
	e.Details["kind"], e.Details["spec"] = kind, json.RawMessage(spec)

	var out sqlc.ClusterConfigItem
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		var err error
		if cur.ID == uuid.Nil {
			n, err := q.CountConfigItems(ctx, c.ID)
			if err != nil {
				return err
			}
			if maxN := s.d.Drift.Config().MaxItemsPerCluster; n >= int64(maxN) {
				return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("at most %d config items per cluster", maxN))
			}
			out, err = q.CreateConfigItem(ctx, sqlc.CreateConfigItemParams{ID: uuid.New(), ClusterID: c.ID, Name: m.GetName(),
				Kind: kind, Spec: spec, Roles: roles, UpdatedBy: e.Actor})
			if err != nil {
				return err
			}
			e.Details["item_id"] = out.ID
		} else {
			out, err = q.UpdateConfigItem(ctx, sqlc.UpdateConfigItemParams{ID: cur.ID, ClusterID: c.ID, Name: m.GetName(), Spec: spec,
				Roles: roles, UpdatedBy: e.Actor, ExpectedVersion: int32(m.GetExpectedVersion())})
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeAborted, errors.New("the config item was changed concurrently (version mismatch); reload and retry"))
			}
			if err != nil {
				return err
			}
		}
		e.Details["version"] = out.Version
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return none, s.writeErr("put config item", err, "a config item with this name already exists in the cluster")
	}
	return out, nil
}

const math32 = 1<<31 - 1

// DeleteConfigItem implements LogicalClusterServiceHandler.
func (s *Service) DeleteConfigItem(ctx context.Context, req *connect.Request[apiv1.DeleteConfigItemRequest]) (*connect.Response[apiv1.DeleteConfigItemResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.config_item.delete", "cluster", m.GetClusterId())
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	err := func() error {
		c, err := s.getCluster(ctx, m.GetClusterId())
		if err != nil {
			return err
		}
		id, err := parseID(m.GetItemId(), "item id")
		if err != nil {
			return err
		}
		e.Details["cluster"], e.Details["item_id"] = c.Name, id
		cur, err := s.q.GetConfigItem(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.ClusterID != c.ID) {
			return notFound("config item")
		}
		if err != nil {
			return s.internal("get config item", err)
		}
		e.Details["name"], e.Details["kind"], e.Details["spec"] = cur.Name, cur.Kind, json.RawMessage(cur.Spec)
		return s.writeErr("delete config item", s.inTx(ctx, func(tx pgx.Tx) error {
			n, err := s.q.WithTx(tx).DeleteConfigItem(ctx, sqlc.DeleteConfigItemParams{ID: id, ClusterID: c.ID})
			if err != nil {
				return err
			}
			if n == 0 {
				return notFound("config item")
			}
			return s.d.Audit.WriteTx(ctx, tx, e)
		}), "")
	}()
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.DeleteConfigItemResponse{}), nil
}

// --- drift ------------------------------------------------------------------------------------

// validateSelection checks that item and server ids belong to the cluster.
func (s *Service) validateSelection(ctx context.Context, c sqlc.LogicalCluster, rawItems, rawServers []string) ([]uuid.UUID, []uuid.UUID, error) {
	items, err := parseIDs(rawItems, "item id", s.d.Drift.Config().MaxItemsPerCluster)
	if err != nil {
		return nil, nil, err
	}
	servers, err := parseIDs(rawServers, "server id", s.cfg.MaxMembers)
	if err != nil {
		return nil, nil, err
	}
	if len(items) > 0 {
		all, err := s.q.ListConfigItems(ctx, c.ID)
		if err != nil {
			return nil, nil, s.internal("list config items", err)
		}
		for _, id := range items {
			if !slices.ContainsFunc(all, func(it sqlc.ClusterConfigItem) bool { return it.ID == id }) {
				return nil, nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("config item %s not found in the cluster", id))
			}
		}
	}
	if len(servers) > 0 {
		members, err := s.q.ListClusterMemberIDs(ctx, c.ID)
		if err != nil {
			return nil, nil, s.internal("list members", err)
		}
		for _, id := range servers {
			if !slices.Contains(members, id) {
				return nil, nil, invalidf("server %s is not a member of the cluster", id)
			}
		}
	}
	return items, servers, nil
}

// CheckDrift implements LogicalClusterServiceHandler: enqueues a drift.check
// job. A full check of a cluster is deduplicated (an active one is returned).
func (s *Service) CheckDrift(ctx context.Context, req *connect.Request[apiv1.CheckDriftRequest]) (*connect.Response[apiv1.CheckDriftResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "cluster.drift.check", "cluster", m.GetClusterId())
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	auditFailed := false
	jobID, err := func() (uuid.UUID, error) {
		c, err := s.getCluster(ctx, m.GetClusterId())
		if err != nil {
			return uuid.Nil, err
		}
		items, servers, err := s.validateSelection(ctx, c, m.GetItemIds(), m.GetServerIds())
		if err != nil {
			return uuid.Nil, err
		}
		p := principal(ctx)
		payload := drift.CheckPayload{ClusterID: c.ID, ItemIDs: items, ServerIDs: servers}
		opts := jobs.EnqueueOptions{CreatedBy: p.Username, CreatedByID: p.UserID, TargetKind: "cluster", TargetID: c.ID.String()}
		if len(items) == 0 && len(servers) == 0 {
			opts.DedupeKey = "drift.check:" + c.ID.String()
		}
		e.Details["cluster"], e.Details["item_ids"], e.Details["server_ids"] = c.Name, items, servers
		var id uuid.UUID
		err = s.inTx(ctx, func(tx pgx.Tx) error {
			rec, err := s.d.Jobs.Enqueue(ctx, tx, drift.KindCheck, payload, opts)
			if err != nil {
				return err
			}
			id = rec.ID
			e.Details["job_id"] = id
			return s.d.Audit.WriteTx(ctx, tx, e)
		})
		var dup *jobs.DuplicateError
		if errors.As(err, &dup) {
			e.Details["job_id"], e.Details["deduplicated"] = dup.ExistingID, true
			if aerr := s.write(ctx, e); aerr != nil {
				auditFailed = true
				s.log.Error("audit drift check", "err", aerr)
				return uuid.Nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
			}
			return dup.ExistingID, nil
		}
		if err != nil {
			return uuid.Nil, s.writeErr("enqueue drift check", err, "")
		}
		return id, nil
	}()
	if err != nil {
		if auditFailed {
			return nil, err
		}
		return nil, s.fail(ctx, e, err)
	}
	return connect.NewResponse(&apiv1.CheckDriftResponse{JobId: jobID.String()}), nil
}

// GetDriftReport implements LogicalClusterServiceHandler: the last result per
// (item, member); stale = item changed since or older than drift_stale_after.
func (s *Service) GetDriftReport(ctx context.Context, req *connect.Request[apiv1.GetDriftReportRequest]) (*connect.Response[apiv1.GetDriftReportResponse], error) {
	c, err := s.getCluster(ctx, req.Msg.GetClusterId())
	if err != nil {
		return nil, err
	}
	reports, err := s.q.ListDriftReports(ctx, c.ID)
	if err != nil {
		return nil, s.internal("drift reports", err)
	}
	items, err := s.q.ListConfigItems(ctx, c.ID)
	if err != nil {
		return nil, s.internal("list config items", err)
	}
	members, err := s.q.ListClusterMembers(ctx, c.ID)
	if err != nil {
		return nil, s.internal("list members", err)
	}
	now := s.now()
	type key struct{ item, server uuid.UUID }
	have := map[key]bool{}
	out := &apiv1.GetDriftReportResponse{}
	for _, r := range reports {
		have[key{r.ItemID, r.ServerID}] = true
		en := &apiv1.DriftEntry{ServerId: r.ServerID.String(), ServerName: r.ServerName, ItemId: r.ItemID.String(),
			ItemName: r.ItemName, Kind: r.ItemKind, InSync: r.InSync && r.Error == "", Error: r.Error,
			Stale:     r.ItemVersion != r.CurrentVersion || now.Sub(r.CheckedAt) > s.cfg.DriftStaleAfter.Duration,
			CheckedAt: ts(r.CheckedAt)}
		if len(r.Observed) > 0 && string(r.Observed) != "null" {
			en.ObservedJson = string(r.Observed)
		}
		var diffs []drift.Diff
		if len(r.Diff) > 0 {
			if err := json.Unmarshal(r.Diff, &diffs); err != nil {
				s.log.Warn("undecodable drift diff", "cluster_id", c.ID, "item_id", r.ItemID, "err", err)
			}
		}
		for _, d := range diffs {
			en.Diffs = append(en.Diffs, &apiv1.DriftDiff{Path: d.Path, Expected: d.Expected, Actual: d.Actual})
		}
		switch {
		case r.Error != "":
			out.Errors++
		case r.InSync:
			out.InSync++
		default:
			out.OutOfSync++
		}
		out.Entries = append(out.Entries, en)
	}
	for _, it := range items {
		for _, m := range members {
			if drift.Applies(it.Roles, m.Roles) && !have[key{it.ID, m.ServerID}] {
				out.Unchecked++
			}
		}
	}
	return connect.NewResponse(out), nil
}

// Reconcile implements LogicalClusterServiceHandler: starts a reconcile
// rollout (audited as rollout.start by rollout.Manager).
func (s *Service) Reconcile(ctx context.Context, req *connect.Request[apiv1.ReconcileRequest]) (*connect.Response[apiv1.ReconcileResponse], error) {
	m := req.Msg
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		e := actorEntry(ctx, "rollout.start", "workflow", "")
		e.Details["kind"] = rollout.KindReconcile
		return nil, s.fail(ctx, e, err)
	}
	sr, err := func() (rollout.StartRequest, error) {
		cid, err := parseID(m.GetClusterId(), "cluster id")
		if err != nil {
			return rollout.StartRequest{}, err
		}
		items, err := parseIDs(m.GetItemIds(), "item id", s.rbCfg.MaxItems)
		if err != nil {
			return rollout.StartRequest{}, err
		}
		servers, err := parseIDs(m.GetServerIds(), "server id", s.rbCfg.MaxServers)
		if err != nil {
			return rollout.StartRequest{}, err
		}
		st, err := strategyFromProto(m.GetStrategy())
		if err != nil {
			return rollout.StartRequest{}, err
		}
		sr := rollout.StartRequest{Kind: rollout.KindReconcile, Strategy: st, OnlyDrifted: m.GetOnlyDrifted(),
			IncludeMaintenance: m.GetIncludeMaintenance(),
			Action:             rollout.Action{Type: rollout.ActionReconcile, Reconcile: &rollout.Reconcile{ClusterID: cid, ItemIDs: items}}}
		if len(servers) > 0 {
			sr.Target = rollout.Target{ServerIDs: servers}
		} else {
			sr.Target = rollout.Target{ClusterID: &cid}
		}
		return sr, nil
	}()
	if err != nil {
		e := actorEntry(ctx, "rollout.start", "workflow", "")
		e.Details["kind"] = rollout.KindReconcile
		return nil, s.fail(ctx, e, err)
	}
	res, err := s.startRollout(ctx, sr)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ReconcileResponse{Rollout: res.Msg.GetRollout()}), nil
}
