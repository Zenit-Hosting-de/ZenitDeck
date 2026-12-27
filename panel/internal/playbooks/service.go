package playbooks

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
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// ErrConflict means: duplicate name, built-in playbook changed, plan not runnable.
var ErrConflict = errors.New("conflict")

// Run states (playbook_runs.status).
const (
	RunPlanned   = "planned"
	RunRunning   = "running"
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
	RunAborted   = "aborted"
	RunExpired   = "expired"
)

// Actor is who performs an action.
type Actor = rollout.Actor

// RolloutRequest starts the rollout of a run (one step per server; the
// rollout action type "playbook" delegates to KindServer).
type RolloutRequest struct {
	RunID              uuid.UUID
	Name               string
	ServerIDs          []uuid.UUID
	Strategy           rollout.Strategy
	IncludeMaintenance bool
}

// Rollouts starts and reads rollouts (adapter around *rollout.Manager, see
// the wiring notes).
type Rollouts interface {
	StartPlaybook(ctx context.Context, a Actor, r RolloutRequest) (uuid.UUID, error)
	Get(ctx context.Context, id uuid.UUID) (rollout.Rollout, error)
}

// Deps are the dependencies of the service.
type Deps struct {
	Pool     *pgxpool.Pool
	Rollouts Rollouts
	// Firewall adds lockout warnings to plans (optional).
	Firewall FirewallAnalyzer
	Audit    Auditor
	Log      *slog.Logger
}

// Service manages playbooks, plans and runs.
type Service struct {
	Deps
	cfg      Config
	lim      Limits
	q        *sqlc.Queries
	builtins []Playbook
	now      func() time.Time
}

// New creates the service.
func New(d Deps, cfg Config) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Pool == nil || d.Rollouts == nil || d.Audit == nil {
		return nil, errors.New("playbooks: missing dependency")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	d.Log = d.Log.With("component", "playbooks")
	lim := cfg.Limits()
	b, err := Builtins(lim)
	if err != nil {
		return nil, err
	}
	return &Service{Deps: d, cfg: cfg, lim: lim, q: sqlc.New(d.Pool), builtins: b, now: time.Now}, nil
}

// Config returns the configuration.
func (s *Service) Config() Config { return s.cfg }

// Limits returns the definition limits.
func (s *Service) Limits() Limits { return s.lim }

func entry(a Actor, action, kind, id string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil},
		Actor:       textutil.Clean(a.Name, 256), IP: textutil.Clean(a.IP, 256), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}

// auditResult writes e with the result of err (outside a transaction) and
// returns any audit write error so callers can fail closed.
func (s *Service) auditResult(ctx context.Context, e audit.Entry, err error) error {
	if err != nil {
		e.Result, e.Error = audit.ResultError, truncate(err.Error(), 500)
		if errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) ||
			errors.Is(err, rollout.ErrInvalid) || errors.Is(err, rollout.ErrConflict) || errors.Is(err, rollout.ErrNotFound) {
			e.Result = audit.ResultDenied
		}
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if aerr := s.Audit.Write(actx, e); aerr != nil {
		s.Log.Error("audit", "action", e.Action, "target_id", e.TargetID, "err", aerr)
		return aerr
	}
	return nil
}

