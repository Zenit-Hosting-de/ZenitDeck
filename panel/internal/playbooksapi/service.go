// Package playbooksapi implements the Connect handlers of PlaybookService
// (proto/zenitdeck/api/v1/playbooks.proto) on top of panel/internal/playbooks.
//
// Access (Policy): list/get/runs read-only, plan/RunPlaybook operator
// (destructive runs and runs with user or sudo steps require a fresh second
// factor; user or sudo steps also require admin, checked per plan),
// create/update/delete admin. Every write (including stored plans) is audited
// with its result by panel/internal/playbooks.
package playbooksapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/playbooks"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of PlaybookService (merge into
// api.Policy()).
func Policy() map[string]auth.Access {
	return map[string]auth.Access{
		apiv1connect.PlaybookServiceListPlaybooksProcedure:  {MinRole: auth.RoleReadonly},
		apiv1connect.PlaybookServiceGetPlaybookProcedure:    {MinRole: auth.RoleReadonly},
		apiv1connect.PlaybookServicePlanPlaybookProcedure:   {MinRole: auth.RoleOperator},
		apiv1connect.PlaybookServiceListRunsProcedure:       {MinRole: auth.RoleReadonly},
		apiv1connect.PlaybookServiceGetRunProcedure:         {MinRole: auth.RoleReadonly},
		apiv1connect.PlaybookServiceRunPlaybookProcedure:    {MinRole: auth.RoleOperator},
		apiv1connect.PlaybookServiceCreatePlaybookProcedure: {MinRole: auth.RoleAdmin},
		apiv1connect.PlaybookServiceUpdatePlaybookProcedure: {MinRole: auth.RoleAdmin},
		apiv1connect.PlaybookServiceDeletePlaybookProcedure: {MinRole: auth.RoleAdmin},
	}
}

// Backend is the domain service (*playbooks.Service).
type Backend interface {
	List(ctx context.Context) ([]playbooks.Playbook, error)
	Get(ctx context.Context, id uuid.UUID) (playbooks.Playbook, error)
	Create(ctx context.Context, a playbooks.Actor, raw []byte) (playbooks.Playbook, error)
	Update(ctx context.Context, a playbooks.Actor, id uuid.UUID, raw []byte) (playbooks.Playbook, error)
	Delete(ctx context.Context, a playbooks.Actor, id uuid.UUID) error
	Plan(ctx context.Context, a playbooks.Actor, playbookID uuid.UUID, paramsJSON []byte, t rollout.Target, includeMaintenance bool) (playbooks.RunView, error)
	Run(ctx context.Context, a playbooks.Actor, req playbooks.RunRequest) (uuid.UUID, error)
	ListRuns(ctx context.Context, playbookID uuid.UUID, limit int) ([]playbooks.RunView, error)
	GetRun(ctx context.Context, id uuid.UUID) (playbooks.RunView, error)
	Config() playbooks.Config
}

var _ Backend = (*playbooks.Service)(nil)

// Service implements apiv1connect.PlaybookServiceHandler.
type Service struct {
	b   Backend
	log *slog.Logger
	// freshMFA is auth.fresh_mfa_window (steps that change users or sudo).
	freshMFA time.Duration
	now      func() time.Time
}

var _ apiv1connect.PlaybookServiceHandler = (*Service)(nil)

