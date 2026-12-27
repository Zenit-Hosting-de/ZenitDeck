// Package rollout is the workflow engine for staged rollouts (Phase 1 step 5,
// docs/ARCHITECTURE.md 7): an action (install updates, restart a unit,
// reconcile configuration items, reboot) is executed on many servers in
// batches of strategy.batch_size, with a health check after each batch
// (agent online, units active, CPU below a limit). When the failures exceed
// strategy.max_failures the rollout stops with status paused_on_failure and
// can be resumed (optionally retrying the failed steps) or aborted.
//
// # Persistence and restart
//
// The plan (one workflow_steps row per server, with its batch) is stored with
// the workflow in one transaction together with the audit entry and the runner
// job ("rollout.run", panel/internal/jobs). The runner derives its position
// from the step states only, so it can be re-run at any time: after a panel
// restart the job engine requeues the runner (lease policy requeue) and it
// continues with the first batch that still has open steps. A step that was
// running during a crash is executed again if its action is idempotent
// (restart_unit, reconcile); delegated actions (install_updates, reboot) run
// as child jobs whose id is stored on the step, so the runner waits for the
// same job again; anything else is marked failed ("outcome unknown").
// Manager.Run additionally re-enqueues runners of active workflows that lost
// theirs (job row missing, or a runner that ended without finishing the
// workflow). A runner job that ended failed (attempts exhausted, permanent
// error) fails the workflow (audit rollout.fail); a canceled runner job
// aborts it (audit rollout.abort). Runner jobs cannot be canceled through
// the job API (UpdateService.CancelJob): AbortRollout is the way to stop a
// rollout.
//
// # Stored definition
//
// Target, action, strategy and plan are stored as JSON. A row that does not
// decode (corrupt, or written by an incompatible version) is never executed:
// Get returns ErrInvalidDefinition and the runner fails the workflow with
// "stored rollout definition is invalid".
//
// # Maintenance
//
// Servers in maintenance are skipped (planned as skipped steps, and checked
// again right before their step starts) unless the rollout explicitly
// includes them (include_maintenance).
//
// # Watching
//
// Every change increments workflows.rev and wakes in-process watchers;
// Watch also polls, so changes made by other instances are delivered.
package rollout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

const (
	auditWriteTimeout = 5 * time.Second
	cancelJobsTimeout = 10 * time.Second
)

// KindRun is the job kind of the rollout runner.
const KindRun = "rollout.run"

// JobQueue is the subset of *jobs.Engine used by the manager.
type JobQueue interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
	Get(ctx context.Context, id uuid.UUID) (jobs.Record, error)
	Cancel(ctx context.Context, id uuid.UUID, by string) (jobs.Record, error)
}

var _ JobQueue = (*jobs.Engine)(nil)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Deps are the dependencies of the manager.
type Deps struct {
	Pool     *pgxpool.Pool
	Jobs     JobQueue
	Executor Executor
	Health   HealthProber
	Audit    Auditor
	Log      *slog.Logger
	// Metrics records zenitdeck_rollouts_finished_total (nil: not exported).
	Metrics *telemetry.Metrics
}

// Manager plans, starts, controls and executes rollouts.
type Manager struct {
	Deps
	cfg Config
	q   *sqlc.Queries
	hub *hub
	now func() time.Time
}

// New creates the manager.
func New(d Deps, cfg Config) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Pool == nil || d.Jobs == nil || d.Executor == nil || d.Health == nil || d.Audit == nil || d.Log == nil {
		return nil, errors.New("rollout: missing dependency")
	}
	d.Log = d.Log.With("component", "rollout")
	d.Metrics = telemetry.Discard(d.Metrics)
	return &Manager{Deps: d, cfg: cfg, q: sqlc.New(d.Pool), hub: newHub(), now: time.Now}, nil
}

// Config returns the configuration.
func (m *Manager) Config() Config { return m.cfg }

// Errors (besides ErrNotFound / ErrInvalid from planning).
var (
	// ErrConflict: another active rollout targets one of the servers, or the
	// state transition is not allowed in the current status.
	ErrConflict = errors.New("conflict")
	// ErrInvalidDefinition: the stored target, action, strategy, plan or a
	// step action of a workflow does not decode. Such a workflow is never
	// executed.
	ErrInvalidDefinition = errors.New("stored rollout definition is invalid")
)

// Actor is who performs an action (for the audit log and created_by).
type Actor struct {
	UserID uuid.UUID
	Name   string
	IP     string
}