func fromRow(r sqlc.Playbook, lim Limits) (Playbook, error) {
	var d Definition
	if err := json.Unmarshal(r.Definition, &d); err != nil {
		return Playbook{}, fmt.Errorf("stored playbook %s: %w", r.ID, err)
	}
	return Playbook{ID: r.ID, Definition: d, Raw: r.Definition, CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, nil
}

// List returns the built-in and the user defined playbooks.
func (s *Service) List(ctx context.Context) ([]Playbook, error) {
	rows, err := s.q.ListPlaybooks(ctx)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(s.builtins)
	for _, r := range rows {
		p, err := fromRow(r, s.lim)
		if err != nil {
			s.Log.Warn("skip invalid playbook", "id", r.ID, "err", err)
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// Get returns a playbook.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Playbook, error) {
	for _, b := range s.builtins {
		if b.ID == id {
			return b, nil
		}
	}
	r, err := s.q.GetPlaybook(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Playbook{}, fmt.Errorf("%w: playbook", ErrNotFound)
	}
	if err != nil {
		return Playbook{}, err
	}
	return fromRow(r, s.lim)
}

func (s *Service) isBuiltinName(name string) bool {
	return slices.ContainsFunc(s.builtins, func(b Playbook) bool { return b.Definition.Name == name })
}

// canonical returns the compact JSON of a validated definition.
func canonical(d Definition) ([]byte, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func uniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// Create stores a new user defined playbook.
func (s *Service) Create(ctx context.Context, a Actor, raw []byte) (p Playbook, err error) {
	e := entry(a, "playbook.create", "playbook", "")
	audited, auditFailed := false, false
	defer func() {
		if audited || auditFailed {
			return
		}
		if aerr := s.auditResult(ctx, e, err); aerr != nil && err == nil {
			p, err = Playbook{}, aerr
		}
	}()
	d, err := Parse(raw, s.lim)
	if err != nil {
		return Playbook{}, err
	}
	e.Details["name"] = d.Name
	if s.isBuiltinName(d.Name) {
		return Playbook{}, fmt.Errorf("%w: %q is the name of a built-in playbook", ErrConflict, d.Name)
	}
	def, err := canonical(d)
	if err != nil {
		return Playbook{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Playbook{}, err
	}
	e.TargetID = id.String()
	e.Details["definition"] = string(def)
	actorName := textutil.Clean(a.Name, 256)
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		n, err := q.CountPlaybooks(ctx)
		if err != nil {
			return err
		}
		if int(n) >= s.cfg.MaxPlaybooks {
			return fmt.Errorf("%w: at most %d playbooks", ErrConflict, s.cfg.MaxPlaybooks)
		}
		r, err := q.CreatePlaybook(ctx, sqlc.CreatePlaybookParams{ID: id, Name: d.Name, Title: d.Title, Description: d.Description,
			Destructive: d.Destructive, Definition: def, CreatedBy: actorName})
		if uniqueViolation(err) {
			return fmt.Errorf("%w: a playbook named %q exists", ErrConflict, d.Name)
		}
		if err != nil {
			return err
		}
		p, err = fromRow(r, s.lim)
		if err != nil {
			return err
		}
		if aerr := s.Audit.WriteTx(ctx, tx, e); aerr != nil {
			auditFailed = true
			return aerr
		}
		return nil
	})
	if err != nil {
		return Playbook{}, err
	}
	audited = true
	return p, nil
}

// Update replaces the definition of a user defined playbook.
func (s *Service) Update(ctx context.Context, a Actor, id uuid.UUID, raw []byte) (p Playbook, err error) {
	e := entry(a, "playbook.update", "playbook", id.String())
	audited, auditFailed := false, false
	defer func() {
		if audited || auditFailed {
			return
		}
		if aerr := s.auditResult(ctx, e, err); aerr != nil && err == nil {
			p, err = Playbook{}, aerr
		}
	}()
	old, err := s.Get(ctx, id)
	if err != nil {
		return Playbook{}, err
	}
	if old.Builtin {
		return Playbook{}, fmt.Errorf("%w: built-in playbooks cannot be changed", ErrConflict)
	}
	d, err := Parse(raw, s.lim)
	if err != nil {
		return Playbook{}, err
	}
	if s.isBuiltinName(d.Name) {
		return Playbook{}, fmt.Errorf("%w: %q is the name of a built-in playbook", ErrConflict, d.Name)
	}
	def, err := canonical(d)
	if err != nil {
		return Playbook{}, err
	}
	e.Details["name"] = d.Name
	e.Details["definition"] = string(def)
	e.Details["previous_definition"] = string(old.Raw)
	actorName := textutil.Clean(a.Name, 256)
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		r, err := q.UpdatePlaybook(ctx, sqlc.UpdatePlaybookParams{ID: id, Name: d.Name, Title: d.Title, Description: d.Description,
			Destructive: d.Destructive, Definition: def, UpdatedBy: actorName})
		if uniqueViolation(err) {
			return fmt.Errorf("%w: a playbook named %q exists", ErrConflict, d.Name)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: playbook", ErrNotFound)
		}
		if err != nil {
			return err
		}
		p, err = fromRow(r, s.lim)
		if err != nil {
			return err
		}
		if aerr := s.Audit.WriteTx(ctx, tx, e); aerr != nil {
			auditFailed = true
			return aerr
		}
		return nil
	})
	if err != nil {
		return Playbook{}, err
	}
	audited = true
	return p, nil
}

// Delete deletes a user defined playbook (its run history stays).
func (s *Service) Delete(ctx context.Context, a Actor, id uuid.UUID) (err error) {
	e := entry(a, "playbook.delete", "playbook", id.String())
	audited, auditFailed := false, false
	defer func() {
		if audited || auditFailed {
			return
		}
		if aerr := s.auditResult(ctx, e, err); aerr != nil && err == nil {
			err = aerr
		}
	}()
	old, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if old.Builtin {
		return fmt.Errorf("%w: built-in playbooks cannot be deleted", ErrConflict)
	}
	e.Details["name"] = old.Definition.Name
	e.Details["definition"] = string(old.Raw)
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		n, err := s.q.WithTx(tx).DeletePlaybook(ctx, id)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: playbook", ErrNotFound)
		}
		if aerr := s.Audit.WriteTx(ctx, tx, e); aerr != nil {
			auditFailed = true
			return aerr
		}
		return nil
	})
	if err != nil {
		return err
	}
	audited = true
	return nil
}