// NewService returns the handlers. freshMFAWindow is auth.fresh_mfa_window:
// runs with user or sudo steps need admin plus a second factor verified
// within it (playbooks.RequirementFor).
func NewService(b Backend, freshMFAWindow time.Duration, log *slog.Logger) (*Service, error) {
	if b == nil {
		return nil, errors.New("playbooksapi: backend is required")
	}
	if freshMFAWindow <= 0 {
		return nil, errors.New("playbooksapi: fresh MFA window must be positive")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{b: b, log: log.With("component", "playbooksapi"), freshMFA: freshMFAWindow, now: time.Now}, nil
}

// authorize returns the run check for the caller of ctx.
func (s *Service) authorize(ctx context.Context) func(playbooks.Requirement) error {
	p, ok := auth.PrincipalFrom(ctx)
	return func(r playbooks.Requirement) error {
		switch {
		case !ok || p.Role < r.MinRole:
			return fmt.Errorf("%w: steps of kind %v require the %s role", playbooks.ErrForbidden, r.Kinds, r.MinRole)
		case r.FreshMFA && !p.FreshMFA(s.now(), s.freshMFA):
			if len(r.Kinds) > 0 {
				return fmt.Errorf("%w: steps of kind %v require a fresh second factor: verify your TOTP code again", playbooks.ErrForbidden, r.Kinds)
			}
			return fmt.Errorf("%w: %s", playbooks.ErrForbidden, auth.FreshMFAMessage)
		}
		return nil
	}
}

func actor(ctx context.Context) playbooks.Actor {
	p, _ := auth.PrincipalFrom(ctx)
	return playbooks.Actor{UserID: p.UserID, Name: textutil.Clean(p.Username, 256), IP: textutil.Clean(web.ClientIP(ctx), 256)}
}

// mapErr converts domain errors to Connect errors.
func (s *Service) mapErr(what string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, playbooks.ErrInvalid), errors.Is(err, rollout.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, playbooks.ErrForbidden):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, playbooks.ErrNotFound), errors.Is(err, rollout.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, playbooks.ErrConflict), errors.Is(err, rollout.ErrConflict):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, err)
	}
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid %s", what))
	}
	return id, nil
}

// ListPlaybooks implements PlaybookServiceHandler.
func (s *Service) ListPlaybooks(ctx context.Context, _ *connect.Request[apiv1.ListPlaybooksRequest]) (*connect.Response[apiv1.ListPlaybooksResponse], error) {
	list, err := s.b.List(ctx)
	if err != nil {
		return nil, s.mapErr("list playbooks", err)
	}
	out := &apiv1.ListPlaybooksResponse{SchemaJson: string(playbooks.SchemaJSON)}
	for _, p := range list {
		out.Playbooks = append(out.Playbooks, PlaybookToProto(p))
	}
	return connect.NewResponse(out), nil
}

// GetPlaybook implements PlaybookServiceHandler.
func (s *Service) GetPlaybook(ctx context.Context, req *connect.Request[apiv1.GetPlaybookRequest]) (*connect.Response[apiv1.GetPlaybookResponse], error) {
	id, err := parseID(req.Msg.GetId(), "playbook id")
	if err != nil {
		return nil, err
	}
	p, err := s.b.Get(ctx, id)
	if err != nil {
		return nil, s.mapErr("get playbook", err)
	}
	return connect.NewResponse(&apiv1.GetPlaybookResponse{Playbook: PlaybookToProto(p)}), nil
}

// CreatePlaybook implements PlaybookServiceHandler.
func (s *Service) CreatePlaybook(ctx context.Context, req *connect.Request[apiv1.CreatePlaybookRequest]) (*connect.Response[apiv1.CreatePlaybookResponse], error) {
	p, err := s.b.Create(ctx, actor(ctx), []byte(req.Msg.GetDefinitionJson()))
	if err != nil {
		return nil, s.mapErr("create playbook", err)
	}
	return connect.NewResponse(&apiv1.CreatePlaybookResponse{Playbook: PlaybookToProto(p)}), nil
}

// UpdatePlaybook implements PlaybookServiceHandler.
func (s *Service) UpdatePlaybook(ctx context.Context, req *connect.Request[apiv1.UpdatePlaybookRequest]) (*connect.Response[apiv1.UpdatePlaybookResponse], error) {
	id, err := parseID(req.Msg.GetId(), "playbook id")
	if err != nil {
		return nil, err
	}
	p, err := s.b.Update(ctx, actor(ctx), id, []byte(req.Msg.GetDefinitionJson()))
	if err != nil {
		return nil, s.mapErr("update playbook", err)
	}
	return connect.NewResponse(&apiv1.UpdatePlaybookResponse{Playbook: PlaybookToProto(p)}), nil
}