func (a Actor) entry(action string, id uuid.UUID) audit.Entry {
	e := audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil},
		Actor:       textutil.Clean(a.Name, audit.MaxFieldLen),
		IP:          textutil.Clean(a.IP, audit.MaxFieldLen),
		Action:      textutil.Clean(action, audit.MaxFieldLen),
		TargetKind:  "workflow",
		Details:     map[string]any{},
		Result:      audit.ResultOK,
	}
	if id != uuid.Nil {
		e.TargetID = id.String()
	}
	return e
}

func sanitizeAuditEntry(e audit.Entry) audit.Entry {
	e.Actor = textutil.Clean(e.Actor, audit.MaxFieldLen)
	e.IP = textutil.Clean(e.IP, audit.MaxFieldLen)
	e.Action = textutil.Clean(e.Action, audit.MaxFieldLen)
	e.TargetKind = textutil.Clean(e.TargetKind, audit.MaxFieldLen)
	e.TargetID = textutil.Clean(e.TargetID, audit.MaxFieldLen)
	e.Error = textutil.Clean(e.Error, 500)
	e.Details = textutil.CleanMap(e.Details, audit.MaxDetailValueLen)
	return e
}

// StartRequest describes a rollout to start.
type StartRequest struct {
	// Kind: KindRollout (default) or KindReconcile.
	Kind               string
	Name               string
	Target             Target
	Action             Action
	Strategy           Strategy
	IncludeMaintenance bool
	// OnlyDrifted (reconcile): only servers whose last drift report is not
	// clean for one of the items.
	OnlyDrifted bool
	// DryRun returns the plan without storing anything.
	DryRun bool
}

func cleanName(s string, n int) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return "", invalidf("name contains control characters")
	}
	if len([]rune(s)) > n {
		return "", invalidf("name longer than %d characters", n)
	}
	return s, nil
}

func (m *Manager) writeAuditDetached(ctx context.Context, e audit.Entry, logMsg string) error {
	e = sanitizeAuditEntry(e)
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	if aerr := m.Audit.Write(actx, e); aerr != nil {
		m.Log.Error(logMsg, "action", e.Action, "target_id", e.TargetID, "actor", e.Actor, "result", e.Result, "err", aerr)
		return aerr
	}
	return nil
}

// auditFail writes the audit entry of a failed request (outside any
// transaction). Validation errors and conflicts are "denied".
func (m *Manager) auditFail(ctx context.Context, e audit.Entry, err error) {
	e.Result, e.Error = audit.ResultError, truncate(err.Error(), 500)
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
		e.Result = audit.ResultDenied
	}
	_ = m.writeAuditDetached(ctx, e, "audit failed request")
}