// RunView is a decoded playbook run.
type RunView struct {
	Row    sqlc.PlaybookRun
	Target rollout.Target
	Plan   Plan
	// Steps is only set by GetRun.
	Steps []sqlc.PlaybookRunStep
}

func decodeRun(r sqlc.PlaybookRun) (RunView, error) {
	v := RunView{Row: r}
	if err := json.Unmarshal(r.Target, &v.Target); err != nil {
		return v, fmt.Errorf("stored run target: %w", err)
	}
	if err := json.Unmarshal(r.Plan, &v.Plan); err != nil {
		return v, fmt.Errorf("stored run plan: %w", err)
	}
	return v, nil
}

func (s *Service) planner() *Planner {
	return &Planner{Store: s.q, Firewall: s.Firewall, Limits: s.lim, MaxServers: s.cfg.MaxServers, Now: s.now}
}

// Plan renders and stores a plan.
func (s *Service) Plan(ctx context.Context, a Actor, playbookID uuid.UUID, paramsJSON []byte, t rollout.Target, includeMaintenance bool) (v RunView, err error) {
	e := entry(a, "playbook.plan", "playbook", playbookID.String())
	audited, auditFailed := false, false
	defer func() {
		if audited || auditFailed {
			return
		}
		if aerr := s.auditResult(ctx, e, err); aerr != nil && err == nil {
			v, err = RunView{}, aerr
		}
	}()
	if len(paramsJSON) > s.lim.MaxDefinitionBytes {
		return RunView{}, invalidf("params too large")
	}
	pb, err := s.Get(ctx, playbookID)
	if err != nil {
		return RunView{}, err
	}
	e.Details["name"] = pb.Definition.Name
	e.Details["target"] = t
	vals, plan, err := s.planner().Build(ctx, pb.Definition, paramsJSON, t, includeMaintenance)
	if err != nil {
		return RunView{}, err
	}
	params, err := json.Marshal(vals)
	if err != nil {
		return RunView{}, err
	}
	e.Details["params"] = string(params)
	id, err := uuid.NewV7()
	if err != nil {
		return RunView{}, err
	}
	e.Details["plan_id"] = id.String()
	e.Details["servers"] = len(plan.RunServers())
	actorName := textutil.Clean(a.Name, 256)
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		row, err := s.q.WithTx(tx).CreatePlaybookRun(ctx, sqlc.CreatePlaybookRunParams{
			ID: id, PlaybookID: pb.ID, PlaybookName: pb.Definition.Name, Builtin: pb.Builtin, Destructive: pb.Definition.Destructive,
			Definition: pb.Raw, Params: params, Target: mustJSON(t), IncludeMaintenance: includeMaintenance, Plan: mustJSON(plan),
			ServerCount: int32(len(plan.RunServers())), ExpiresAt: s.now().Add(s.cfg.PlanTTL.Duration),
			CreatedBy: actorName, CreatedByUserID: uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil},
		})
		if err != nil {
			return err
		}
		v, err = decodeRun(row)
		if err != nil {
			return err
		}
		if aerr := s.Audit.WriteTx(ctx, tx, e); aerr != nil {
			auditFailed = true
			return aerr
		}
		return nil
	})
	if err != nil {
		return RunView{}, err
	}
	audited = true
	return v, nil
}

// RunRequest starts a stored plan.
type RunRequest struct {
	PlanID      uuid.UUID
	Strategy    rollout.Strategy
	ConfirmName string
	// Authorize checks the actor against the requirement of the plan's
	// steps (RequirementFor) and returns an error wrapping ErrForbidden if
	// the actor may not run them. Required: a nil Authorize denies the run.
	Authorize func(Requirement) error
}