// DeletePlaybook implements PlaybookServiceHandler.
func (s *Service) DeletePlaybook(ctx context.Context, req *connect.Request[apiv1.DeletePlaybookRequest]) (*connect.Response[apiv1.DeletePlaybookResponse], error) {
	id, err := parseID(req.Msg.GetId(), "playbook id")
	if err != nil {
		return nil, err
	}
	if err := s.b.Delete(ctx, actor(ctx), id); err != nil {
		return nil, s.mapErr("delete playbook", err)
	}
	return connect.NewResponse(&apiv1.DeletePlaybookResponse{}), nil
}

// PlanPlaybook implements PlaybookServiceHandler.
func (s *Service) PlanPlaybook(ctx context.Context, req *connect.Request[apiv1.PlanPlaybookRequest]) (*connect.Response[apiv1.PlanPlaybookResponse], error) {
	if p, ok := auth.PrincipalFrom(ctx); !ok || p.Role < auth.RoleOperator {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%w: planning requires the %s role", playbooks.ErrForbidden, auth.RoleOperator))
	}
	id, err := parseID(req.Msg.GetPlaybookId(), "playbook id")
	if err != nil {
		return nil, err
	}
	t, err := TargetFromProto(req.Msg.GetTarget(), s.b.Config().MaxServers)
	if err != nil {
		return nil, err
	}
	v, err := s.b.Plan(ctx, actor(ctx), id, []byte(req.Msg.GetParamsJson()), t, req.Msg.GetIncludeMaintenance())
	if err != nil {
		return nil, s.mapErr("plan playbook", err)
	}
	return connect.NewResponse(&apiv1.PlanPlaybookResponse{Plan: PlanToProto(v)}), nil
}

// RunPlaybook implements PlaybookServiceHandler.
func (s *Service) RunPlaybook(ctx context.Context, req *connect.Request[apiv1.RunPlaybookRequest]) (*connect.Response[apiv1.RunPlaybookResponse], error) {
	id, err := parseID(req.Msg.GetPlanId(), "plan id")
	if err != nil {
		return nil, err
	}
	st, err := StrategyFromProto(req.Msg.GetStrategy())
	if err != nil {
		return nil, err
	}
	rid, err := s.b.Run(ctx, actor(ctx), playbooks.RunRequest{PlanID: id, Strategy: st, ConfirmName: req.Msg.GetConfirmName(),
		Authorize: s.authorize(ctx)})
	if err != nil {
		return nil, s.mapErr("run playbook", err)
	}
	return connect.NewResponse(&apiv1.RunPlaybookResponse{RunId: id.String(), RolloutId: rid.String()}), nil
}

// ListRuns implements PlaybookServiceHandler.
func (s *Service) ListRuns(ctx context.Context, req *connect.Request[apiv1.ListPlaybookRunsRequest]) (*connect.Response[apiv1.ListPlaybookRunsResponse], error) {
	var pid uuid.UUID
	if req.Msg.GetPlaybookId() != "" {
		var err error
		if pid, err = parseID(req.Msg.GetPlaybookId(), "playbook id"); err != nil {
			return nil, err
		}
	}
	if req.Msg.GetLimit() > 200 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be at most 200"))
	}
	runs, err := s.b.ListRuns(ctx, pid, int(req.Msg.GetLimit()))
	if err != nil {
		return nil, s.mapErr("list runs", err)
	}
	out := &apiv1.ListPlaybookRunsResponse{}
	for _, r := range runs {
		out.Runs = append(out.Runs, RunToProto(r, false))
	}
	return connect.NewResponse(out), nil
}

// GetRun implements PlaybookServiceHandler.
func (s *Service) GetRun(ctx context.Context, req *connect.Request[apiv1.GetPlaybookRunRequest]) (*connect.Response[apiv1.GetPlaybookRunResponse], error) {
	id, err := parseID(req.Msg.GetId(), "run id")
	if err != nil {
		return nil, err
	}
	r, err := s.b.GetRun(ctx, id)
	if err != nil {
		return nil, s.mapErr("get run", err)
	}
	return connect.NewResponse(&apiv1.GetPlaybookRunResponse{Run: RunToProto(r, true)}), nil
}

// ---- conversion -------------------------------------------------------------