// Start validates and plans a rollout, stores it and enqueues its runner.
func (m *Manager) Start(ctx context.Context, a Actor, req StartRequest) (ro Rollout, err error) {
	if req.Kind == "" {
		req.Kind = KindRollout
	}
	a.Name = textutil.Clean(a.Name, audit.MaxFieldLen)
	e := a.entry("rollout.start", uuid.Nil)
	e.Details = map[string]any{"kind": req.Kind, "action": string(req.Action.Type), "include_maintenance": req.IncludeMaintenance}
	committed := false
	if !req.DryRun {
		defer func() {
			if r := recover(); r != nil {
				if !committed {
					m.auditFail(ctx, e, fmt.Errorf("panic: %s", textutil.Clean(fmt.Sprint(r), 500)))
				}
				panic(r)
			}
			if err != nil && !committed {
				m.auditFail(ctx, e, err)
			}
		}()
	}
	plan, req, err := m.plan(ctx, req)
	if err != nil {
		return Rollout{}, err
	}
	e.Details["name"] = req.Name
	e.Details["action_params"] = req.Action
	e.Details["target"] = req.Target
	e.Details["strategy"] = req.Strategy
	e.Details["servers"] = len(plan.Steps)
	e.Details["batches"] = plan.TotalBatches
	var runIDs []uuid.UUID
	for _, s := range plan.Steps {
		if !s.Skip {
			runIDs = append(runIDs, s.ServerID)
		}
	}
	if len(runIDs) == 0 {
		return Rollout{}, invalidf("no server to run on (all target servers are in maintenance)")
	}
	if req.DryRun {
		return m.planView(req, plan), nil
	}
	var id uuid.UUID
	err = pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		// Serialize overlapping rollout checks and creation atomically.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('zenitdeck.rollout.start'))`); err != nil {
			return err
		}
		q := m.q.WithTx(tx)
		active, err := q.ActiveWorkflowsForServers(ctx, runIDs)
		if err != nil {
			return err
		}
		if len(active) > 0 {
			return fmt.Errorf("%w: rollout %q (%s) is still active on some of these servers", ErrConflict, active[0].Name, active[0].ID)
		}
		id, err = uuid.NewV7()
		if err != nil {
			return err
		}
		e.TargetID = id.String()
		var clusterID uuid.NullUUID
		switch {
		case req.Target.ClusterID != nil:
			clusterID = uuid.NullUUID{UUID: *req.Target.ClusterID, Valid: true}
		case req.Action.Reconcile != nil:
			clusterID = uuid.NullUUID{UUID: req.Action.Reconcile.ClusterID, Valid: true}
		}
		if _, err := q.CreateWorkflow(ctx, sqlc.CreateWorkflowParams{
			ID: id, Kind: req.Kind, Name: req.Name, Target: mustJSON(req.Target), Action: mustJSON(req.Action),
			Plan: mustJSON(plan.Info), Strategy: mustJSON(req.Strategy), ClusterID: clusterID,
			IncludeMaintenance: req.IncludeMaintenance, TotalBatches: int32(plan.TotalBatches),
			CreatedBy: a.Name, CreatedByUserID: uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil}, ConfirmedBy: a.Name,
		}); err != nil {
			return err
		}
		for _, s := range plan.Steps {
			sid, err := uuid.NewV7()
			if err != nil {
				return err
			}
			st := StepPending
			if s.Skip {
				st = StepSkipped
			}
			if err := q.CreateWorkflowStep(ctx, sqlc.CreateWorkflowStepParams{
				ID: sid, WorkflowID: id, Idx: int32(s.Index), Batch: int32(s.Batch),
				TargetServerID: uuid.NullUUID{UUID: s.ServerID, Valid: true}, ServerName: textutil.Clean(s.ServerName, 256),
				Action: mustJSON(s.Action), Status: string(st), Message: textutil.Clean(s.Message, 1000),
			}); err != nil {
				return err
			}
		}
		jobID, err := m.enqueueRunner(ctx, tx, id, a)
		if err != nil {
			return err
		}
		e.Details["job_id"] = jobID.String()
		return m.Audit.WriteTx(ctx, tx, sanitizeAuditEntry(e))
	})
	if err != nil {
		return Rollout{}, err
	}
	committed = true
	m.hub.publish(id)
	return m.Get(ctx, id)
}

// enqueueRunner enqueues the runner job of a workflow in tx (reusing an
// active one) and records it on the workflow.
func (m *Manager) enqueueRunner(ctx context.Context, tx pgx.Tx, id uuid.UUID, a Actor) (uuid.UUID, error) {
	rec, err := m.Jobs.Enqueue(ctx, tx, KindRun, runPayload{WorkflowID: id}, jobs.EnqueueOptions{
		DedupeKey: "rollout:" + id.String(), MaxAttempts: m.cfg.RunnerMaxAttempts,
		CreatedBy: textutil.Clean(a.Name, audit.MaxFieldLen), CreatedByID: a.UserID, TargetKind: "workflow", TargetID: id.String(),
	})
	var dup *jobs.DuplicateError
	var jobID uuid.UUID
	switch {
	case errors.As(err, &dup):
		jobID = dup.ExistingID
	case err != nil:
		return uuid.Nil, err
	default:
		jobID = rec.ID
	}
	if err := m.q.WithTx(tx).SetWorkflowJob(ctx, sqlc.SetWorkflowJobParams{ID: id, JobID: uuid.NullUUID{UUID: jobID, Valid: true}}); err != nil {
		return uuid.Nil, err
	}
	return jobID, nil
}

