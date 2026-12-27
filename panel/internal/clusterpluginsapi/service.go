// Package clusterpluginsapi implements the Connect handlers of
// ClusterPluginService (proto/zenitdeck/api/v1/clusterplugins.proto) on top
// of the Phase 3 cluster type plugins (panel/internal/clustertypes/plugins).
//
// Access (Policy): GetPluginStatus readonly; CephOsdAction, PatroniSwitchover
// and RedisFailover operator; PlanMembers and ExecutePlan operator, a
// destructive ExecutePlan (e.g. Proxmox VE node removal) additionally the
// role admin, confirm_name = cluster name and a fresh second factor (plans.go).
// CephOsdAction PURGE additionally needs the role
// admin, confirm_name = "osd.<id>" and a fresh second factor
// (auth.fresh_mfa_window, SECURITY.md 4.6), checked here. Switchover and
// failover need confirm_name = cluster name. Every change is audited with its
// result (denied and error included) and an audit id that is also sent to the
// agent (ActionEnvelope.audit_id).
package clusterpluginsapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/ceph"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/hapatroni"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/haredis"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/plugins"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// TargetKind is the audit target kind.
const TargetKind = "logical_cluster"

// Audit actions.
const (
	ActionOsdOut     = "cluster.ceph.osd_out"
	ActionOsdIn      = "cluster.ceph.osd_in"
	ActionOsdPurge   = "cluster.ceph.osd_purge"
	ActionSwitchover = "cluster.patroni.switchover"
	ActionFailover   = "cluster.patroni.failover"
	ActionRedis      = "cluster.redis.failover"
)

// Policy returns the access policy (merge into api.Policy()).
func Policy() map[string]auth.Access {
	ro, op := auth.Access{MinRole: auth.RoleReadonly}, auth.Access{MinRole: auth.RoleOperator}
	return map[string]auth.Access{
		apiv1connect.ClusterPluginServiceGetPluginStatusProcedure:   ro,
		apiv1connect.ClusterPluginServiceCephOsdActionProcedure:     op, // PURGE: admin, checked in the handler
		apiv1connect.ClusterPluginServicePatroniSwitchoverProcedure: op,
		apiv1connect.ClusterPluginServiceRedisFailoverProcedure:     op,
		apiv1connect.ClusterPluginServicePlanMembersProcedure:       op,
		apiv1connect.ClusterPluginServiceExecutePlanProcedure:       op, // destructive: admin, checked in the handler
	}
}

// Plugins are the plugin operations (*plugins.Providers).
type Plugins interface {
	Report(ctx context.Context, c clustertypes.Cluster) (clustertools.Report, error)
	CephOsd(ctx context.Context, c clustertypes.Cluster, id uint32, op ceph.OsdOp, meta clustertools.RunMeta) (ceph.OsdResult, error)
	PatroniSwitchover(ctx context.Context, c clustertypes.Cluster, candidate string, failover bool, meta clustertools.RunMeta) (hapatroni.SwitchoverResult, error)
	RedisFailover(ctx context.Context, c clustertypes.Cluster, master string, meta clustertools.RunMeta) (haredis.FailoverResult, error)
}

var _ Plugins = (*plugins.Providers)(nil)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

// Deps are the collaborators.
type Deps struct {
	Clusters ClusterLoader
	Plugins  Plugins
	Audit    Auditor
	Log      *slog.Logger
	// FreshMFAWindow is auth.fresh_mfa_window of the panel configuration.
	FreshMFAWindow time.Duration
	// Now is replaceable in tests (default time.Now).
	Now func() time.Time
	// Plans enables PlanMembers and ExecutePlan (nil: Unimplemented).
	Plans *PlanDeps
}

// Service implements apiv1connect.ClusterPluginServiceHandler.
type Service struct {
	d       Deps
	secrets *secretStore
}

var _ apiv1connect.ClusterPluginServiceHandler = (*Service)(nil)

