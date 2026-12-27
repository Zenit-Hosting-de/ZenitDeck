// Package firewallapi implements the Connect handlers of FirewallService
// (proto/zenitdeck/api/v1/firewall.proto) on top of panel/internal/firewall.
//
// Access (Policy): get/plan/status/list/templates list read-only; apply,
// rollback and template changes operator. Applying (or reverting to) a
// ruleset with lockout warnings is a dangerous action (SECURITY.md 4.6):
// force, confirm_name == server name and a fresh second factor are checked
// here, in the backend. Every write is audited with its result; the audit
// details carry the complete new and previous ruleset and their diff.
package firewallapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of FirewallService (merge into
// api.Policy()).
func Policy() map[string]auth.Access {
	return map[string]auth.Access{
		apiv1connect.FirewallServiceGetFirewallProcedure:      {MinRole: auth.RoleReadonly},
		apiv1connect.FirewallServicePlanFirewallProcedure:     {MinRole: auth.RoleReadonly},
		apiv1connect.FirewallServiceGetApplyStatusProcedure:   {MinRole: auth.RoleReadonly},
		apiv1connect.FirewallServiceListAppliesProcedure:      {MinRole: auth.RoleReadonly},
		apiv1connect.FirewallServiceListTemplatesProcedure:    {MinRole: auth.RoleReadonly},
		apiv1connect.FirewallServiceApplyFirewallProcedure:    {MinRole: auth.RoleOperator},
		apiv1connect.FirewallServiceRollbackFirewallProcedure: {MinRole: auth.RoleOperator},
		apiv1connect.FirewallServiceCreateTemplateProcedure:   {MinRole: auth.RoleOperator},
		apiv1connect.FirewallServiceUpdateTemplateProcedure:   {MinRole: auth.RoleOperator},
		apiv1connect.FirewallServiceDeleteTemplateProcedure:   {MinRole: auth.RoleOperator},
	}
}

// Store is the subset of *sqlc.Queries used by the handlers.
type Store interface {
	GetServer(ctx context.Context, id uuid.UUID) (sqlc.Server, error)
	GetFirewallApply(ctx context.Context, id uuid.UUID) (sqlc.FirewallApply, error)
	ListFirewallApplies(ctx context.Context, arg sqlc.ListFirewallAppliesParams) ([]sqlc.FirewallApply, error)
	GetLatestConfirmedFirewallApply(ctx context.Context, serverID uuid.UUID) (sqlc.FirewallApply, error)
	ListFirewallTemplates(ctx context.Context) ([]sqlc.FirewallTemplate, error)
	CountFirewallTemplates(ctx context.Context) (int64, error)
}

var _ Store = (*sqlc.Queries)(nil)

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

// Service implements apiv1connect.FirewallServiceHandler.
type Service struct {
	m     *firewall.Manager
	store Store
	audit Auditor
	inTx  func(ctx context.Context, fn func(pgx.Tx) error) error
	opts  Options
	log   *slog.Logger
	now   func() time.Time
}

var _ apiv1connect.FirewallServiceHandler = (*Service)(nil)

// NewService returns the handlers.
func NewService(pool *pgxpool.Pool, m *firewall.Manager, store Store, al Auditor, log *slog.Logger, opts Options) (*Service, error) {
	if m == nil || store == nil || al == nil {
		return nil, errors.New("firewallapi: manager, store and auditor are required")
	}
	if opts.FreshMFAWindow <= 0 {
		return nil, errors.New("firewallapi: FreshMFAWindow must be positive")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{m: m, store: store, audit: al, opts: opts, log: log, now: time.Now,
		inTx: func(ctx context.Context, fn func(pgx.Tx) error) error {
			if pool == nil {
				return errors.New("firewallapi: pool is nil")
			}
			return pgx.BeginFunc(ctx, pool, fn)
		}}, nil
}

var (
	errServerNotFound   = connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	errApplyNotFound    = connect.NewError(connect.CodeNotFound, errors.New("firewall apply not found"))
	errTemplateNotFound = connect.NewError(connect.CodeNotFound, errors.New("firewall template not found"))
)

// GetFirewall implements FirewallServiceHandler.
func (s *Service) GetFirewall(ctx context.Context, req *connect.Request[apiv1.GetFirewallRequest]) (*connect.Response[apiv1.GetFirewallResponse], error) {
	id, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	if _, err := s.server(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.m.Observe(ctx, id)
	if err != nil {
		return nil, s.internal("observe firewall", err)
	}
	out := &apiv1.GetFirewallResponse{ServerId: id.String(), Connected: o.Connected, KubernetesNode: o.Kubernetes,
		Warnings: warningsToProto(o.Warnings)}
	if o.Err != nil {
		out.ObserveError = textutil.Clean(o.Err.Error(), 512)
	} else {
		st := o.State
		out.Backend, out.Active, out.Managed = st.Backend, st.Active, st.Managed != nil
		out.ObservedAt = tsNow(s.now())
		if st.Managed != nil {
			out.Ruleset, out.RulesetHash = rulesetToProto(st.Managed), st.Managed.Hash()
		}
		limit := s.m.Config().MaxUnmanagedRules
		if len(st.Foreign) > limit {
			out.UnmanagedRules = st.Foreign[:limit]
		} else {
			out.UnmanagedRules = st.Foreign
		}
		out.PendingApplyId = st.PendingApplyID
		if !st.PendingDeadline.IsZero() {
			out.PendingRollbackDeadline = tsNow(st.PendingDeadline)
		}
	}
	if o.Latest != nil {
		out.LatestApply = applyToProto(*o.Latest)
	}
	return connect.NewResponse(out), nil
}

// PlanFirewall implements FirewallServiceHandler.
func (s *Service) PlanFirewall(ctx context.Context, req *connect.Request[apiv1.PlanFirewallRequest]) (*connect.Response[apiv1.PlanFirewallResponse], error) {
	id, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	if _, err := s.server(ctx, id); err != nil {
		return nil, err
	}
	rs, _, err := s.input(ctx, req.Msg.GetRuleset(), req.Msg.GetTemplateName())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(planToProto(s.m.Plan(ctx, id, rs))), nil
}

func planToProto(p firewall.Plan) *apiv1.PlanFirewallResponse {
	return &apiv1.PlanFirewallResponse{
		Ruleset: rulesetToProto(&p.Ruleset), RulesetHash: p.Hash, Current: rulesetToProto(p.Current), CurrentKnown: p.CurrentKnown,
		Diff: diffToProto(p.Diff), Warnings: warningsToProto(p.Warnings), RequiresConfirmation: len(p.Warnings) > 0,
		Backend: p.Backend, KubernetesNode: p.Kubernetes, ObserveError: p.ObserveError, Rendered: p.Rendered, NativeDiff: p.NativeDiff,
	}
}

// ApplyFirewall implements FirewallServiceHandler.
func (s *Service) ApplyFirewall(ctx context.Context, req *connect.Request[apiv1.ApplyFirewallRequest]) (*connect.Response[apiv1.ApplyFirewallResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "firewall.apply", "server", id.String())
	entry.Details["force"] = m.GetForce()
	entry.Details["confirm_name"] = m.GetConfirmName()
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	srv, err := s.server(ctx, id)
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	rs, tmpl, err := s.input(ctx, m.GetRuleset(), m.GetTemplateName())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["template"] = tmpl
	rollbackAfter, err := s.m.Config().RollbackAfter(m.GetRollbackAfterSeconds())
	if err != nil {
		return nil, s.fail(ctx, entry, invalid(err))
	}
	res, err := s.start(ctx, p, entry, srv, rs, tmpl, rollbackAfter, m.GetForce(), m.GetConfirmName(), m.GetExpectedCurrentHash(), uuid.Nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ApplyFirewallResponse{ApplyId: res.apply.ID.String(), JobId: res.jobID.String(),
		Warnings: warningsToProto(res.plan.Warnings)}), nil
}

type started struct {
	apply sqlc.FirewallApply
	jobID uuid.UUID
	plan  firewall.Plan
}

// start plans, enforces the dangerous action rules and starts the apply job
// atomically with its audit entry.
func (s *Service) start(ctx context.Context, p auth.Principal, entry audit.Entry, srv sqlc.Server, rs firewall.Ruleset, tmpl string,
	rollbackAfter time.Duration, force bool, confirmName, expectedHash string, reverts uuid.UUID) (started, error) {
	if !s.m.Connected(srv.ID) {
		return started{}, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, firewall.ErrNotConnected))
	}
	plan := s.m.Plan(ctx, srv.ID, rs)
	entry.Details["ruleset"] = plan.Ruleset
	entry.Details["ruleset_hash"] = plan.Hash
	entry.Details["previous_ruleset"] = plan.Current
	entry.Details["previous_known"] = plan.CurrentKnown
	entry.Details["diff"] = plan.Diff
	entry.Details["warnings"] = plan.Warnings
	entry.Details["rollback_after_seconds"] = int(rollbackAfter / time.Second)
	if expectedHash != "" && (!plan.CurrentKnown || plan.CurrentHash != expectedHash) {
		return started{}, s.deny(ctx, entry, connect.CodeFailedPrecondition, "the current firewall differs from the planned state; plan again")
	}
	if len(plan.Warnings) > 0 {
		switch {
		case !force:
			return started{}, s.deny(ctx, entry, connect.CodeFailedPrecondition,
				fmt.Sprintf("the ruleset may lock out SSH, the panel connection or Kubernetes (%d warnings): force, confirm_name and a fresh second factor are required", len(plan.Warnings)))
		case srv.Name == "" || confirmName != srv.Name:
			return started{}, s.deny(ctx, entry, connect.CodeFailedPrecondition, "confirm_name does not match the server name")
		case !freshMFACtx(ctx, p, s.now(), s.opts.FreshMFAWindow):
			return started{}, s.deny(ctx, entry, connect.CodePermissionDenied, auth.FreshMFAMessage)
		}
	}
	var out started
	out.plan = plan
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rec, job, err := s.m.StartApply(ctx, tx, firewall.StartParams{
			ServerID: srv.ID, Ruleset: plan.Ruleset, Previous: plan.Current, TemplateName: tmpl, Warnings: plan.Warnings,
			RollbackAfter: rollbackAfter, Force: force && len(plan.Warnings) > 0, RevertsApplyID: reverts,
			CreatedBy: p.Username, CreatedByID: p.UserID,
		})
		if err != nil {
			return err
		}
		out.apply, out.jobID = rec, job.ID
		entry.Details["apply_id"] = rec.ID.String()
		entry.Details["job_id"] = job.ID.String()
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if errors.Is(err, firewall.ErrApplyInProgress) {
		return started{}, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, err))
	}
	if err != nil {
		s.log.Error("start firewall apply", "server_id", srv.ID, "err", err)
		return started{}, s.fail(ctx, entry, connect.NewError(connect.CodeInternal, errors.New("internal error")))
	}
	return out, nil
}

