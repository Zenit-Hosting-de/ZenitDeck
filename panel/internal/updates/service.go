package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/enroll"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// ConnChecker reports whether an agent is connected (*gateway.Gateway).
type ConnChecker interface {
	IsConnected(agentID uuid.UUID) bool
}

// ServiceOptions configures the Connect handler.
type ServiceOptions struct {
	// FreshMFAWindow is how recent the second factor must be for RebootServer
	// (auth.fresh_mfa_window of the panel configuration).
	FreshMFAWindow time.Duration
	// NonCancelableKinds are job kinds CancelJob refuses (FailedPrecondition),
	// mapped to the hint returned to the caller; e.g. the rollout runner,
	// which is stopped with AbortRollout.
	NonCancelableKinds map[string]string
	// ReleasesDir is the panel's releases_dir; UpdateAgents resolves and
	// checks the target agent version there.
	ReleasesDir string
}

// Service implements apiv1connect.UpdateServiceHandler.
type Service struct {
	store  Store
	jobs   JobQueue
	agents ConnChecker
	audit  Auditor
	inTx   func(ctx context.Context, fn func(pgx.Tx) error) error
	cfg    Config
	opts   ServiceOptions
	log    *slog.Logger
	now    func() time.Time
}

var _ apiv1connect.UpdateServiceHandler = (*Service)(nil)

// NewService returns the handler. Jobs are enqueued in the same transaction as
// their audit entry.
func NewService(pool *pgxpool.Pool, store Store, q JobQueue, agents ConnChecker, al Auditor, log *slog.Logger, cfg Config, opts ServiceOptions) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if opts.FreshMFAWindow <= 0 {
		return nil, errors.New("updates: FreshMFAWindow must be positive")
	}
	return &Service{
		store: store, jobs: q, agents: agents, audit: al, cfg: cfg, opts: opts, log: log, now: time.Now,
		inTx: func(ctx context.Context, fn func(pgx.Tx) error) error { return pgx.BeginFunc(ctx, pool, fn) },
	}, nil
}

var (
	errServerNotFound = connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	errJobNotFound    = connect.NewError(connect.CodeNotFound, errors.New("job not found"))
	errConfirmName    = errors.New("confirm_name does not match the server name")
	kindFilterRe      = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
)

// ListUpdates implements UpdateServiceHandler.
func (s *Service) ListUpdates(ctx context.Context, req *connect.Request[apiv1.ListUpdatesRequest]) (*connect.Response[apiv1.ListUpdatesResponse], error) {
	m := req.Msg
	if len(m.GetServerIds()) > s.cfg.MaxServersPerRequest {
		return nil, invalid(fmt.Errorf("at most %d server ids allowed", s.cfg.MaxServersPerRequest))
	}
	var ids map[uuid.UUID]bool
	if len(m.GetServerIds()) > 0 {
		ids = make(map[uuid.UUID]bool, len(m.GetServerIds()))
		for _, raw := range m.GetServerIds() {
			id, err := parseServerID(raw)
			if err != nil {
				return nil, err
			}
			ids[id] = true
		}
	}
	selector := m.GetLabels()
	if err := enroll.ValidateLabels(selector); err != nil {
		return nil, invalid(err)
	}
	rows, err := s.store.ListServerUpdates(ctx)
	if err != nil {
		return nil, s.internal("list server updates", err)
	}
	var labels map[uuid.UUID]map[string]string
	if len(selector) > 0 {
		lrows, err := s.store.ListServerLabels(ctx)
		if err != nil {
			return nil, s.internal("list labels", err)
		}
		labels = map[uuid.UUID]map[string]string{}
		for _, l := range lrows {
			if labels[l.ServerID] == nil {
				labels[l.ServerID] = map[string]string{}
			}
			labels[l.ServerID][l.Key] = l.Value
		}
	}
	out := make([]*apiv1.ServerUpdates, 0, len(rows))
	for _, r := range rows {
		if ids != nil && !ids[r.ServerID] {
			continue
		}
		if !matchLabels(labels[r.ServerID], selector) {
			continue
		}
		su := &apiv1.ServerUpdates{
			ServerId: r.ServerID.String(), ServerName: r.ServerName, Connected: s.agents.IsConnected(r.ServerID),
			Manager: r.Manager, SecurityCount: uint32(max(r.SecurityCount, 0)), TotalCount: uint32(max(r.TotalCount, 0)),
			RebootRequired: r.RebootRequired, RefreshedAt: tsPtr(r.RefreshedAt), RefreshError: r.RefreshError,
			SecurityInfoAvailable: r.SecurityInfoAvailable,
		}
		if err := json.Unmarshal(r.RebootReasons, &su.RebootReasons); err != nil {
			s.log.Warn("decode reboot reasons", "server_id", r.ServerID, "err", err)
		}
		if !m.GetSummaryOnly() {
			var ups []storedUpdate
			if err := json.Unmarshal(r.Updates, &ups); err != nil {
				s.log.Warn("decode updates", "server_id", r.ServerID, "err", err)
			}
			su.Updates = make([]*apiv1.PackageUpdate, len(ups))
			for i, u := range ups {
				su.Updates[i] = u.proto()
			}
		}
		if len(r.LastUpgrade) > 0 && string(r.LastUpgrade) != "null" {
			var lu lastUpgrade
			if err := json.Unmarshal(r.LastUpgrade, &lu); err == nil {
				su.LastUpgrade = lu.proto()
			}
		}
		out = append(out, su)
	}
	return connect.NewResponse(&apiv1.ListUpdatesResponse{Servers: out}), nil
}