// Run starts a stored plan as rollout and returns the run (= plan) id and the
// rollout id.
func (s *Service) Run(ctx context.Context, a Actor, req RunRequest) (rolloutID uuid.UUID, err error) {
	e := entry(a, "playbook.run", "playbook_run", req.PlanID.String())
	e.Details["strategy"] = req.Strategy
	defer func() {
		if aerr := s.auditResult(ctx, e, err); aerr != nil && err == nil {
			rolloutID, err = uuid.Nil, aerr
		}
	}()
	row, err := s.q.GetPlaybookRun(ctx, req.PlanID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("%w: plan", ErrNotFound)
	}
	if err != nil {
		return uuid.Nil, err
	}
	e.Details["name"] = row.PlaybookName
	e.Details["params"] = string(row.Params)
	if row.Status != RunPlanned {
		return uuid.Nil, fmt.Errorf("%w: the plan was already %s", ErrConflict, row.Status)
	}
	if !row.ExpiresAt.After(s.now()) {
		return uuid.Nil, fmt.Errorf("%w: the plan expired, plan again", ErrConflict)
	}
	if row.Destructive && req.ConfirmName != row.PlaybookName {
		return uuid.Nil, invalidf("destructive playbook: confirm_name must be %q", row.PlaybookName)
	}
	v, err := decodeRun(row)
	if err != nil {
		return uuid.Nil, err
	}
	reqm := RequirementFor(v.Plan.kinds())
	if row.Destructive {
		reqm.FreshMFA = true
	}
	e.Details["min_role"] = reqm.MinRole.String()
	e.Details["fresh_mfa"] = reqm.FreshMFA
	e.Details["destructive"] = row.Destructive
	if req.Authorize == nil {
		return uuid.Nil, fmt.Errorf("%w: no authorization check", ErrForbidden)
	}
	if err := req.Authorize(reqm); err != nil {
		return uuid.Nil, err
	}
	servers := v.Plan.RunServers()
	if len(servers) == 0 {
		return uuid.Nil, invalidf("the plan has no server to run on")
	}
	ids := make([]uuid.UUID, 0, len(servers))
	for _, srv := range servers {
		ids = append(ids, srv.ServerID)
	}
	e.Details["servers"] = len(ids)
	// Steps first: the rollout runner may start as soon as the rollout exists.
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		n, err := q.StartPlaybookRun(ctx, row.ID)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: the plan is no longer runnable", ErrConflict)
		}
		for _, srv := range servers {
			for _, st := range srv.Steps {
				status, msg := StepPending, ""
				if st.Skipped {
					status = StepSkipped
				}
				if err := q.CreatePlaybookRunStep(ctx, sqlc.CreatePlaybookRunStepParams{
					RunID: row.ID, ServerID: srv.ServerID, ServerName: textutil.Clean(srv.ServerName, 0), Idx: int32(st.Index), StepID: st.StepID,
					Name: st.Name, Kind: string(st.Kind), Action: st.Action, ContinueOnError: st.ContinueOnError,
					Status: status, Error: msg,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	name := "Playbook: " + row.PlaybookName
	if pb, gerr := s.Get(ctx, row.PlaybookID); gerr == nil {
		name = "Playbook: " + pb.Definition.Title
	}
	if utf8.RuneCountInString(name) > 120 {
		name = string([]rune(name)[:120])
	}
	rolloutID, err = s.Rollouts.StartPlaybook(ctx, a, RolloutRequest{RunID: row.ID, Name: name, ServerIDs: ids,
		Strategy: req.Strategy, IncludeMaintenance: row.IncludeMaintenance})
	if err != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if rerr := pgx.BeginFunc(rctx, s.Pool, func(tx pgx.Tx) error {
			q := s.q.WithTx(tx)
			if err := q.DeletePlaybookRunSteps(rctx, row.ID); err != nil {
				return err
			}
			return q.RevertPlaybookRunStart(rctx, row.ID)
		}); rerr != nil {
			s.Log.Error("revert playbook run start", "run_id", row.ID, "err", rerr)
		}
		return uuid.Nil, err
	}
	e.Details["rollout_id"] = rolloutID.String()
	if err := s.q.SetPlaybookRunRollout(ctx, sqlc.SetPlaybookRunRolloutParams{ID: row.ID, RolloutID: uuid.NullUUID{UUID: rolloutID, Valid: true}}); err != nil {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		msg := truncate(fmt.Sprintf("failed to link rollout %s: %s", rolloutID, err), 1000)
		if _, ferr := s.q.FinishPlaybookRun(fctx, sqlc.FinishPlaybookRunParams{ID: row.ID, Status: RunFailed, Error: msg}); ferr != nil {
			s.Log.Error("mark playbook run failed", "run_id", row.ID, "rollout_id", rolloutID, "err", ferr)
		}
		return uuid.Nil, err
	}
	return rolloutID, nil
}

// ListRuns returns started runs, newest first.
func (s *Service) ListRuns(ctx context.Context, playbookID uuid.UUID, limit int) ([]RunView, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	rows, err := s.q.ListPlaybookRuns(ctx, sqlc.ListPlaybookRunsParams{
		PlaybookID: uuid.NullUUID{UUID: playbookID, Valid: playbookID != uuid.Nil}, Lim: int32(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]RunView, 0, len(rows))
	for _, r := range rows {
		r = s.sync(ctx, r)
		v, err := decodeRun(r)
		if err != nil {
			s.Log.Warn("skip invalid run", "id", r.ID, "err", err)
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// GetRun returns a run (or plan) with its steps.
func (s *Service) GetRun(ctx context.Context, id uuid.UUID) (RunView, error) {
	r, err := s.q.GetPlaybookRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunView{}, fmt.Errorf("%w: run", ErrNotFound)
	}
	if err != nil {
		return RunView{}, err
	}
	r = s.sync(ctx, r)
	v, err := decodeRun(r)
	if err != nil {
		return RunView{}, err
	}
	if v.Steps, err = s.q.ListPlaybookRunSteps(ctx, id); err != nil {
		return RunView{}, err
	}
	return v, nil
}

// RunStatusOf maps a final rollout status to a run status ("" = not final).
func RunStatusOf(st rollout.Status) string {
	switch st {
	case rollout.StatusSucceeded:
		return RunSucceeded
	case rollout.StatusFailed:
		return RunFailed
	case rollout.StatusAborted:
		return RunAborted
	}
	return ""
}

// sync copies the final state of the rollout of a running run.
func (s *Service) sync(ctx context.Context, r sqlc.PlaybookRun) sqlc.PlaybookRun {
	if r.Status == RunPlanned && !r.ExpiresAt.After(s.now()) {
		r.Status = RunExpired
		return r
	}
	if r.Status != RunRunning || !r.RolloutID.Valid {
		return r
	}
	ro, err := s.Rollouts.Get(ctx, r.RolloutID.UUID)
	if err != nil {
		if errors.Is(err, rollout.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
			st := RunFailed
			if _, ferr := s.q.FinishPlaybookRun(ctx, sqlc.FinishPlaybookRunParams{ID: r.ID, Status: st, Error: "rollout not found"}); ferr == nil {
				r.Status, r.Error = st, "rollout not found"
			}
		}
		return r
	}
	st := RunStatusOf(ro.Status)
	if st == "" {
		return r
	}
	if n, err := s.q.FinishPlaybookRun(ctx, sqlc.FinishPlaybookRunParams{ID: r.ID, Status: st, Error: truncate(ro.Error, 1000)}); err != nil {
		s.Log.Warn("finish playbook run", "id", r.ID, "err", err)
	} else if n > 0 {
		now := s.now()
		r.Status, r.Error, r.FinishedAt = st, ro.Error, &now
	}
	return r
}

// Maintain expires old plans, deletes expired ones after the retention and
// syncs the state of running runs.
func (s *Service) Maintain(ctx context.Context) error {
	if _, err := s.q.ExpirePlaybookPlans(ctx); err != nil {
		return err
	}
	if _, err := s.q.DeleteExpiredPlaybookPlans(ctx, s.now().Add(-s.cfg.PlanRetention.Duration)); err != nil {
		return err
	}
	rows, err := s.q.ListRunningPlaybookRuns(ctx, 500)
	if err != nil {
		return err
	}
	for _, r := range rows {
		s.sync(ctx, r)
	}
	return nil
}

// RunLoop runs Maintain every maintenance_interval until ctx is done.
func (s *Service) RunLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.MaintenanceInterval.Duration)
	defer t.Stop()
	for {
		if err := s.Maintain(ctx); err != nil && ctx.Err() == nil {
			s.Log.Warn("playbook maintenance", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ActionKindsOf returns the distinct action kinds of a definition.
func ActionKindsOf(d Definition) []string {
	var out []string
	for _, s := range d.Steps {
		if !slices.Contains(out, string(s.Kind)) {
			out = append(out, string(s.Kind))
		}
	}
	return out
}

// Pretty returns indented JSON of a definition (for editors).
func Pretty(raw []byte) string {
	var buf bytes.Buffer
	if json.Indent(&buf, raw, "", "  ") != nil {
		return string(raw)
	}
	return strings.TrimSpace(buf.String())
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