// GetApplyStatus implements FirewallServiceHandler.
func (s *Service) GetApplyStatus(ctx context.Context, req *connect.Request[apiv1.GetApplyStatusRequest]) (*connect.Response[apiv1.GetApplyStatusResponse], error) {
	id, err := parseID(req.Msg.GetApplyId(), "apply id")
	if err != nil {
		return nil, err
	}
	rec, err := s.store.GetFirewallApply(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errApplyNotFound
	}
	if err != nil {
		return nil, s.internal("get firewall apply", err)
	}
	return connect.NewResponse(&apiv1.GetApplyStatusResponse{Apply: applyToProto(rec)}), nil
}

// ListApplies implements FirewallServiceHandler.
func (s *Service) ListApplies(ctx context.Context, req *connect.Request[apiv1.ListFirewallAppliesRequest]) (*connect.Response[apiv1.ListFirewallAppliesResponse], error) {
	id, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	limit := req.Msg.GetLimit()
	switch {
	case limit == 0:
		limit = 50
	case limit > 200:
		return nil, invalid(errors.New("limit must be at most 200"))
	}
	rows, err := s.store.ListFirewallApplies(ctx, sqlc.ListFirewallAppliesParams{ServerID: id, MaxRows: int32(limit)})
	if err != nil {
		return nil, s.internal("list firewall applies", err)
	}
	out := make([]*apiv1.FirewallApply, len(rows))
	for i, r := range rows {
		out[i] = applyToProto(r)
	}
	return connect.NewResponse(&apiv1.ListFirewallAppliesResponse{Applies: out}), nil
}