// plan validates the request and computes the steps.
func (m *Manager) plan(ctx context.Context, req StartRequest) (Plan, StartRequest, error) {
	var err error
	if req.Kind != KindRollout && req.Kind != KindReconcile {
		return Plan{}, req, invalidf("unknown workflow kind")
	}
	if req.Name, err = cleanName(req.Name, m.cfg.MaxNameLength); err != nil {
		return Plan{}, req, err
	}
	if err := req.Target.Validate(m.cfg); err != nil {
		return Plan{}, req, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := req.Action.Validate(m.cfg); err != nil {
		return Plan{}, req, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if req.Strategy, err = req.Strategy.Normalize(m.cfg); err != nil {
		return Plan{}, req, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if req.Target.ClusterID != nil {
		roles := req.Target.Roles
		if req.Target.Roles, err = normalizeRoles(roles); err != nil {
			return Plan{}, req, err
		}
	}
	cands, err := resolveTarget(ctx, m.q, req.Target)
	if err != nil {
		return Plan{}, req, err
	}
	stepAction := func(Candidate) *Action { a := req.Action; return &a }
	if req.Action.Type == ActionReconcile {
		rc := req.Action.Reconcile
		if req.Target.ClusterID != nil && *req.Target.ClusterID != rc.ClusterID {
			return Plan{}, req, invalidf("the reconcile cluster must be the target cluster")
		}
		items, err := reconcileItems(ctx, m.q, rc.ClusterID, rc.ItemIDs)
		if err != nil {
			return Plan{}, req, err
		}
		members, err := m.q.ListClusterMembers(ctx, rc.ClusterID)
		if err != nil {
			return Plan{}, req, err
		}
		roles := make(map[uuid.UUID][]string, len(members))
		for _, mb := range members {
			roles[mb.ServerID] = mb.Roles
		}
		var inCluster []Candidate
		for _, c := range cands {
			r, ok := roles[c.ServerID]
			if !ok {
				if len(req.Target.ServerIDs) > 0 {
					return Plan{}, req, invalidf("server %s is not a member of the cluster", c.Name)
				}
				continue
			}
			c.Roles = r
			inCluster = append(inCluster, c)
		}
		cands = inCluster
		if req.OnlyDrifted {
			drifted, err := driftedServers(ctx, m.q, rc.ClusterID, items, cands)
			if err != nil {
				return Plan{}, req, err
			}
			cands = slices.DeleteFunc(cands, func(c Candidate) bool { return !drifted[c.ServerID] })
		}
		stepAction = func(c Candidate) *Action {
			var its []drift.Item
			for _, it := range items {
				if drift.Applies(it.Roles, c.Roles) {
					its = append(its, it)
				}
			}
			if len(its) == 0 {
				return nil
			}
			return &Action{Type: ActionReconcile, Reconcile: &Reconcile{ClusterID: rc.ClusterID, ItemIDs: rc.ItemIDs, Items: its}}
		}
	} else if req.OnlyDrifted {
		return Plan{}, req, invalidf("only_drifted is only valid for reconcile")
	}
	if len(cands) > m.cfg.MaxServers {
		return Plan{}, req, invalidf("the target has %d servers, at most %d are allowed", len(cands), m.cfg.MaxServers)
	}
	plan := BuildPlan(cands, req.Strategy, req.IncludeMaintenance, m.now(), stepAction)
	if len(plan.Steps) == 0 {
		return Plan{}, req, invalidf("the target selects no servers")
	}
	if req.Name == "" {
		req.Name = defaultName(req)
	}
	return plan, req, nil
}

func defaultName(req StartRequest) string {
	switch req.Action.Type {
	case ActionInstallUpdates:
		return "Install updates (" + req.Action.InstallUpdates.Mode + ")"
	case ActionRestartUnit:
		return "Restart " + req.Action.RestartUnit.Unit
	case ActionReconcile:
		return "Reconcile configuration"
	case ActionReboot:
		return "Reboot"
	}
	return "Rollout"
}

func (m *Manager) planView(req StartRequest, p Plan) Rollout {
	ro := Rollout{Kind: req.Kind, Name: req.Name, Status: StatusPending, Target: req.Target, Action: req.Action,
		Strategy: req.Strategy, Plan: p.Info, IncludeMaintenance: req.IncludeMaintenance, TotalBatches: p.TotalBatches,
		CreatedAt: m.now()}
	for _, s := range p.Steps {
		st := Step{Index: s.Index, Batch: s.Batch, ServerID: uuid.NullUUID{UUID: s.ServerID, Valid: true}, ServerName: s.ServerName,
			Action: s.Action, Status: StepPending, Message: s.Message}
		if s.Skip {
			st.Status = StepSkipped
		}
		ro.Steps = append(ro.Steps, st)
	}
	return ro
}

// Get returns a rollout with its steps.
func (m *Manager) Get(ctx context.Context, id uuid.UUID) (Rollout, error) {
	wf, err := m.q.GetWorkflow(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rollout{}, fmt.Errorf("%w: rollout", ErrNotFound)
	}
	if err != nil {
		return Rollout{}, err
	}
	steps, err := m.q.ListWorkflowSteps(ctx, id)
	if err != nil {
		return Rollout{}, err
	}
	ro, derr := fromRow(wf)
	errs := []error{derr}
	ro.Steps = make([]Step, 0, len(steps))
	for _, s := range steps {
		st, err := stepFromRow(s)
		errs = append(errs, err)
		ro.Steps = append(ro.Steps, st)
	}
	// On ErrInvalidDefinition the partially decoded rollout is returned as
	// well, so that it can still be shown and aborted.
	return ro, errors.Join(errs...)
}

// tolerateInvalid turns ErrInvalidDefinition into success for callers that
// only display a rollout.
func tolerateInvalid(ro Rollout, err error) (Rollout, error) {
	if errors.Is(err, ErrInvalidDefinition) {
		return ro, nil
	}
	return ro, err
}

// ListFilter filters List.
type ListFilter struct {
	ClusterID uuid.UUID
	Statuses  []Status
	BeforeID  uuid.UUID
	Limit     int
}

// List returns rollouts without steps, newest first.
func (m *Manager) List(ctx context.Context, f ListFilter) ([]Rollout, error) {
	p := sqlc.ListWorkflowsParams{Lim: int32(max(1, min(f.Limit, 1000)))}
	if f.ClusterID != uuid.Nil {
		p.ClusterID = uuid.NullUUID{UUID: f.ClusterID, Valid: true}
	}
	if f.BeforeID != uuid.Nil {
		p.BeforeID = uuid.NullUUID{UUID: f.BeforeID, Valid: true}
	}
	p.Statuses = []string{}
	for _, s := range f.Statuses {
		p.Statuses = append(p.Statuses, string(s))
	}
	rows, err := m.q.ListWorkflows(ctx, p)
	if err != nil {
		return nil, err
	}
	out := make([]Rollout, 0, len(rows))
	for _, r := range rows {
		ro, err := fromRow(r)
		if err != nil {
			// Listed anyway (so it can be found and aborted); never executed.
			m.Log.Error("rollout with invalid stored definition", "workflow_id", r.ID, "err", err)
			if ro.Error == "" {
				ro.Error = ErrInvalidDefinition.Error()
			}
		}
		out = append(out, ro)
	}
	return out, nil
}

// StepCounts returns the step counts per status of the listed rollouts.
func (m *Manager) StepCounts(ctx context.Context, id uuid.UUID) (map[StepStatus]int, error) {
	steps, err := m.q.ListWorkflowSteps(ctx, id)
	if err != nil {
		return nil, err
	}
	out := map[StepStatus]int{}
	for _, s := range steps {
		out[StepStatus(s.Status)]++
	}
	return out, nil
}

// transition changes the status (only from one of from) with an audit entry
// in the same transaction; extra runs in the transaction too.
func (m *Manager) transition(ctx context.Context, a Actor, action string, id uuid.UUID, to Status, from []Status,
	details map[string]any, extra func(tx pgx.Tx, wf sqlc.Workflow) error) (Rollout, error) {
	e := a.entry(action, id)
	for k, v := range details {
		e.Details[k] = v
	}
	err := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		q := m.q.WithTx(tx)
		cur, err := q.GetWorkflowForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: rollout", ErrNotFound)
		}
		if err != nil {
			return err
		}
		e.Details["from"] = cur.Status
		fs := make([]string, len(from))
		for i, s := range from {
			fs[i] = string(s)
		}
		wf, err := q.SetWorkflowStatus(ctx, sqlc.SetWorkflowStatusParams{ID: id, Status: string(to), FromStatuses: fs})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: the rollout is %s", ErrConflict, cur.Status)
		}
		if err != nil {
			return err
		}
		if extra != nil {
			if err := extra(tx, wf); err != nil {
				return err
			}
		}
		return m.Audit.WriteTx(ctx, tx, sanitizeAuditEntry(e))
	})
	if err != nil {
		m.auditFail(ctx, e, err)
		return Rollout{}, err
	}
	m.hub.publish(id)
	return tolerateInvalid(m.Get(ctx, id))
}