// PlaybookToProto converts a playbook.
func PlaybookToProto(p playbooks.Playbook) *apiv1.Playbook {
	out := &apiv1.Playbook{
		Id: p.ID.String(), Name: p.Definition.Name, Title: p.Definition.Title, Description: p.Definition.Description,
		Builtin: p.Builtin, Destructive: p.Definition.Destructive, DefinitionJson: playbooks.Pretty(p.Raw),
		StepCount: uint32(len(p.Definition.Steps)), ActionKinds: playbooks.ActionKindsOf(p.Definition), UpdatedBy: p.UpdatedBy,
	}
	if !p.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(p.CreatedAt)
	}
	if !p.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(p.UpdatedAt)
	}
	return out
}

// PlanToProto converts the plan of a run.
func PlanToProto(v playbooks.RunView) *apiv1.PlaybookPlan {
	r := v.Row
	out := &apiv1.PlaybookPlan{
		Id: r.ID.String(), PlaybookId: r.PlaybookID.String(), PlaybookName: r.PlaybookName, Destructive: r.Destructive,
		ParamsJson: string(r.Params), Target: TargetToProto(v.Target), IncludeMaintenance: r.IncludeMaintenance,
		Warnings: v.Plan.Warnings, ExpiresAt: timestamppb.New(r.ExpiresAt),
	}
	for _, s := range v.Plan.Servers {
		ps := &apiv1.PlannedServer{ServerId: s.ServerID.String(), ServerName: s.ServerName, Skipped: s.Skipped,
			SkipReason: s.SkipReason, OsFamily: s.OSFamily, Warnings: s.Warnings}
		for _, st := range s.Steps {
			ps.Steps = append(ps.Steps, &apiv1.PlannedStep{StepId: st.StepID, Name: st.Name, Kind: string(st.Kind),
				Skipped: st.Skipped, SkipReason: st.SkipReason, ContinueOnError: st.ContinueOnError,
				ActionJson: string(st.Action), Summary: st.Summary})
		}
		out.Servers = append(out.Servers, ps)
	}
	return out
}

var runStatus = map[string]apiv1.PlaybookRunStatus{
	playbooks.RunPlanned:   apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_PLANNED,
	playbooks.RunRunning:   apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_RUNNING,
	playbooks.RunSucceeded: apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_SUCCEEDED,
	playbooks.RunFailed:    apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_FAILED,
	playbooks.RunAborted:   apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_ABORTED,
	playbooks.RunExpired:   apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_EXPIRED,
}

var stepStatus = map[string]apiv1.PlaybookStepStatus{
	playbooks.StepPending:       apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_PENDING,
	playbooks.StepRunning:       apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_RUNNING,
	playbooks.StepSucceeded:     apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_SUCCEEDED,
	playbooks.StepFailed:        apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED,
	playbooks.StepSkipped:       apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_SKIPPED,
	playbooks.StepFailedIgnored: apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED_IGNORED,
}

// RunToProto converts a run; full adds steps and the plan.
func RunToProto(v playbooks.RunView, full bool) *apiv1.PlaybookRun {
	r := v.Row
	out := &apiv1.PlaybookRun{
		Id: r.ID.String(), PlaybookId: r.PlaybookID.String(), PlaybookName: r.PlaybookName, Status: runStatus[r.Status],
		ParamsJson: string(r.Params), Target: TargetToProto(v.Target), ServerCount: clampU32(int(r.ServerCount)),
		CreatedBy: r.CreatedBy, CreatedAt: timestamppb.New(r.CreatedAt),
	}
	if r.RolloutID.Valid {
		out.RolloutId = r.RolloutID.UUID.String()
	}
	if r.StartedAt != nil {
		out.StartedAt = timestamppb.New(*r.StartedAt)
	}
	if r.FinishedAt != nil {
		out.FinishedAt = timestamppb.New(*r.FinishedAt)
	}
	if !full {
		return out
	}
	out.Plan = PlanToProto(v)
	for _, s := range v.Steps {
		ps := &apiv1.PlaybookRunStep{ServerId: s.ServerID.String(), ServerName: s.ServerName, Index: clampU32(int(s.Idx)),
			StepId: s.StepID, Name: s.Name, Kind: s.Kind, Status: stepStatus[s.Status], Error: s.Error, ResultJson: string(s.Result)}
		if s.StartedAt != nil {
			ps.StartedAt = timestamppb.New(*s.StartedAt)
		}
		if s.FinishedAt != nil {
			ps.FinishedAt = timestamppb.New(*s.FinishedAt)
		}
		out.Steps = append(out.Steps, ps)
	}
	return out
}