// RefreshUpdates implements UpdateServiceHandler.
func (s *Service) RefreshUpdates(ctx context.Context, req *connect.Request[apiv1.RefreshUpdatesRequest]) (*connect.Response[apiv1.RefreshUpdatesResponse], error) {
	id, err := parseServerID(req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "updates.refresh", id)
	if _, err := s.server(ctx, id); err != nil {
		return nil, s.denyOrFail(ctx, entry, err)
	}
	var jobID uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		rec, err := s.jobs.Enqueue(ctx, tx, KindRefresh, RefreshPayload{ServerID: id}, s.enqueueOpts(p, id, refreshDedupeKey(id.String()), time.Time{}))
		var dup *jobs.DuplicateError
		if errors.As(err, &dup) {
			jobID = dup.ExistingID
			entry.Details["reused_job"] = true
		} else if err != nil {
			return err
		} else {
			jobID = rec.ID
		}
		entry.Details["job_id"] = jobID.String()
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.writeFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.RefreshUpdatesResponse{JobId: jobID.String()}), nil
}

// InstallUpdates implements UpdateServiceHandler.
func (s *Service) InstallUpdates(ctx context.Context, req *connect.Request[apiv1.InstallUpdatesRequest]) (*connect.Response[apiv1.InstallUpdatesResponse], error) {
	m := req.Msg
	id, err := parseServerID(m.GetServerId())
	if err != nil {
		return nil, err
	}
	mode, ok := modeFromProto(m.GetMode())
	if !ok {
		return nil, invalid(errors.New("mode is required"))
	}
	policy, ok := rebootPolicyFromProto(m.GetRebootPolicy())
	if !ok {
		return nil, invalid(errors.New("reboot_policy is required"))
	}
	p := principal(ctx)
	payload := InstallPayload{ServerID: id, Mode: mode, Names: m.GetNames(), Autoremove: m.GetAutoremove(),
		RebootPolicy: policy, RequestedBy: p.Username}
	if err := payload.validate(s.cfg.MaxNames); err != nil {
		return nil, invalid(err)
	}
	var runAt time.Time
	if m.GetScheduleAt() != nil {
		if !m.GetScheduleAt().IsValid() {
			return nil, invalid(errors.New("invalid schedule_at"))
		}
		runAt = m.GetScheduleAt().AsTime()
		now := s.now()
		if runAt.Before(now.Add(-s.cfg.ScheduleSkew.Duration)) {
			return nil, invalid(errors.New("schedule_at lies in the past"))
		}
		if runAt.After(now.Add(s.cfg.MaxScheduleAhead.Duration)) {
			return nil, invalid(fmt.Errorf("schedule_at must be within %s", s.cfg.MaxScheduleAhead.Duration))
		}
	}
	entry := actorEntry(ctx, p, "updates.install", id)
	entry.Details = map[string]any{"mode": mode, "names": m.GetNames(), "autoremove": m.GetAutoremove(), "reboot_policy": policy}
	if !runAt.IsZero() {
		entry.Details["schedule_at"] = runAt.UTC().Format(time.RFC3339)
	}
	if policy != RebootNever && s.cfg.InstallRebootRequiresAdmin {
		if p.Role < auth.RoleAdmin {
			return nil, s.deny(ctx, entry, connect.CodePermissionDenied, errors.New("installing updates with a reboot requires the admin role"))
		}
		if !freshMFA(p, s.now(), s.opts.FreshMFAWindow) {
			return nil, s.deny(ctx, entry, connect.CodePermissionDenied, auth.ErrFreshMFARequired)
		}
	}
	if _, err := s.server(ctx, id); err != nil {
		return nil, s.denyOrFail(ctx, entry, err)
	}
	var jobID uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		rec, err := s.jobs.Enqueue(ctx, tx, KindInstall, payload, s.enqueueOpts(p, id, "", runAt))
		if err != nil {
			return err
		}
		jobID = rec.ID
		entry.Details["job_id"] = jobID.String()
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.writeFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.InstallUpdatesResponse{JobId: jobID.String()}), nil
}