// Pause lets the running batch finish and starts no further batch.
func (m *Manager) Pause(ctx context.Context, a Actor, id uuid.UUID) (Rollout, error) {
	return m.transition(ctx, a, "rollout.pause", id, StatusPaused, []Status{StatusPending, StatusRunning}, nil, nil)
}

// Resume continues a paused rollout; retryFailed runs failed steps again.
// The failure counter starts again at zero.
func (m *Manager) Resume(ctx context.Context, a Actor, id uuid.UUID, retryFailed bool) (Rollout, error) {
	return m.transition(ctx, a, "rollout.resume", id, StatusRunning, []Status{StatusPaused, StatusPausedOnFailure},
		map[string]any{"retry_failed": retryFailed}, func(tx pgx.Tx, wf sqlc.Workflow) error {
			q := m.q.WithTx(tx)
			if retryFailed {
				if _, err := q.ResetFailedWorkflowSteps(ctx, id); err != nil {
					return err
				}
			}
			if err := q.ResetWorkflowFailures(ctx, id); err != nil {
				return err
			}
			_, err := m.enqueueRunner(ctx, tx, id, a)
			return err
		})
}

// Abort stops the rollout: open steps become aborted, the runner job and
// running child jobs are canceled (agent actions best effort).
func (m *Manager) Abort(ctx context.Context, a Actor, id uuid.UUID) (Rollout, error) {
	return m.abort(ctx, a, id, nil)
}