// RollbackFirewall implements FirewallServiceHandler.
func (s *Service) RollbackFirewall(ctx context.Context, req *connect.Request[apiv1.RollbackFirewallRequest]) (*connect.Response[apiv1.RollbackFirewallResponse], error) {
	m := req.Msg
	serverID, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	applyID, err := parseID(m.GetApplyId(), "apply id")
	if err != nil {
		return nil, err
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "firewall.rollback", "server", serverID.String())
	entry.Details["apply_id"] = applyID.String()
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	srv, err := s.server(ctx, serverID)
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	rec, err := s.store.GetFirewallApply(ctx, applyID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && rec.ServerID != serverID) {
		return nil, s.fail(ctx, entry, errApplyNotFound)
	}
	if err != nil {
		return nil, s.fail(ctx, entry, s.internal("get firewall apply", err))
	}
	entry.Details["apply_state"] = rec.State
	switch firewall.ApplyState(rec.State) {
	case firewall.StatePlanned, firewall.StateApplied:
		entry.Details["mode"] = "pending"
		updated, err := s.m.RollbackPending(ctx, rec, p.Username)
		switch {
		case errors.Is(err, firewall.ErrNotConnected):
			return nil, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("agent not connected; without confirmation it restores the previous ruleset by itself")))
		case errors.Is(err, firewall.ErrRejected):
			return nil, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, err))
		case err != nil:
			return nil, s.fail(ctx, entry, s.internal("rollback firewall apply", err))
		}
		entry.Details["new_state"] = updated.State
		if err := s.audit.Write(ctx, entry); err != nil {
			return nil, s.internal("audit", err)
		}
		return connect.NewResponse(&apiv1.RollbackFirewallResponse{Apply: applyToProto(updated)}), nil
	case firewall.StateConfirmed:
		entry.Details["mode"] = "revert"
		latest, err := s.store.GetLatestConfirmedFirewallApply(ctx, serverID)
		if err != nil || latest.ID != rec.ID {
			return nil, s.deny(ctx, entry, connect.CodeFailedPrecondition, "only the latest confirmed apply of a server can be reverted")
		}
		if rec.PreviousRuleset == nil {
			return nil, s.deny(ctx, entry, connect.CodeFailedPrecondition, "the ruleset before this apply is unknown; apply the desired ruleset instead")
		}
		prev, err := firewall.ParseRuleset(rec.PreviousRuleset)
		if err == nil {
			prev, err = s.m.Normalize(prev)
		}
		if err != nil {
			return nil, s.deny(ctx, entry, connect.CodeFailedPrecondition, textutil.Clean("the previous ruleset cannot be applied again: "+err.Error(), 512))
		}
		res, err := s.start(ctx, p, entry, srv, prev, "", s.m.Config().DefaultRollbackAfter.Duration, m.GetForce(), m.GetConfirmName(), "", rec.ID)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&apiv1.RollbackFirewallResponse{Apply: applyToProto(rec), RevertApplyId: res.apply.ID.String(),
			JobId: res.jobID.String()}), nil
	default:
		return nil, s.deny(ctx, entry, connect.CodeFailedPrecondition, "apply is "+rec.State+" and cannot be rolled back")
	}
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