// RebootServer implements UpdateServiceHandler. Requires (policy) the admin
// role, here a fresh second factor and confirm_name = server name.
func (s *Service) RebootServer(ctx context.Context, req *connect.Request[apiv1.RebootServerRequest]) (*connect.Response[apiv1.RebootServerResponse], error) {
	m := req.Msg
	id, err := parseServerID(m.GetServerId())
	if err != nil {
		return nil, err
	}
	delay := time.Duration(m.GetDelaySeconds()) * time.Second
	if m.GetDelaySeconds() != 0 && (delay < agentMinRebootDelay || delay > s.cfg.MaxRebootDelay.Duration) {
		return nil, invalid(fmt.Errorf("delay_seconds must be 0 or between %d and %d",
			int(agentMinRebootDelay/time.Second), int(s.cfg.MaxRebootDelay.Duration/time.Second)))
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "server.reboot", id)
	entry.Details = map[string]any{"confirm_name": m.GetConfirmName(), "delay_seconds": m.GetDelaySeconds()}
	if !freshMFA(p, s.now(), s.opts.FreshMFAWindow) {
		return nil, s.deny(ctx, entry, connect.CodePermissionDenied, auth.ErrFreshMFARequired)
	}
	srv, err := s.server(ctx, id)
	if err != nil {
		return nil, s.denyOrFail(ctx, entry, err)
	}
	entry.Details["name"] = srv.name
	if m.GetConfirmName() != srv.name {
		return nil, s.deny(ctx, entry, connect.CodeFailedPrecondition, errConfirmName)
	}
	var jobID uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		rec, err := s.jobs.Enqueue(ctx, tx, KindReboot, RebootPayload{ServerID: id, DelaySeconds: m.GetDelaySeconds(), RequestedBy: p.Username},
			s.enqueueOpts(p, id, "", time.Time{}))
		if err != nil {
			return err
		}
		jobID = rec.ID
		entry.Details["job_id"] = jobID.String()
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.writeFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.RebootServerResponse{JobId: jobID.String()}), nil
}

const (
	defaultPageSize = 50
	maxPageSize     = 200
)

// ListJobs implements UpdateServiceHandler.
func (s *Service) ListJobs(ctx context.Context, req *connect.Request[apiv1.ListJobsRequest]) (*connect.Response[apiv1.ListJobsResponse], error) {
	m := req.Msg
	f := jobs.ListFilter{Limit: defaultPageSize}
	if m.GetServerId() != "" {
		id, err := parseServerID(m.GetServerId())
		if err != nil {
			return nil, err
		}
		f.TargetKind, f.TargetID = "server", id.String()
	}
	if k := m.GetKind(); k != "" {
		if !kindFilterRe.MatchString(k) {
			return nil, invalid(errors.New("invalid kind"))
		}
		f.Kind = k
	}
	for _, st := range m.GetStates() {
		js, ok := stateFromProto(st)
		if !ok {
			return nil, invalid(errors.New("invalid state"))
		}
		f.States = append(f.States, js)
	}
	if ps := m.GetPageSize(); ps > 0 {
		if ps > maxPageSize {
			return nil, invalid(fmt.Errorf("page_size must be at most %d", maxPageSize))
		}
		f.Limit = int(ps)
	}
	if tok := m.GetPageToken(); tok != "" {
		id, err := uuid.Parse(tok)
		if err != nil {
			return nil, invalid(errors.New("invalid page_token"))
		}
		f.BeforeID = id
	}
	want := f.Limit
	f.Limit++ // one more to know whether another page exists
	recs, err := s.jobs.List(ctx, f)
	if err != nil {
		return nil, s.internal("list jobs", err)
	}
	resp := &apiv1.ListJobsResponse{}
	if len(recs) > want {
		recs = recs[:want]
		resp.NextPageToken = recs[want-1].ID.String()
	}
	for _, r := range recs {
		resp.Jobs = append(resp.Jobs, jobToProto(r))
	}
	return connect.NewResponse(resp), nil
}