func (m *Manager) abort(ctx context.Context, a Actor, id uuid.UUID, details map[string]any) (Rollout, error) {
	var jobID uuid.NullUUID
	var children []uuid.UUID
	ro, err := m.transition(ctx, a, "rollout.abort", id, StatusAborted,
		[]Status{StatusPending, StatusRunning, StatusPaused, StatusPausedOnFailure}, details,
		func(tx pgx.Tx, wf sqlc.Workflow) error {
			q := m.q.WithTx(tx)
			jobID = wf.JobID
			steps, err := q.ListWorkflowSteps(ctx, id)
			if err != nil {
				return err
			}
			for _, s := range steps {
				if s.Status == string(StepRunning) && s.ChildJobID.Valid {
					children = append(children, s.ChildJobID.UUID)
				}
			}
			_, err = q.AbortOpenWorkflowSteps(ctx, sqlc.AbortOpenWorkflowStepsParams{WorkflowID: id, Message: truncate("aborted by "+textutil.Clean(a.Name, audit.MaxFieldLen), 500)})
			return err
		})
	if err != nil {
		return Rollout{}, err
	}
	m.Metrics.RolloutsFinished.WithLabelValues(telemetry.RolloutAborted).Inc()
	if jobID.Valid {
		children = append([]uuid.UUID{jobID.UUID}, children...)
	}
	m.cancelJobs(ctx, id, children, a.Name)
	return ro, nil
}

// ActiveCounts returns the number of non-final workflows per status (metric
// zenitdeck_rollouts_active).
func (m *Manager) ActiveCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := m.q.CountActiveWorkflowsByStatus(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Status] = r.Count
	}
	return out, nil
}

// cancelJobs cancels the runner and child jobs of a stopped workflow (best
// effort; jobs that already ended are ignored).
func (m *Manager) cancelJobs(ctx context.Context, id uuid.UUID, ids []uuid.UUID, by string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelJobsTimeout)
	defer cancel()
	by = textutil.Clean(by, audit.MaxFieldLen)
	for i, j := range ids {
		if cerr := cctx.Err(); cerr != nil {
			m.Log.Warn("cancel rollout jobs timed out", "workflow_id", id, "remaining", len(ids)-i, "err", cerr)
			return
		}
		if _, err := m.Jobs.Cancel(cctx, j, by); err != nil && !errors.Is(err, jobs.ErrNotCancelable) && !errors.Is(err, jobs.ErrNotFound) {
			m.Log.Warn("cancel rollout job", "workflow_id", id, "job_id", j, "err", err)
		}
	}
}

// failWorkflow ends an active workflow as failed with msg (open steps are
// aborted, running child jobs canceled) and writes the audit entry
// rollout.fail (actor system) in the same transaction. It reports false when
// the workflow was no longer active.
func (m *Manager) failWorkflow(ctx context.Context, id uuid.UUID, msg string, details map[string]any) (bool, error) {
	e := Actor{Name: "system"}.entry("rollout.fail", id)
	for k, v := range details {
		e.Details[k] = v
	}
	e.Result, e.Error = audit.ResultError, truncate(msg, 500)
	var children []uuid.UUID
	changed := false
	err := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		q := m.q.WithTx(tx)
		cur, err := q.GetWorkflowForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		e.Details["from"] = cur.Status
		if _, err := q.SetWorkflowStatus(ctx, sqlc.SetWorkflowStatusParams{ID: id, Status: string(StatusFailed), Error: truncate(msg, 1000),
			FromStatuses: []string{string(StatusPending), string(StatusRunning), string(StatusPaused), string(StatusPausedOnFailure)}}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // already final
			}
			return err
		}
		steps, err := q.ListWorkflowSteps(ctx, id)
		if err != nil {
			return err
		}
		for _, s := range steps {
			if s.Status == string(StepRunning) && s.ChildJobID.Valid {
				children = append(children, s.ChildJobID.UUID)
			}
		}
		if _, err := q.AbortOpenWorkflowSteps(ctx, sqlc.AbortOpenWorkflowStepsParams{WorkflowID: id, Message: "rollout failed: " + truncate(msg, 200)}); err != nil {
			return err
		}
		changed = true
		return m.Audit.WriteTx(ctx, tx, sanitizeAuditEntry(e))
	})
	if err != nil || !changed {
		return false, err
	}
	m.Metrics.RolloutsFinished.WithLabelValues(telemetry.RolloutFailed).Inc()
	m.hub.publish(id)
	m.cancelJobs(ctx, id, children, "system")
	return true, nil
}

