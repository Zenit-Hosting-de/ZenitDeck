package clusterapi

import (
	"context"
	"errors"
	"math"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// --- proto -> rollout ----------------------------------------------------------

func targetFromProto(t *apiv1.RolloutTarget, maxServers int) (rollout.Target, error) {
	switch v := t.GetTarget().(type) {
	case *apiv1.RolloutTarget_Cluster:
		id, err := parseID(v.Cluster.GetClusterId(), "cluster id")
		if err != nil {
			return rollout.Target{}, err
		}
		return rollout.Target{ClusterID: &id, Roles: v.Cluster.GetRoles()}, nil
	case *apiv1.RolloutTarget_Servers:
		if len(v.Servers.GetServerIds()) == 0 {
			return rollout.Target{}, invalidf("target.servers.server_ids is empty")
		}
		ids, err := parseIDs(v.Servers.GetServerIds(), "server id", maxServers)
		if err != nil {
			return rollout.Target{}, err
		}
		return rollout.Target{ServerIDs: ids}, nil
	case *apiv1.RolloutTarget_Labels:
		if len(v.Labels.GetMatch()) == 0 {
			return rollout.Target{}, invalidf("target.labels.match is empty")
		}
		return rollout.Target{Labels: v.Labels.GetMatch()}, nil
	}
	return rollout.Target{}, invalidf("target is required")
}

func installModeFromProto(m apiv1.InstallMode) (string, error) {
	switch m {
	case apiv1.InstallMode_INSTALL_MODE_ALL:
		return updates.ModeAll, nil
	case apiv1.InstallMode_INSTALL_MODE_SECURITY:
		return updates.ModeSecurity, nil
	case apiv1.InstallMode_INSTALL_MODE_NAMES:
		return updates.ModeNames, nil
	}
	return "", invalidf("install_updates.mode is required")
}

func installModeToProto(m string) apiv1.InstallMode {
	switch m {
	case updates.ModeAll:
		return apiv1.InstallMode_INSTALL_MODE_ALL
	case updates.ModeSecurity:
		return apiv1.InstallMode_INSTALL_MODE_SECURITY
	case updates.ModeNames:
		return apiv1.InstallMode_INSTALL_MODE_NAMES
	}
	return apiv1.InstallMode_INSTALL_MODE_UNSPECIFIED
}

func rebootPolicyFromProto(p apiv1.RebootPolicy) (string, error) {
	switch p {
	case apiv1.RebootPolicy_REBOOT_POLICY_NEVER:
		return updates.RebootNever, nil
	case apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED:
		return updates.RebootIfRequired, nil
	case apiv1.RebootPolicy_REBOOT_POLICY_ALWAYS:
		return updates.RebootAlways, nil
	}
	return "", invalidf("install_updates.reboot_policy is required")
}

func rebootPolicyToProto(p string) apiv1.RebootPolicy {
	switch p {
	case updates.RebootNever:
		return apiv1.RebootPolicy_REBOOT_POLICY_NEVER
	case updates.RebootIfRequired:
		return apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED
	case updates.RebootAlways:
		return apiv1.RebootPolicy_REBOOT_POLICY_ALWAYS
	}
	return apiv1.RebootPolicy_REBOOT_POLICY_UNSPECIFIED
}

func actionFromProto(a *apiv1.RolloutAction, maxItems int) (rollout.Action, error) {
	switch v := a.GetAction().(type) {
	case *apiv1.RolloutAction_InstallUpdates:
		mode, err := installModeFromProto(v.InstallUpdates.GetMode())
		if err != nil {
			return rollout.Action{}, err
		}
		rp, err := rebootPolicyFromProto(v.InstallUpdates.GetRebootPolicy())
		if err != nil {
			return rollout.Action{}, err
		}
		return rollout.Action{Type: rollout.ActionInstallUpdates, InstallUpdates: &rollout.InstallUpdates{
			Mode: mode, Names: v.InstallUpdates.GetNames(), Autoremove: v.InstallUpdates.GetAutoremove(), RebootPolicy: rp}}, nil
	case *apiv1.RolloutAction_RestartUnit:
		return rollout.Action{Type: rollout.ActionRestartUnit, RestartUnit: &rollout.RestartUnit{Unit: v.RestartUnit.GetUnit()}}, nil
	case *apiv1.RolloutAction_Reconcile:
		cid, err := parseID(v.Reconcile.GetClusterId(), "reconcile.cluster_id")
		if err != nil {
			return rollout.Action{}, err
		}
		items, err := parseIDs(v.Reconcile.GetItemIds(), "item id", maxItems)
		if err != nil {
			return rollout.Action{}, err
		}
		return rollout.Action{Type: rollout.ActionReconcile, Reconcile: &rollout.Reconcile{ClusterID: cid, ItemIDs: items}}, nil
	case *apiv1.RolloutAction_Reboot:
		return rollout.Action{Type: rollout.ActionReboot, Reboot: &rollout.Reboot{DelaySeconds: v.Reboot.GetDelaySeconds()}}, nil
	case *apiv1.RolloutAction_Playbook:
		// Playbook rollouts need a planned run (PlaybookService.StartRun).
		return rollout.Action{}, invalidf("playbook rollouts are started with PlaybookService.StartRun")
	}
	return rollout.Action{}, invalidf("action is required")
}

// strategyFromProto converts the strategy; range checks happen in
// rollout.Strategy.Normalize (values are bounded to int32 here).
func strategyFromProto(s *apiv1.RolloutStrategy) (rollout.Strategy, error) {
	if s == nil {
		return rollout.Strategy{}, nil
	}
	bound := func(v uint32, what string) (int, error) {
		if v > math.MaxInt32 {
			return 0, invalidf("%s out of range", what)
		}
		return int(v), nil
	}
	var out rollout.Strategy
	var err error
	if out.BatchSize, err = bound(s.GetBatchSize(), "batch_size"); err != nil {
		return out, err
	}
	if out.MaxFailures, err = bound(s.GetMaxFailures(), "max_failures"); err != nil {
		return out, err
	}
	if out.PauseBetweenSeconds, err = bound(s.GetPauseBetweenSeconds(), "pause_between_seconds"); err != nil {
		return out, err
	}
	if hc := s.GetHealthCheck(); hc != nil {
		out.HealthCheck = rollout.HealthCheck{RequireOnline: hc.GetRequireOnline(), UnitsActive: hc.GetUnitsActive()}
		if hc.MaxCpuPercent != nil {
			v := hc.GetMaxCpuPercent()
			out.HealthCheck.MaxCPUPercent = &v
		}
		if out.HealthCheck.WaitSeconds, err = bound(hc.GetWaitSeconds(), "health_check.wait_seconds"); err != nil {
			return out, err
		}
	}
	return out, nil
}

// --- rollout -> proto ----------------------------------------------------------

func targetToProto(t rollout.Target) *apiv1.RolloutTarget {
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

func actionToProto(a rollout.Action) *apiv1.RolloutAction {
	switch {
	case a.Type == rollout.ActionInstallUpdates && a.InstallUpdates != nil:
		return &apiv1.RolloutAction{Action: &apiv1.RolloutAction_InstallUpdates{InstallUpdates: &apiv1.InstallUpdatesAction{
			Mode: installModeToProto(a.InstallUpdates.Mode), Names: a.InstallUpdates.Names,
			Autoremove: a.InstallUpdates.Autoremove, RebootPolicy: rebootPolicyToProto(a.InstallUpdates.RebootPolicy)}}}
	case a.Type == rollout.ActionRestartUnit && a.RestartUnit != nil:
		return &apiv1.RolloutAction{Action: &apiv1.RolloutAction_RestartUnit{RestartUnit: &apiv1.RestartUnitAction{Unit: a.RestartUnit.Unit}}}
	case a.Type == rollout.ActionReconcile && a.Reconcile != nil:
		ids := make([]string, 0, len(a.Reconcile.ItemIDs))
		for _, id := range a.Reconcile.ItemIDs {
			ids = append(ids, id.String())
		}
		return &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Reconcile{Reconcile: &apiv1.ReconcileAction{
			ClusterId: a.Reconcile.ClusterID.String(), ItemIds: ids}}}
	case a.Type == rollout.ActionReboot && a.Reboot != nil:
		return &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Reboot{Reboot: &apiv1.RebootAction{DelaySeconds: a.Reboot.DelaySeconds}}}
	case a.Type == rollout.ActionPlaybook && a.Playbook != nil:
		return &apiv1.RolloutAction{Action: &apiv1.RolloutAction_Playbook{Playbook: &apiv1.PlaybookAction{RunId: a.Playbook.RunID.String()}}}
	}
	return nil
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

func strategyToProto(s rollout.Strategy) *apiv1.RolloutStrategy {
	hc := &apiv1.HealthCheck{RequireOnline: s.HealthCheck.RequireOnline, UnitsActive: s.HealthCheck.UnitsActive,
		WaitSeconds: clampU32(s.HealthCheck.WaitSeconds)}
	if s.HealthCheck.MaxCPUPercent != nil {
		v := *s.HealthCheck.MaxCPUPercent
		hc.MaxCpuPercent = &v
	}
	return &apiv1.RolloutStrategy{BatchSize: clampU32(s.BatchSize), MaxFailures: clampU32(s.MaxFailures),
		PauseBetweenSeconds: clampU32(s.PauseBetweenSeconds), HealthCheck: hc}
}

var statusToProto = map[rollout.Status]apiv1.RolloutStatus{
	rollout.StatusPending:         apiv1.RolloutStatus_ROLLOUT_STATUS_PENDING,
	rollout.StatusRunning:         apiv1.RolloutStatus_ROLLOUT_STATUS_RUNNING,
	rollout.StatusPaused:          apiv1.RolloutStatus_ROLLOUT_STATUS_PAUSED,
	rollout.StatusPausedOnFailure: apiv1.RolloutStatus_ROLLOUT_STATUS_PAUSED_ON_FAILURE,
	rollout.StatusSucceeded:       apiv1.RolloutStatus_ROLLOUT_STATUS_SUCCEEDED,
	rollout.StatusFailed:          apiv1.RolloutStatus_ROLLOUT_STATUS_FAILED,
	rollout.StatusAborted:         apiv1.RolloutStatus_ROLLOUT_STATUS_ABORTED,
}

func statusFromProto(s apiv1.RolloutStatus) (rollout.Status, bool) {
	for k, v := range statusToProto {
		if v == s {
			return k, true
		}
	}
	return "", false
}

var stepStatusToProto = map[rollout.StepStatus]apiv1.RolloutStepStatus{
	rollout.StepPending:   apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_PENDING,
	rollout.StepRunning:   apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_RUNNING,
	rollout.StepSucceeded: apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_SUCCEEDED,
	rollout.StepFailed:    apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_FAILED,
	rollout.StepSkipped:   apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_SKIPPED,
	rollout.StepAborted:   apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_ABORTED,
}

func nullID(id uuid.NullUUID) string {
	if !id.Valid {
		return ""
	}
	return id.UUID.String()
}

func stepToProto(s rollout.Step) *apiv1.RolloutStep {
	out := &apiv1.RolloutStep{Id: nullID(uuid.NullUUID{UUID: s.ID, Valid: s.ID != uuid.Nil}), Index: clampU32(s.Index),
		Batch: clampU32(s.Batch), ServerId: nullID(s.ServerID), ServerName: s.ServerName, Status: stepStatusToProto[s.Status],
		Message: s.Message, Error: s.Error, ChildJobId: nullID(s.ChildJobID), StartedAt: tsPtr(s.StartedAt),
		FinishedAt: tsPtr(s.FinishedAt)}
	if len(s.Result) > 0 && string(s.Result) != "null" {
		out.ResultJson = string(s.Result)
	}
	if h := s.Health; h != nil {
		out.Health = &apiv1.HealthResult{Healthy: h.Healthy, Reasons: h.Reasons, CheckedAt: ts(h.CheckedAt)}
	}
	return out
}

// rolloutToProto converts a rollout; steps (and batches) are only present for
// detail views (r.Steps != nil). counts may be nil (list without counts).
func rolloutToProto(r rollout.Rollout, counts map[rollout.StepStatus]int) *apiv1.Rollout {
	out := &apiv1.Rollout{
		Id: nullID(uuid.NullUUID{UUID: r.ID, Valid: r.ID != uuid.Nil}), Name: r.Name, Kind: r.Kind, Status: statusToProto[r.Status],
		Target: targetToProto(r.Target), Action: actionToProto(r.Action), Strategy: strategyToProto(r.Strategy),
		ClusterId: nullID(r.ClusterID), IncludeMaintenance: r.IncludeMaintenance, CurrentBatch: clampU32(r.CurrentBatch),
		TotalBatches: clampU32(r.TotalBatches), Failures: clampU32(r.Failures), Error: r.Error, Warnings: r.Plan.Warnings,
		CreatedBy: r.CreatedBy, CreatedAt: ts(r.CreatedAt), StartedAt: tsPtr(r.StartedAt), FinishedAt: tsPtr(r.FinishedAt),
	}
	if r.Steps != nil {
		counts = r.Counts()
		for _, b := range r.Batches() {
			pb := &apiv1.RolloutBatch{Index: clampU32(b[0].Batch)}
			for _, s := range b {
				pb.Steps = append(pb.Steps, stepToProto(s))
			}
			out.Batches = append(out.Batches, pb)
		}
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	out.StepsTotal = clampU32(total)
	out.StepsSucceeded = clampU32(counts[rollout.StepSucceeded])
	out.StepsFailed = clampU32(counts[rollout.StepFailed])
	out.StepsSkipped = clampU32(counts[rollout.StepSkipped])
	return out
}

// --- RolloutService -----------------------------------------------------------

// checkRebootAllowed enforces rollout.reboot_requires_admin: rollouts that may
// reboot servers need the admin role and a fresh second factor (plus a
// dangerous flag for API tokens). Denials are audited.
func (s *Service) checkRebootAllowed(ctx context.Context, a rollout.Action, dryRun bool) error {
	return s.checkRebootAllowedAction(ctx, "rollout.start", a, dryRun)
}

func (s *Service) checkRebootAllowedAction(ctx context.Context, auditAction string, a rollout.Action, dryRun bool) error {
	if !a.RebootsServers() || !s.rbCfg.RebootRequiresAdmin || dryRun {
		return nil
	}
	p := principal(ctx)
	var err error
	switch {
	case p.Role < auth.RoleAdmin:
		err = connect.NewError(connect.CodePermissionDenied, errors.New("rollouts that may reboot servers require the admin role"))
	case !freshMFACtx(ctx, p, s.now(), s.cfg.FreshMFAWindow):
		err = auth.FreshMFAError()
	}
	if err == nil {
		return nil
	}
	e := actorEntry(ctx, auditAction, "workflow", "")
	e.Details["action"] = a.Type
	return s.fail(ctx, e, err)
}

// StartRollout implements RolloutServiceHandler.
func (s *Service) StartRollout(ctx context.Context, req *connect.Request[apiv1.StartRolloutRequest]) (*connect.Response[apiv1.StartRolloutResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "rollout.start", "workflow", "")
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	target, err := targetFromProto(m.GetTarget(), s.rbCfg.MaxServers)
	if err == nil {
		var act rollout.Action
		if act, err = actionFromProto(m.GetAction(), s.rbCfg.MaxItems); err == nil {
			var st rollout.Strategy
			if st, err = strategyFromProto(m.GetStrategy()); err == nil {
				return s.startRollout(ctx, rollout.StartRequest{Name: m.GetName(), Target: target, Action: act, Strategy: st,
					IncludeMaintenance: m.GetIncludeMaintenance(), DryRun: m.GetDryRun()})
			}
		}
	}
	if !m.GetDryRun() {
		return nil, s.fail(ctx, e, err)
	}
	return nil, err
}

func (s *Service) startRollout(ctx context.Context, sr rollout.StartRequest) (*connect.Response[apiv1.StartRolloutResponse], error) {
	if sr.Action.Type == rollout.ActionReconcile {
		sr.Kind = rollout.KindReconcile
	}
	if err := s.checkRebootAllowed(ctx, sr.Action, sr.DryRun); err != nil {
		return nil, err
	}
	ro, err := s.d.Rollouts.Start(ctx, rolloutActor(ctx), sr)
	if err != nil {
		return nil, s.rolloutErr("start rollout", err)
	}
	return connect.NewResponse(&apiv1.StartRolloutResponse{Rollout: rolloutToProto(ro, nil)}), nil
}

// ListRollouts implements RolloutServiceHandler (newest first, keyset paging
// by id).
func (s *Service) ListRollouts(ctx context.Context, req *connect.Request[apiv1.ListRolloutsRequest]) (*connect.Response[apiv1.ListRolloutsResponse], error) {
	m := req.Msg
	f := rollout.ListFilter{Limit: s.cfg.DefaultPageSize}
	if m.GetPageSize() > 0 {
		f.Limit = int(min(m.GetPageSize(), uint32(s.cfg.MaxPageSize)))
	}
	if m.GetClusterId() != "" {
		id, err := parseID(m.GetClusterId(), "cluster id")
		if err != nil {
			return nil, err
		}
		f.ClusterID = id
	}
	if m.GetPageToken() != "" {
		id, err := parseID(m.GetPageToken(), "page token")
		if err != nil {
			return nil, err
		}
		f.BeforeID = id
	}
	if len(m.GetStatuses()) > len(statusToProto) {
		return nil, invalidf("too many statuses")
	}
	for _, st := range m.GetStatuses() {
		v, ok := statusFromProto(st)
		if !ok {
			return nil, invalidf("invalid status %d", st)
		}
		f.Statuses = append(f.Statuses, v)
	}
	limit := f.Limit
	f.Limit = limit + 1
	list, err := s.d.Rollouts.List(ctx, f)
	if err != nil {
		return nil, s.internal("list rollouts", err)
	}
	out := &apiv1.ListRolloutsResponse{}
	if len(list) > limit {
		list = list[:limit]
		out.NextPageToken = list[limit-1].ID.String()
	}
	for _, r := range list {
		counts, err := s.d.Rollouts.StepCounts(ctx, r.ID)
		if err != nil {
			return nil, s.internal("rollout step counts", err)
		}
		out.Rollouts = append(out.Rollouts, rolloutToProto(r, counts))
	}
	return connect.NewResponse(out), nil
}

// GetRollout implements RolloutServiceHandler.
func (s *Service) GetRollout(ctx context.Context, req *connect.Request[apiv1.GetRolloutRequest]) (*connect.Response[apiv1.GetRolloutResponse], error) {
	id, err := parseID(req.Msg.GetRolloutId(), "rollout id")
	if err != nil {
		return nil, err
	}
	ro, err := s.d.Rollouts.Get(ctx, id)
	if err != nil && !errors.Is(err, rollout.ErrInvalidDefinition) {
		// An invalid stored definition is still shown (and can be aborted).
		return nil, s.rolloutErr("get rollout", err)
	}
	return connect.NewResponse(&apiv1.GetRolloutResponse{Rollout: rolloutToProto(ro, nil)}), nil
}

// transition runs Pause/Resume/Abort (audited by rollout.Manager).
func (s *Service) transition(ctx context.Context, rawID string, f func(rollout.Actor, uuid.UUID) (rollout.Rollout, error), action string) (*apiv1.Rollout, error) {
	if err := requireRole(ctx, auth.RoleOperator, "operator role required"); err != nil {
		e := actorEntry(ctx, action, "workflow", rawID)
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(rawID, "rollout id")
	if err != nil {
		e := actorEntry(ctx, action, "workflow", "")
		return nil, s.fail(ctx, e, err)
	}
	ro, err := f(rolloutActor(ctx), id)
	if err != nil {
		return nil, s.rolloutErr(action, err)
	}
	return rolloutToProto(ro, nil), nil
}

// PauseRollout implements RolloutServiceHandler.
func (s *Service) PauseRollout(ctx context.Context, req *connect.Request[apiv1.PauseRolloutRequest]) (*connect.Response[apiv1.PauseRolloutResponse], error) {
	ro, err := s.transition(ctx, req.Msg.GetRolloutId(), func(a rollout.Actor, id uuid.UUID) (rollout.Rollout, error) {
		return s.d.Rollouts.Pause(ctx, a, id)
	}, "rollout.pause")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.PauseRolloutResponse{Rollout: ro}), nil
}

// ResumeRollout implements RolloutServiceHandler.
func (s *Service) ResumeRollout(ctx context.Context, req *connect.Request[apiv1.ResumeRolloutRequest]) (*connect.Response[apiv1.ResumeRolloutResponse], error) {
	ro, err := s.transition(ctx, req.Msg.GetRolloutId(), func(a rollout.Actor, id uuid.UUID) (rollout.Rollout, error) {
		// Resuming a rollout that may reboot servers is subject to the same
		// rule as starting it.
		cur, err := s.d.Rollouts.Get(ctx, id)
		if err != nil {
			e := actorEntry(ctx, "rollout.resume", "workflow", id.String())
			return rollout.Rollout{}, s.fail(ctx, e, s.rolloutErr("rollout.resume", err))
		}
		if err := s.checkRebootAllowedAction(ctx, "rollout.resume", cur.Action, false); err != nil {
			return rollout.Rollout{}, err
		}
		return s.d.Rollouts.Resume(ctx, a, id, req.Msg.GetRetryFailed())
	}, "rollout.resume")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ResumeRolloutResponse{Rollout: ro}), nil
}

// AbortRollout implements RolloutServiceHandler.
func (s *Service) AbortRollout(ctx context.Context, req *connect.Request[apiv1.AbortRolloutRequest]) (*connect.Response[apiv1.AbortRolloutResponse], error) {
	ro, err := s.transition(ctx, req.Msg.GetRolloutId(), func(a rollout.Actor, id uuid.UUID) (rollout.Rollout, error) {
		return s.d.Rollouts.Abort(ctx, a, id)
	}, "rollout.abort")
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.AbortRolloutResponse{Rollout: ro}), nil
}

// WatchRollout implements RolloutServiceHandler: the current state, then
// every change until the rollout is final or the client goes away.
func (s *Service) WatchRollout(ctx context.Context, req *connect.Request[apiv1.WatchRolloutRequest], stream *connect.ServerStream[apiv1.WatchRolloutResponse]) error {
	id, err := parseID(req.Msg.GetRolloutId(), "rollout id")
	if err != nil {
		return err
	}
	if _, err := s.d.Rollouts.Get(ctx, id); err != nil && !errors.Is(err, rollout.ErrInvalidDefinition) {
		return s.rolloutErr("watch rollout", err)
	}
	err = s.d.Rollouts.Watch(ctx, id, func(r rollout.Rollout) error {
		return stream.Send(&apiv1.WatchRolloutResponse{Rollout: rolloutToProto(r, nil)})
	})
	if err != nil && ctx.Err() == nil {
		return s.rolloutErr("watch rollout", err)
	}
	return nil
}