// ListTemplates implements FirewallServiceHandler.
func (s *Service) ListTemplates(ctx context.Context, _ *connect.Request[apiv1.ListFirewallTemplatesRequest]) (*connect.Response[apiv1.ListFirewallTemplatesResponse], error) {
	rows, err := s.store.ListFirewallTemplates(ctx)
	if err != nil {
		return nil, s.internal("list firewall templates", err)
	}
	out := make([]*apiv1.FirewallTemplate, len(rows))
	for i, t := range rows {
		out[i] = templateToProto(t)
	}
	return connect.NewResponse(&apiv1.ListFirewallTemplatesResponse{Templates: out}), nil
}

func (s *Service) templateInput(name, description string, rs *apiv1.FirewallRuleset) (firewall.Ruleset, error) {
	if !firewall.ValidTemplateName(name) {
		return firewall.Ruleset{}, invalid(errors.New("invalid template name (letters, digits, space and ._- , at most 63 characters)"))
	}
	if err := firewall.ValidateDescription(description); err != nil {
		return firewall.Ruleset{}, invalid(err)
	}
	r, err := rulesetFromProto(rs)
	if err != nil {
		return firewall.Ruleset{}, invalid(err)
	}
	n, err := s.m.Normalize(r)
	if err != nil {
		return firewall.Ruleset{}, invalid(err)
	}
	return n, nil
}