// Watch sends the rollout now and after every change until it is final or
// ctx ends.
func (m *Manager) Watch(ctx context.Context, id uuid.UUID, send func(Rollout) error) error {
	ch, unsub := m.hub.subscribe(id)
	defer unsub()
	t := time.NewTicker(m.cfg.WatchPollInterval.Duration)
	defer t.Stop()
	last := int64(-1)
	for {
		ro, err := tolerateInvalid(m.Get(ctx, id))
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if ro.Rev != last {
			if err := send(ro); err != nil {
				return err
			}
			last = ro.Rev
		}
		if ro.Status.Final() {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ch:
		case <-t.C:
		}
	}
}

// Run re-enqueues runners of active workflows that have none (every
// RecoveryInterval) and deletes expired finished workflows (every
// CleanupInterval, when Retention is set) until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.cfg.RecoveryInterval.Duration)
	defer t.Stop()
	var cleanup <-chan time.Time
	if m.cfg.Retention.Duration > 0 {
		ct := time.NewTicker(m.cfg.CleanupInterval.Duration)
		defer ct.Stop()
		cleanup = ct.C
		m.runCleanup(ctx)
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if _, err := m.RecoverOrphans(ctx); err != nil && ctx.Err() == nil {
			m.Log.Warn("recover rollouts", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-cleanup:
			m.runCleanup(ctx)
		}
	}
}

func (m *Manager) runCleanup(ctx context.Context) {
	if _, err := m.CleanupFinished(ctx); err != nil && ctx.Err() == nil {
		m.Log.Error("rollout cleanup failed", "err", err)
	}
}