// GetJob implements UpdateServiceHandler.
func (s *Service) GetJob(ctx context.Context, req *connect.Request[apiv1.GetJobRequest]) (*connect.Response[apiv1.GetJobResponse], error) {
	id, err := parseJobID(req.Msg.GetJobId())
	if err != nil {
		return nil, err
	}
	rec, err := s.jobs.Get(ctx, id)
	if errors.Is(err, jobs.ErrNotFound) {
		return nil, errJobNotFound
	}
	if err != nil {
		return nil, s.internal("get job", err)
	}
	return connect.NewResponse(&apiv1.GetJobResponse{Job: jobToProto(rec)}), nil
}

// operatorCancelableKinds lists job kinds an operator may cancel without admin
// privileges and a fresh second factor. Every other kind (including reboots,
// agent updates, provisioning, restores, compose deploys, firewall applies,
// playbooks, rollouts, uninstalls, SSH key syncs, and unknown future kinds)
// requires RoleAdmin plus a fresh second factor (and a dangerous API token
// when called with a token). updates.install is handled separately so installs
// with a reboot policy require admin step-up as well.
var operatorCancelableKinds = map[string]bool{
	KindRefresh:                     true,
	"drift.check":                   true,
	"containers.image_update_check": true,
	"gameservers.update_check":      true,
	"helm.index_refresh":            true,
}

func requiresAdminCancel(rec jobs.Record) bool {
	if operatorCancelableKinds[rec.Kind] {
		return false
	}
	if rec.Kind == KindInstall {
		var p InstallPayload
		if err := json.Unmarshal(rec.Payload, &p); err != nil {
			return true
		}
		return p.RebootPolicy != RebootNever
	}
	return true
}

// CancelJob implements UpdateServiceHandler.
func (s *Service) CancelJob(ctx context.Context, req *connect.Request[apiv1.CancelJobRequest]) (*connect.Response[apiv1.CancelJobResponse], error) {
	id, err := parseJobID(req.Msg.GetJobId())
	if err != nil {
		return nil, err
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "job.cancel", uuid.Nil)
	entry.TargetKind, entry.TargetID = "job", id.String()
	cur, err := s.jobs.Get(ctx, id)
	switch {
	case errors.Is(err, jobs.ErrNotFound):
		return nil, s.failClosed(ctx, entry, errJobNotFound, "not found")
	case err != nil:
		s.log.Error("cancel job: read job", "job_id", id, "err", err)
		return nil, s.failClosed(ctx, entry, connect.NewError(connect.CodeInternal, errors.New("internal error")), "internal error")
	}
	entry.Details["kind"] = cur.Kind
	entry.Details["job_target"] = cur.TargetKind + ":" + cur.TargetID
	if requiresAdminCancel(cur) {
		if p.Role < auth.RoleAdmin {
			return nil, s.deny(ctx, entry, connect.CodePermissionDenied, errors.New("canceling this job requires the admin role"))
		}
		if tok, ok := auth.APITokenFrom(ctx); ok && !tok.Dangerous {
			return nil, s.deny(ctx, entry, connect.CodePermissionDenied, auth.ErrFreshMFARequired)
		}
		if !freshMFA(p, s.now(), s.opts.FreshMFAWindow) {
			return nil, s.deny(ctx, entry, connect.CodePermissionDenied, auth.ErrFreshMFARequired)
		}
	}
	if hint, ok := s.opts.NonCancelableKinds[cur.Kind]; ok {
		msg := fmt.Sprintf("jobs of kind %s cannot be canceled: %s", cur.Kind, hint)
		return nil, s.failClosed(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, errors.New(msg)), msg)
	}
	rec, err := s.jobs.Cancel(ctx, id, p.Username)
	switch {
	case errors.Is(err, jobs.ErrNotFound):
		return nil, s.failClosed(ctx, entry, errJobNotFound, "not found")
	case errors.Is(err, jobs.ErrNotCancelable):
		return nil, s.failClosed(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, err), err.Error())
	case err != nil:
		s.log.Error("cancel job", "job_id", id, "err", err)
		return nil, s.failClosed(ctx, entry, connect.NewError(connect.CodeInternal, errors.New("internal error")), "internal error")
	}
	entry.Details["kind"] = rec.Kind
	entry.Details["job_target"] = rec.TargetKind + ":" + rec.TargetID
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	aerr := s.audit.Write(actx, entry)
	cancel()
	if aerr != nil {
		s.log.Error("audit job cancel", "job_id", id, "err", aerr)
		return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewResponse(&apiv1.CancelJobResponse{Job: jobToProto(rec)}), nil
}