// New returns the service.
func New(d Deps) (*Service, error) {
	if d.Clusters == nil || d.Plugins == nil || d.Audit == nil || d.Log == nil {
		return nil, errors.New("clusterpluginsapi: all dependencies are required")
	}
	if d.FreshMFAWindow <= 0 {
		return nil, errors.New("clusterpluginsapi: FreshMFAWindow must be positive")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &Service{d: d}
	if d.Plans != nil {
		if err := d.Plans.validate(); err != nil {
			return nil, err
		}
		s.secrets = &secretStore{ttl: d.Plans.SecretTTL, m: map[uuid.UUID]storedSecret{}}
	}
	return s, nil
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func hasNUL(s string) bool {
	return strings.IndexByte(s, 0) >= 0
}

// freshMFA checks Principal.FreshMFA and additionally rejects non-dangerous
// API tokens even if a caller constructed a principal with a recent MFAAt.
func (s *Service) freshMFA(ctx context.Context, p auth.Principal) bool {
	if tok, ok := auth.APITokenFrom(ctx); ok && !tok.Dangerous {
		return false
	}
	return p.FreshMFA(s.d.Now(), s.d.FreshMFAWindow)
}

func entryFor(ctx context.Context, action, clusterID, target string) audit.Entry {
	p := principal(ctx)
	cleanCluster := clustertools.Sanitize(clusterID, 64)
	tid := cleanCluster
	if target != "" {
		tid += "/" + clustertools.Sanitize(target, 128)
	}
	return audit.Entry{ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil}, Actor: p.Username,
		IP: web.ClientIP(ctx), Action: action, TargetKind: TargetKind, TargetID: tid,
		Details: map[string]any{"cluster_id": cleanCluster, audit.DetailAuditID: audit.NewActionID()}, Result: audit.ResultOK}
}

func (s *Service) write(ctx context.Context, e audit.Entry) error {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.d.Audit.Write(actx, e)
}

// fail audits a failed change (denied for client side errors) and returns err,
// or CodeInternal if the audit write itself fails (fail closed).
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	var cerr *connect.Error
	e.Result, e.Error = audit.ResultError, "internal error"
	if errors.As(err, &cerr) {
		e.Error = clustertools.Sanitize(cerr.Message(), 1024)
		switch cerr.Code() {
		case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeFailedPrecondition, connect.CodePermissionDenied:
			e.Result = audit.ResultDenied
		}
	}
	if aerr := s.write(ctx, e); aerr != nil {
		s.d.Log.Error("audit failed request", "action", e.Action, "err", aerr)
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return err
}

func (s *Service) ok(ctx context.Context, e audit.Entry) error {
	if err := s.write(ctx, e); err != nil {
		s.d.Log.Error("audit", "action", e.Action, "err", err)
		return connect.NewError(connect.CodeInternal, errors.New("the action was executed but could not be audited"))
	}
	return nil
}

func invalid(msg string) error { return connect.NewError(connect.CodeInvalidArgument, errors.New(msg)) }

func precondition(msg string) error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New(msg))
}