// CleanupFinished deletes finished workflows (and their steps) that ended
// more than rollout.retention ago, in batches of cleanup_batch_size. It
// writes one audit entry when something was deleted, so an idle cleanup
// does not flood the audit log. Retention zero keeps everything.
func (m *Manager) CleanupFinished(ctx context.Context) (int64, error) {
	retention := m.cfg.Retention.Duration
	if retention <= 0 {
		return 0, nil
	}
	cutoff := m.now().Add(-retention)
	batch := m.cfg.CleanupBatchSize
	var total int64
	var err error
	for ctx.Err() == nil {
		var n int64
		n, err = m.q.DeleteFinishedWorkflows(ctx, sqlc.DeleteFinishedWorkflowsParams{FinishedBefore: cutoff, MaxRows: int32(batch)})
		total += n
		if err != nil || n < int64(batch) {
			break
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if total > 0 {
		m.Log.Info("finished rollouts deleted (retention)", "count", total, "finished_before", cutoff)
		e := audit.Entry{
			Time: m.now(), Actor: "system", Action: "rollout.cleanup", TargetKind: "workflow",
			Details: map[string]any{"deleted": total, "finished_before": cutoff.UTC().Format(time.RFC3339), "retention": retention.String()},
			Result:  audit.ResultOK,
		}
		if aerr := m.writeAuditDetached(ctx, e, "audit rollout cleanup failed"); aerr != nil {
			err = errors.Join(err, fmt.Errorf("audit rollout cleanup: %w", aerr))
		}
	}
	return total, err
}

// RecoverOrphans checks the runner job of every pending/running workflow:
//
//   - job queued or running: nothing to do;
//   - job row missing, or succeeded although the workflow is still active
//     (e.g. a resume raced with the end of the previous runner): a new runner
//     is enqueued. Interruptions by shutdown or lease expiry never end a
//     runner job (it is released or requeued), so they need no recovery here;
//   - job failed (attempts exhausted, permanent error): the workflow fails
//     with the job error (audit rollout.fail, actor system) and is not
//     retried;
//   - job canceled: the workflow is aborted (audit rollout.abort, actor
//     system). A canceled rollout never runs again.
//
// It returns the number of re-enqueued runners.
func (m *Manager) RecoverOrphans(ctx context.Context) (int, error) {
	wfs, err := m.q.ListActiveWorkflows(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, wf := range wfs {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		if wf.JobID.Valid {
			rec, err := m.Jobs.Get(ctx, wf.JobID.UUID)
			switch {
			case errors.Is(err, jobs.ErrNotFound):
				// re-enqueue below
			case err != nil:
				return n, err
			case !jobs.State(rec.State).Final():
				continue
			case jobs.State(rec.State) == jobs.StateFailed:
				recErr := textutil.Clean(rec.Error, 900)
				msg := "rollout runner failed: " + recErr
				if recErr == "" {
					msg = "rollout runner failed"
				}
				if _, err := m.failWorkflow(ctx, wf.ID, msg, map[string]any{"job_id": rec.ID.String(), "attempts": rec.Attempts}); err != nil {
					return n, err
				}
				m.Log.Error("rollout failed: runner job failed", "workflow_id", wf.ID, "job_id", rec.ID, "err", recErr)
				continue
			case jobs.State(rec.State) == jobs.StateCanceled:
				by := rec.CanceledBy
				if by == "" {
					by = "unknown"
				}
				_, err := m.abort(ctx, Actor{Name: "system"}, wf.ID, map[string]any{
					"reason": "runner job canceled", "job_id": rec.ID.String(), "canceled_by": by})
				if err != nil && !errors.Is(err, ErrConflict) && !errors.Is(err, ErrNotFound) {
					return n, err
				}
				m.Log.Warn("rollout aborted: runner job was canceled", "workflow_id", wf.ID, "job_id", rec.ID, "canceled_by", by)
				continue
			}
		}
		err := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
			_, err := m.enqueueRunner(ctx, tx, wf.ID, Actor{Name: "system"})
			return err
		})
		if err != nil {
			return n, err
		}
		m.Log.Info("rollout runner re-enqueued", "workflow_id", wf.ID)
		n++
	}
	return n, nil
}

// ---------------------------------------------------------------------------

// fromRow converts a workflow row. Every field that does not decode is
// reported (wrapping ErrInvalidDefinition); the returned rollout is then
// only partially filled and must not be executed.
func fromRow(w sqlc.Workflow) (Rollout, error) {
	ro := Rollout{
		ID: w.ID, Kind: w.Kind, Name: w.Name, Status: Status(w.Status), ClusterID: w.ClusterID,
		IncludeMaintenance: w.IncludeMaintenance, CurrentBatch: int(w.CurrentBatch), TotalBatches: int(w.TotalBatches),
		Failures: int(w.Failures), JobID: w.JobID, Error: w.Error, CreatedBy: w.CreatedBy, CreatedAt: w.CreatedAt,
		StartedAt: w.StartedAt, FinishedAt: w.FinishedAt, Rev: w.Rev,
	}
	err := errors.Join(
		decodeField("target", w.Target, &ro.Target),
		decodeField("action", w.Action, &ro.Action),
		decodeField("strategy", w.Strategy, &ro.Strategy),
		decodeField("plan", w.Plan, &ro.Plan),
	)
	if err != nil {
		return ro, fmt.Errorf("rollout %s: %w", w.ID, err)
	}
	return ro, nil
}

// stepFromRow converts a step row; decode failures wrap ErrInvalidDefinition.
func stepFromRow(s sqlc.WorkflowStep) (Step, error) {
	st := Step{
		ID: s.ID, Index: int(s.Idx), Batch: int(s.Batch), ServerID: s.TargetServerID, ServerName: s.ServerName,
		Status: StepStatus(s.Status), Message: s.Message, Error: s.Error, ChildJobID: s.ChildJobID,
		Result: s.Result, StartedAt: s.StartedAt, FinishedAt: s.FinishedAt,
	}
	errs := []error{decodeField("step action", s.Action, &st.Action)}
	if len(s.Health) > 0 {
		var h HealthResult
		if err := decodeField("step health", s.Health, &h); err != nil {
			errs = append(errs, err)
		} else {
			st.Health = &h
		}
	}
	if err := errors.Join(errs...); err != nil {
		return st, fmt.Errorf("step %d: %w", s.Idx, err)
	}
	return st, nil
}

// decodeField decodes a stored JSON column strictly: unknown fields (an
// incompatible schema) are errors, too.
func decodeField(name string, raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalidDefinition, name, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: %s: trailing data", ErrInvalidDefinition, name)
	}
	return nil
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // plain structs only
	}
	return b
}