// WatchJob implements UpdateServiceHandler.
func (s *Service) WatchJob(ctx context.Context, req *connect.Request[apiv1.WatchJobRequest], stream *connect.ServerStream[apiv1.JobEvent]) error {
	return s.watchJob(ctx, req.Msg, stream.Send)
}

func (s *Service) watchJob(ctx context.Context, m *apiv1.WatchJobRequest, send func(*apiv1.JobEvent) error) error {
	id, err := parseJobID(m.GetJobId())
	if err != nil {
		return err
	}
	if m.GetAfterSeq() > 1<<62 {
		return invalid(errors.New("invalid after_seq"))
	}
	err = s.jobs.Watch(ctx, id, int64(m.GetAfterSeq()), func(ev jobs.Event) error { return send(eventToProto(ev)) })
	switch {
	case errors.Is(err, jobs.ErrNotFound):
		return errJobNotFound
	case err == nil, errors.Is(err, context.Canceled):
		return nil
	}
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return err
	}
	return s.internal("watch job", err)
}

// ---------------------------------------------------------------------------

type serverInfo struct{ name string }

func (s *Service) server(ctx context.Context, id uuid.UUID) (serverInfo, error) {
	srv, err := s.store.GetServer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return serverInfo{}, errServerNotFound
	}
	if err != nil {
		return serverInfo{}, s.internal("get server", err)
	}
	return serverInfo{name: srv.Name}, nil
}

func (s *Service) enqueueOpts(p auth.Principal, serverID uuid.UUID, dedupe string, runAt time.Time) jobs.EnqueueOptions {
	return jobs.EnqueueOptions{RunAt: runAt, DedupeKey: dedupe, CreatedBy: p.Username, CreatedByID: p.UserID,
		TargetKind: "server", TargetID: serverID.String()}
}

// deny audits a denied request and returns a Connect error.
func (s *Service) deny(ctx context.Context, e audit.Entry, code connect.Code, err error) error {
	e.Result, e.Error = audit.ResultDenied, err.Error()
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	aerr := s.audit.Write(actx, e)
	cancel()
	if aerr != nil {
		s.log.Error("audit denied request", "action", e.Action, "err", aerr)
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewError(code, err)
}

func (s *Service) failClosed(ctx context.Context, e audit.Entry, err error, msg string) error {
	e.Result, e.Error = audit.ResultError, msg
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	aerr := s.audit.Write(actx, e)
	cancel()
	if aerr != nil {
		s.log.Error("audit failed request", "action", e.Action, "err", aerr)
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return err
}

// denyOrFail audits a failed precondition lookup (e.g. unknown server).
func (s *Service) denyOrFail(ctx context.Context, e audit.Entry, err error) error {
	var cerr *connect.Error
	msg := "internal error"
	if errors.As(err, &cerr) {
		msg = cerr.Message()
	}
	return s.fail(ctx, e, err, msg)
}

func (s *Service) fail(ctx context.Context, e audit.Entry, err error, msg string) error {
	e.Result, e.Error = audit.ResultError, msg
	if aerr := s.audit.Write(ctx, e); aerr != nil {
		s.log.Error("audit failed request", "action", e.Action, "err", aerr)
	}
	return err
}

// writeFailed audits a failed enqueue transaction and maps the error.
func (s *Service) writeFailed(ctx context.Context, e audit.Entry, err error) error {
	var cerr *connect.Error
	switch {
	case errors.As(err, &cerr):
		return s.fail(ctx, e, err, cerr.Message())
	case errors.Is(err, jobs.ErrInvalidOptions), errors.Is(err, jobs.ErrPayloadTooBig):
		return s.fail(ctx, e, invalid(err), err.Error())
	}
	s.log.Error("enqueue failed", "action", e.Action, "err", err)
	return s.fail(ctx, e, connect.NewError(connect.CodeInternal, errors.New("internal error")), "internal error")
}

func (s *Service) internal(what string, err error) error {
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseServerID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalid(errors.New("invalid server id"))
	}
	return id, nil
}

func parseJobID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalid(errors.New("invalid job id"))
	}
	return id, nil
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