// toConnect maps plugin errors to Connect codes.
func (s *Service) toConnect(err error) error {
	var cerr *connect.Error
	var aerr *clustertools.ActionError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cerr):
		return err
	case errors.Is(err, ErrClusterNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("cluster not found"))
	case errors.Is(err, plugins.ErrNotPlugin):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, clustertools.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, clustertools.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, clustertools.ErrPrecondition):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, clustertools.ErrNotConnected):
		return connect.NewError(connect.CodeUnavailable, errors.New("the agent of the member is not connected"))
	case errors.As(err, &aerr):
		return connect.NewError(connect.CodeAborted, aerr)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the agent did not answer in time"))
	}
	s.d.Log.Error("cluster plugin request failed", "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// load parses the id and loads the cluster; typ ("" = any plugin type) must match.
func (s *Service) load(ctx context.Context, raw, typ string) (clustertypes.Cluster, error) {
	if hasNUL(raw) || len(raw) != 36 {
		return clustertypes.Cluster{}, invalid("invalid cluster id")
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return clustertypes.Cluster{}, invalid("invalid cluster id")
	}
	c, err := s.d.Clusters.LoadCluster(ctx, id)
	if err != nil {
		return c, s.toConnect(err)
	}
	if typ != "" && c.Type != typ {
		return c, precondition(fmt.Sprintf("cluster %s is of type %s, not %s", c.Name, c.Type, typ))
	}
	return c, nil
}

func meta(ctx context.Context, e audit.Entry) clustertools.RunMeta {
	return clustertools.RunMeta{RequestedBy: principal(ctx).Username, AuditID: e.Details[audit.DetailAuditID].(string)}
}

// GetPluginStatus implements ClusterPluginServiceHandler (read only).
func (s *Service) GetPluginStatus(ctx context.Context, req *connect.Request[apiv1.GetPluginStatusRequest]) (*connect.Response[apiv1.GetPluginStatusResponse], error) {
	c, err := s.load(ctx, req.Msg.GetClusterId(), "")
	if err != nil {
		return nil, err
	}
	r, err := s.d.Plugins.Report(ctx, c)
	if err != nil {
		if errors.Is(err, plugins.ErrNotPlugin) {
			return nil, s.toConnect(err)
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("status: %w", err))
	}
	return connect.NewResponse(&apiv1.GetPluginStatusResponse{Status: reportToProto(c, r)}), nil
}

// CephOsdAction implements ClusterPluginServiceHandler.
func (s *Service) CephOsdAction(ctx context.Context, req *connect.Request[apiv1.CephOsdActionRequest]) (*connect.Response[apiv1.CephOsdActionResponse], error) {
	m := req.Msg
	var op ceph.OsdOp
	action := ActionOsdOut
	switch m.GetOp() {
	case apiv1.CephOsdOp_CEPH_OSD_OP_OUT:
		op = ceph.OsdOut
	case apiv1.CephOsdOp_CEPH_OSD_OP_IN:
		op, action = ceph.OsdIn, ActionOsdIn
	case apiv1.CephOsdOp_CEPH_OSD_OP_PURGE:
		op, action = ceph.OsdPurge, ActionOsdPurge
	}
	name := fmt.Sprintf("osd.%d", m.GetOsdId())
	e := entryFor(ctx, action, m.GetClusterId(), name)
	e.Details["osd_id"] = m.GetOsdId()
	if principal(ctx).Role < auth.RoleOperator {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("operator role required")))
	}
	if op == "" {
		return nil, s.fail(ctx, e, invalid("op must be OUT, IN or PURGE"))
	}
	if hasNUL(m.GetClusterId()) || hasNUL(m.GetConfirmName()) {
		return nil, s.fail(ctx, e, invalid("input must not contain NUL bytes"))
	}
	c, err := s.load(ctx, m.GetClusterId(), ceph.Type)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["cluster_name"] = clustertools.Sanitize(c.Name, 128)
	if op == ceph.OsdPurge {
		p := principal(ctx)
		switch {
		case p.Role < auth.RoleAdmin:
			return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("purging an OSD requires the role admin")))
		case m.GetConfirmName() != name:
			return nil, s.fail(ctx, e, precondition("confirm_name must be "+name))
		case !s.freshMFA(ctx, p):
			return nil, s.fail(ctx, e, auth.FreshMFAError())
		}
	}
	res, err := s.d.Plugins.CephOsd(ctx, c, m.GetOsdId(), op, meta(ctx, e))
	if res.ServerID != "" {
		e.Details["server_id"] = clustertools.Sanitize(res.ServerID, 64)
	}
	if res.OSD.Host != "" {
		e.Details["host"] = clustertools.Sanitize(res.OSD.Host, 256)
	}
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("%s: %s done", name, op)
	if res.Output != "" {
		msg += ": " + res.Output
	}
	return connect.NewResponse(&apiv1.CephOsdActionResponse{Message: msg, AuditId: e.Details[audit.DetailAuditID].(string)}), nil
}