// CreateTemplate implements FirewallServiceHandler.
func (s *Service) CreateTemplate(ctx context.Context, req *connect.Request[apiv1.CreateFirewallTemplateRequest]) (*connect.Response[apiv1.CreateFirewallTemplateResponse], error) {
	m := req.Msg
	p := principal(ctx)
	entry := actorEntry(ctx, p, "firewall.template.create", "firewall_template", "")
	entry.Details["name"] = m.GetName()
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	rs, err := s.templateInput(m.GetName(), m.GetDescription(), m.GetRuleset())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["description"] = m.GetDescription()
	entry.Details["ruleset"] = rs
	n, err := s.store.CountFirewallTemplates(ctx)
	if err != nil {
		return nil, s.fail(ctx, entry, s.internal("count templates", err))
	}
	if n >= int64(s.m.Config().MaxTemplates) {
		return nil, s.deny(ctx, entry, connect.CodeResourceExhausted, fmt.Sprintf("at most %d templates allowed", s.m.Config().MaxTemplates))
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, s.fail(ctx, entry, s.internal("uuid", err))
	}
	entry.TargetID = id.String()
	var t sqlc.FirewallTemplate
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		t, err = sqlc.New(tx).InsertFirewallTemplate(ctx, sqlc.InsertFirewallTemplateParams{
			ID: id, Name: m.GetName(), Description: m.GetDescription(), Ruleset: rs.JSON(), CreatedBy: p.Username})
		if err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.templateWriteFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.CreateFirewallTemplateResponse{Template: templateToProto(t)}), nil
}

// UpdateTemplate implements FirewallServiceHandler.
func (s *Service) UpdateTemplate(ctx context.Context, req *connect.Request[apiv1.UpdateFirewallTemplateRequest]) (*connect.Response[apiv1.UpdateFirewallTemplateResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetId(), "template id")
	if err != nil {
		return nil, err
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "firewall.template.update", "firewall_template", id.String())
	entry.Details["name"] = m.GetName()
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	rs, err := s.templateInput(m.GetName(), m.GetDescription(), m.GetRuleset())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["description"] = m.GetDescription()
	entry.Details["ruleset"] = rs
	var t sqlc.FirewallTemplate
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		old, err := q.GetFirewallTemplate(ctx, id)
		if err != nil {
			return err
		}
		entry.Details["previous_name"] = old.Name
		if prev, err := firewall.ParseRuleset(old.Ruleset); err == nil {
			entry.Details["previous_ruleset"] = prev
			entry.Details["diff"] = firewall.Diff(&prev, rs)
		}
		t, err = q.UpdateFirewallTemplate(ctx, sqlc.UpdateFirewallTemplateParams{
			ID: id, Name: m.GetName(), Description: m.GetDescription(), Ruleset: rs.JSON(), UpdatedBy: p.Username})
		if err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.templateWriteFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.UpdateFirewallTemplateResponse{Template: templateToProto(t)}), nil
}