// freshMFA mirrors the unexported helper of panel/internal/api (DeleteServer):
// the second factor must have been verified within window.
func freshMFA(p auth.Principal, now time.Time, window time.Duration) bool {
	return p.FreshMFA(now, window)
}

func actorEntry(ctx context.Context, p auth.Principal, action string, serverID uuid.UUID) audit.Entry {
	e := audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, Details: map[string]any{},
		Result: audit.ResultOK,
	}
	if serverID != uuid.Nil {
		e.TargetKind, e.TargetID = "server", serverID.String()
	}
	return e
}

func matchLabels(have, selector map[string]string) bool {
	for k, v := range selector {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func stateFromProto(s apiv1.JobState) (jobs.State, bool) {
	switch s {
	case apiv1.JobState_JOB_STATE_QUEUED:
		return jobs.StateQueued, true
	case apiv1.JobState_JOB_STATE_RUNNING:
		return jobs.StateRunning, true
	case apiv1.JobState_JOB_STATE_SUCCEEDED:
		return jobs.StateSucceeded, true
	case apiv1.JobState_JOB_STATE_FAILED:
		return jobs.StateFailed, true
	case apiv1.JobState_JOB_STATE_CANCELED:
		return jobs.StateCanceled, true
	}
	return "", false
}

func stateToProto(s jobs.State) apiv1.JobState {
	switch s {
	case jobs.StateQueued:
		return apiv1.JobState_JOB_STATE_QUEUED
	case jobs.StateRunning:
		return apiv1.JobState_JOB_STATE_RUNNING
	case jobs.StateSucceeded:
		return apiv1.JobState_JOB_STATE_SUCCEEDED
	case jobs.StateFailed:
		return apiv1.JobState_JOB_STATE_FAILED
	case jobs.StateCanceled:
		return apiv1.JobState_JOB_STATE_CANCELED
	}
	return apiv1.JobState_JOB_STATE_UNSPECIFIED
}

func jobToProto(r jobs.Record) *apiv1.Job {
	j := &apiv1.Job{
		Id: r.ID.String(), Kind: r.Kind, State: stateToProto(jobs.State(r.State)), TargetKind: r.TargetKind, TargetId: r.TargetID,
		CreatedBy: r.CreatedBy, CreatedAt: ts(r.CreatedAt), RunAt: ts(r.RunAt), StartedAt: tsPtr(r.StartedAt),
		FinishedAt: tsPtr(r.FinishedAt), Attempts: uint32(max(r.Attempts, 0)), MaxAttempts: uint32(max(r.MaxAttempts, 0)),
		Error: r.Error, PayloadJson: string(r.Payload), CanceledBy: r.CanceledBy, LastMessage: r.LastMessage,
		Percent: r.Percent,
	}
	if len(r.Result) > 0 {
		j.ResultJson = string(r.Result)
	}
	if r.ParentID.Valid {
		j.ParentId = r.ParentID.UUID.String()
	}
	return j
}

func eventToProto(ev jobs.Event) *apiv1.JobEvent {
	kind := apiv1.JobEventKind_JOB_EVENT_KIND_UNSPECIFIED
	switch ev.Kind {
	case jobs.EventProgress:
		kind = apiv1.JobEventKind_JOB_EVENT_KIND_PROGRESS
	case jobs.EventState:
		kind = apiv1.JobEventKind_JOB_EVENT_KIND_STATE
	case jobs.EventLog:
		kind = apiv1.JobEventKind_JOB_EVENT_KIND_LOG
	}
	out := &apiv1.JobEvent{
		JobId: ev.JobID.String(), Seq: uint64(max(ev.Seq, 0)), Time: ts(ev.Time), Kind: kind,
		State: stateToProto(ev.State), Message: ev.Message, Percent: int32(ev.Percent),
	}
	if len(ev.Result) > 0 {
		out.ResultJson = strings.TrimSpace(string(ev.Result))
	}
	return out
}