// PatroniSwitchover implements ClusterPluginServiceHandler.
func (s *Service) PatroniSwitchover(ctx context.Context, req *connect.Request[apiv1.PatroniSwitchoverRequest]) (*connect.Response[apiv1.PatroniSwitchoverResponse], error) {
	m := req.Msg
	action := ActionSwitchover
	if m.GetFailover() {
		action = ActionFailover
	}
	e := entryFor(ctx, action, m.GetClusterId(), "")
	e.Details["candidate"] = clustertools.Sanitize(m.GetCandidate(), 128)
	if principal(ctx).Role < auth.RoleOperator {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("operator role required")))
	}
	if hasNUL(m.GetClusterId()) || hasNUL(m.GetCandidate()) || hasNUL(m.GetConfirmName()) {
		return nil, s.fail(ctx, e, invalid("input must not contain NUL bytes"))
	}
	c, err := s.load(ctx, m.GetClusterId(), hapatroni.Type)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["cluster_name"] = clustertools.Sanitize(c.Name, 128)
	if m.GetConfirmName() != c.Name {
		return nil, s.fail(ctx, e, precondition("confirm_name does not match the cluster name"))
	}
	res, err := s.d.Plugins.PatroniSwitchover(ctx, c, m.GetCandidate(), m.GetFailover(), meta(ctx, e))
	e.Details["previous_leader"] = clustertools.Sanitize(res.Leader, 128)
	if res.ServerID != "" {
		e.Details["server_id"] = clustertools.Sanitize(res.ServerID, 64)
	}
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	verb := "switchover"
	if m.GetFailover() {
		verb = "failover"
	}
	msg := fmt.Sprintf("%s from %s started", verb, orDash(res.Leader))
	if res.Output != "" {
		msg += ": " + res.Output
	}
	return connect.NewResponse(&apiv1.PatroniSwitchoverResponse{Message: msg, AuditId: e.Details[audit.DetailAuditID].(string)}), nil
}

// RedisFailover implements ClusterPluginServiceHandler.
func (s *Service) RedisFailover(ctx context.Context, req *connect.Request[apiv1.RedisFailoverRequest]) (*connect.Response[apiv1.RedisFailoverResponse], error) {
	m := req.Msg
	e := entryFor(ctx, ActionRedis, m.GetClusterId(), clustertools.Sanitize(m.GetMasterName(), 64))
	e.Details["master_name"] = clustertools.Sanitize(m.GetMasterName(), 64)
	if principal(ctx).Role < auth.RoleOperator {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("operator role required")))
	}
	if hasNUL(m.GetClusterId()) || hasNUL(m.GetMasterName()) || hasNUL(m.GetConfirmName()) {
		return nil, s.fail(ctx, e, invalid("input must not contain NUL bytes"))
	}
	if m.GetMasterName() == "" {
		return nil, s.fail(ctx, e, invalid("master_name is required"))
	}
	c, err := s.load(ctx, m.GetClusterId(), haredis.Type)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["cluster_name"] = clustertools.Sanitize(c.Name, 128)
	if m.GetConfirmName() != c.Name {
		return nil, s.fail(ctx, e, precondition("confirm_name does not match the cluster name"))
	}
	res, err := s.d.Plugins.RedisFailover(ctx, c, m.GetMasterName(), meta(ctx, e))
	if res.ServerID != "" {
		e.Details["server_id"] = clustertools.Sanitize(res.ServerID, 64)
	}
	if err != nil {
		return nil, s.fail(ctx, e, s.toConnect(err))
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	msg := "failover of " + res.Master + " started"
	if res.Output != "" {
		msg += ": " + res.Output
	}
	return connect.NewResponse(&apiv1.RedisFailoverResponse{Message: msg, AuditId: e.Details[audit.DetailAuditID].(string)}), nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