// DeleteTemplate implements FirewallServiceHandler.
func (s *Service) DeleteTemplate(ctx context.Context, req *connect.Request[apiv1.DeleteFirewallTemplateRequest]) (*connect.Response[apiv1.DeleteFirewallTemplateResponse], error) {
	id, err := parseID(req.Msg.GetId(), "template id")
	if err != nil {
		return nil, err
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "firewall.template.delete", "firewall_template", id.String())
	if p.Role < auth.RoleOperator {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, "operator role required")
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		old, err := sqlc.New(tx).DeleteFirewallTemplate(ctx, id)
		if err != nil {
			return err
		}
		entry.Details["name"] = old.Name
		if prev, err := firewall.ParseRuleset(old.Ruleset); err == nil {
			entry.Details["ruleset"] = prev
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.templateWriteFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.DeleteFirewallTemplateResponse{}), nil
}

func (s *Service) templateWriteFailed(ctx context.Context, e audit.Entry, err error) error {
	var pe *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return s.fail(ctx, e, errTemplateNotFound)
	case errors.As(err, &pe) && pe.Code == "23505":
		return s.fail(ctx, e, connect.NewError(connect.CodeAlreadyExists, errors.New("a template with this name exists")))
	}
	s.log.Error("firewall template write", "action", e.Action, "err", err)
	return s.fail(ctx, e, connect.NewError(connect.CodeInternal, errors.New("internal error")))
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// input resolves exactly one of ruleset and template into a normalized ruleset.
func (s *Service) input(ctx context.Context, rs *apiv1.FirewallRuleset, template string) (firewall.Ruleset, string, error) {
	if (rs == nil) == (template == "") {
		return firewall.Ruleset{}, "", invalid(errors.New("exactly one of ruleset and template_name is required"))
	}
	var r firewall.Ruleset
	if template != "" {
		var err error
		r, err = s.m.ResolveTemplate(ctx, template)
		if errors.Is(err, firewall.ErrTemplateNotFound) {
			return firewall.Ruleset{}, "", errTemplateNotFound
		}
		if err != nil {
			return firewall.Ruleset{}, "", s.internal("resolve template", err)
		}
	} else {
		var err error
		if r, err = rulesetFromProto(rs); err != nil {
			return firewall.Ruleset{}, "", invalid(err)
		}
	}
	n, err := s.m.Normalize(r)
	if err != nil {
		return firewall.Ruleset{}, "", invalid(err)
	}
	return n, template, nil
}

func (s *Service) server(ctx context.Context, id uuid.UUID) (sqlc.Server, error) {
	srv, err := s.store.GetServer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Server{}, errServerNotFound
	}
	if err != nil {
		return sqlc.Server{}, s.internal("get server", err)
	}
	return srv, nil
}

// fail audits a failed request (result error) and returns err.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	msg := "internal error"
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		msg = cerr.Message()
	}
	e.Result, e.Error = audit.ResultError, textutil.Clean(msg, 1000)
	if aerr := s.audit.Write(ctx, e); aerr != nil {
		s.log.Error("audit failed request", "action", e.Action, "err", aerr)
	}
	return err
}

// deny audits a refused request (result denied).
func (s *Service) deny(ctx context.Context, e audit.Entry, code connect.Code, msg string) error {
	msg = textutil.Clean(msg, 1000)
	e.Result, e.Error = audit.ResultDenied, msg
	if aerr := s.audit.Write(ctx, e); aerr != nil {
		s.log.Error("audit denied request", "action", e.Action, "err", aerr)
	}
	return connect.NewError(code, errors.New(msg))
}

// freshMFACtx checks Principal.FreshMFA and additionally rejects non-dangerous
// API tokens even if a caller constructed a principal with a recent MFAAt.
func freshMFACtx(ctx context.Context, p auth.Principal, now time.Time, window time.Duration) bool {
	if tok, ok := auth.APITokenFrom(ctx); ok && !tok.Dangerous {
		return false
	}
	return p.FreshMFA(now, window)
}

func (s *Service) internal(what string, err error) error {
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalid(fmt.Errorf("invalid %s", what))
	}
	return id, nil
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func actorEntry(ctx context.Context, p auth.Principal, action, kind, id string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}