func clampU32(v int) uint32 {
	if v < 0 {
		return 0
	}
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

func invalidf(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

// TargetFromProto converts a rollout target (same rules as ClusterService).
func TargetFromProto(t *apiv1.RolloutTarget, maxServers int) (rollout.Target, error) {
	switch v := t.GetTarget().(type) {
	case *apiv1.RolloutTarget_Cluster:
		id, err := parseID(v.Cluster.GetClusterId(), "cluster id")
		if err != nil {
			return rollout.Target{}, err
		}
		return rollout.Target{ClusterID: &id, Roles: v.Cluster.GetRoles()}, nil
	case *apiv1.RolloutTarget_Servers:
		raw := v.Servers.GetServerIds()
		if len(raw) == 0 {
			return rollout.Target{}, invalidf("target.servers.server_ids is empty")
		}
		if len(raw) > maxServers {
			return rollout.Target{}, invalidf("at most %d servers", maxServers)
		}
		ids := make([]uuid.UUID, 0, len(raw))
		for _, s := range raw {
			id, err := parseID(s, "server id")
			if err != nil {
				return rollout.Target{}, err
			}
			ids = append(ids, id)
		}
		return rollout.Target{ServerIDs: ids}, nil
	case *apiv1.RolloutTarget_Labels:
		if len(v.Labels.GetMatch()) == 0 {
			return rollout.Target{}, invalidf("target.labels.match is empty")
		}
		for k, val := range v.Labels.GetMatch() {
			if !textutil.IsClean(k) || !textutil.IsClean(val) {
				return rollout.Target{}, invalidf("target label must be valid UTF-8 without NUL characters")
			}
		}
		return rollout.Target{Labels: v.Labels.GetMatch()}, nil
	}
	return rollout.Target{}, invalidf("target is required")
}

// TargetToProto converts a rollout target.
func TargetToProto(t rollout.Target) *apiv1.RolloutTarget {
	switch {
	case t.ClusterID != nil:
		return &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Cluster{Cluster: &apiv1.ClusterTarget{
			ClusterId: t.ClusterID.String(), Roles: t.Roles}}}
	case len(t.ServerIDs) > 0:
		ids := make([]string, 0, len(t.ServerIDs))
		for _, id := range t.ServerIDs {
			ids = append(ids, id.String())
		}
		return &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Servers{Servers: &apiv1.ServerIdList{ServerIds: ids}}}
	case len(t.Labels) > 0:
		return &apiv1.RolloutTarget{Target: &apiv1.RolloutTarget_Labels{Labels: &apiv1.LabelSelector{Match: t.Labels}}}
	}
	return nil
}

// StrategyFromProto converts a rollout strategy (validated by the rollout
// manager).
func StrategyFromProto(s *apiv1.RolloutStrategy) (rollout.Strategy, error) {
	if s == nil {
		return rollout.Strategy{}, nil
	}
	const maxV = math.MaxInt32
	if s.GetBatchSize() > maxV || s.GetMaxFailures() > maxV || s.GetPauseBetweenSeconds() > maxV ||
		s.GetHealthCheck().GetWaitSeconds() > maxV {
		return rollout.Strategy{}, invalidf("strategy value out of range")
	}
	out := rollout.Strategy{BatchSize: int(s.GetBatchSize()), MaxFailures: int(s.GetMaxFailures()),
		PauseBetweenSeconds: int(s.GetPauseBetweenSeconds())}
	if hc := s.GetHealthCheck(); hc != nil {
		out.HealthCheck = rollout.HealthCheck{RequireOnline: hc.GetRequireOnline(), UnitsActive: hc.GetUnitsActive(),
			WaitSeconds: int(hc.GetWaitSeconds())}
		if hc.MaxCpuPercent != nil {
			v := hc.GetMaxCpuPercent()
			out.HealthCheck.MaxCPUPercent = &v
		}
	}
	return out, nil
}
