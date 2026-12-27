package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

type runPayload struct {
	WorkflowID uuid.UUID `json:"workflow_id"`
}

// RunResult is the result of a runner job.
type RunResult struct {
	Status Status `json:"status"`
}

// output receives progress lines of the runner job (*jobs.Job).
type output interface {
	Progress(msg string, percent int)
	Log(msg string)
}

// Register registers the runner job kind. The runner is idempotent (it
// derives its position from the step states), so it is requeued after a
// crash; its lifetime is unbounded (lease renewal keeps it alive).
func (m *Manager) Register(e *jobs.Engine) error {
	return e.Register(KindRun, func(ctx context.Context, j *jobs.Job) (any, error) {
		var p runPayload
		if err := j.Decode(&p); err != nil {
			return nil, err
		}
		return m.run(ctx, j.ID, p.WorkflowID, j)
	}, jobs.KindOptions{MaxAttempts: m.cfg.RunnerMaxAttempts, OnLeaseExpiry: jobs.LeaseRequeue})
}

func normalizeRoles(r []string) ([]string, error) {
	out, err := clustertypes.NormalizeRoles(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return out, nil
}

// run executes the workflow batch by batch.
func (m *Manager) run(ctx context.Context, jobID, id uuid.UUID, out output) (any, error) {
	log := m.Log.With("workflow_id", id, "job_id", jobID)
	wf, err := m.q.GetWorkflow(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunResult{}, nil // deleted
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctxErr(ctx)
		}
		return nil, jobs.Retryable(err)
	}
	if st := Status(wf.Status); st != StatusPending && st != StatusRunning {
		return RunResult{Status: st}, nil
	}
	if !wf.JobID.Valid || wf.JobID.UUID != jobID {
		if err := m.q.SetWorkflowJob(ctx, sqlc.SetWorkflowJobParams{ID: id, JobID: uuid.NullUUID{UUID: jobID, Valid: true}}); err != nil {
			if ctx.Err() != nil {
				return nil, ctxErr(ctx)
			}
			return nil, jobs.Retryable(err)
		}
	}
	if _, err := m.q.SetWorkflowStatus(ctx, sqlc.SetWorkflowStatusParams{ID: id, Status: string(StatusRunning),
		FromStatuses: []string{string(StatusPending), string(StatusRunning)}}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RunResult{}, nil // paused or aborted meanwhile
		}
		if ctx.Err() != nil {
			return nil, ctxErr(ctx)
		}
		return nil, jobs.Retryable(err)
	}
	m.hub.publish(id)

	ranBatch := false
	for {
		if ctx.Err() != nil {
			return nil, ctxErr(ctx)
		}
		ro, err := m.Get(ctx, id)
		if err == nil {
			err = checkStored(ro)
		}
		if errors.Is(err, ErrInvalidDefinition) {
			return m.failInvalid(ctx, id, err, out)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctxErr(ctx)
			}
			return nil, jobs.Retryable(err)
		}
		if ro.Status != StatusRunning {
			return RunResult{Status: ro.Status}, nil
		}
		batch, ok := nextBatch(ro)
		if !ok {
			return m.complete(ctx, ro, out)
		}
		if ranBatch && ro.Strategy.PauseBetweenSeconds > 0 {
			out.Progress(fmt.Sprintf("pausing %ds before batch %d", ro.Strategy.PauseBetweenSeconds, batch+1), percent(ro))
			if !sleep(ctx, time.Duration(ro.Strategy.PauseBetweenSeconds)*time.Second) {
				return nil, ctxErr(ctx)
			}
			if ro, err = m.Get(ctx, id); errors.Is(err, ErrInvalidDefinition) {
				return m.failInvalid(ctx, id, err, out)
			} else if err != nil {
				if ctx.Err() != nil {
					return nil, ctxErr(ctx)
				}
				return nil, jobs.Retryable(err)
			}
			if ro.Status != StatusRunning {
				return RunResult{Status: ro.Status}, nil
			}
		}
		if err := m.q.SetWorkflowProgress(ctx, sqlc.SetWorkflowProgressParams{ID: id, CurrentBatch: int32(batch), Failures: int32(ro.Failures)}); err != nil {
			if ctx.Err() != nil {
				return nil, ctxErr(ctx)
			}
			return nil, jobs.Retryable(err)
		}
		m.hub.publish(id)
		out.Progress(fmt.Sprintf("batch %d of %d", batch+1, ro.TotalBatches), percent(ro))
		failed, err := m.runBatch(ctx, ro, batch, jobID, out)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctxErr(ctx)
			}
			return nil, jobs.Retryable(err)
		}
		ranBatch = true
		failures := ro.Failures + failed
		if err := m.q.SetWorkflowProgress(ctx, sqlc.SetWorkflowProgressParams{ID: id, CurrentBatch: int32(batch), Failures: int32(failures)}); err != nil {
			if ctx.Err() != nil {
				return nil, ctxErr(ctx)
			}
			return nil, jobs.Retryable(err)
		}
		m.hub.publish(id)
		if failed > 0 {
			out.Log(fmt.Sprintf("batch %d: %d failures (total %d, max %d)", batch+1, failed, failures, ro.Strategy.MaxFailures))
		}
		if failures > ro.Strategy.MaxFailures {
			msg := fmt.Sprintf("%d failures exceed max_failures %d", failures, ro.Strategy.MaxFailures)
			changed, err := m.pauseOnFailure(ctx, ro, msg)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctxErr(ctx)
				}
				return nil, jobs.Retryable(err)
			}
			if !changed {
				return RunResult{}, nil // paused or aborted meanwhile
			}
			m.hub.publish(id)
			log.Warn("rollout paused on failure", "failures", failures)
			out.Progress("paused: "+msg, percent(ro))
			return RunResult{Status: StatusPausedOnFailure}, nil
		}
	}
}

func (m *Manager) pauseOnFailure(ctx context.Context, ro Rollout, msg string) (bool, error) {
	changed := false
	err := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		q := m.q.WithTx(tx)
		if _, err := q.SetWorkflowStatus(ctx, sqlc.SetWorkflowStatusParams{ID: ro.ID, Status: string(StatusPausedOnFailure),
			Error: truncate(msg, 1000), FromStatuses: []string{string(StatusRunning)}}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		changed = true
		return m.Audit.WriteTx(ctx, tx, m.systemEntry("rollout.paused_on_failure", ro, errors.New(msg)))
	})
	return changed, err
}

// checkStored rejects definitions that decode but cannot be executed: a
// workflow or an open step without action type (e.g. "{}" written by an
// incompatible version).
func checkStored(ro Rollout) error {
	if ro.Action.Type == "" {
		return fmt.Errorf("%w: action without type", ErrInvalidDefinition)
	}
	for _, s := range ro.Steps {
		if s.Status.Open() && s.Action.Type == "" {
			return fmt.Errorf("%w: step %d: action without type", ErrInvalidDefinition, s.Index)
		}
	}
	return nil
}

// failInvalid fails a workflow whose stored definition is invalid; no step
// is executed.
func (m *Manager) failInvalid(ctx context.Context, id uuid.UUID, cause error, out output) (any, error) {
	m.Log.Error("rollout not executed: stored definition is invalid", "workflow_id", id, "err", cause)
	if _, err := m.failWorkflow(ctx, id, ErrInvalidDefinition.Error(), map[string]any{"cause": truncate(cause.Error(), 500)}); err != nil {
		if ctx.Err() != nil {
			return nil, ctxErr(ctx)
		}
		return nil, jobs.Retryable(err)
	}
	out.Progress("failed: "+ErrInvalidDefinition.Error(), -1)
	return RunResult{Status: StatusFailed}, nil
}

func ctxErr(ctx context.Context) error {
	if c := context.Cause(ctx); c != nil {
		return c
	}
	return ctx.Err()
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func percent(ro Rollout) int {
	if len(ro.Steps) == 0 {
		return -1
	}
	done := 0
	for _, s := range ro.Steps {
		if !s.Status.Open() {
			done++
		}
	}
	return done * 100 / len(ro.Steps)
}

// nextBatch returns the first batch with open steps, or with succeeded steps
// whose health check did not run yet (crash between step and check).
func nextBatch(ro Rollout) (int, bool) {
	best, found := 0, false
	hc := !ro.Strategy.HealthCheck.Empty()
	for _, s := range ro.Steps {
		open := s.Status.Open() || (hc && s.Status == StepSucceeded && s.Health == nil)
		if open && (!found || s.Batch < best) {
			best, found = s.Batch, true
		}
	}
	return best, found
}

// runBatch executes the open steps of a batch in parallel and runs the
// health check. It returns the number of new failures.
func (m *Manager) runBatch(ctx context.Context, ro Rollout, batch int, jobID uuid.UUID, out output) (int, error) {
	var steps []Step
	for _, s := range ro.Steps {
		if s.Batch == batch {
			steps = append(steps, s)
		}
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failed   int
		firstErr error
	)
	for _, s := range steps {
		if !s.Status.Open() {
			continue
		}
		wg.Go(func() {
			st, err := m.runStep(ctx, ro, s, jobID, out)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if st == StepFailed {
				failed++
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return failed, firstErr
	}
	if ctx.Err() != nil {
		return failed, ctx.Err()
	}
	hc := ro.Strategy.HealthCheck
	if hc.Empty() {
		return failed, nil
	}
	// Health check of the servers whose step succeeded (re-read: the states
	// changed during the batch).
	cur, err := m.q.ListWorkflowSteps(ctx, ro.ID)
	if err != nil {
		return failed, err
	}
	var check []sqlc.WorkflowStep
	var ids []uuid.UUID
	for _, s := range cur {
		if int(s.Batch) == batch && s.Status == string(StepSucceeded) && len(s.Health) == 0 && s.TargetServerID.Valid {
			check = append(check, s)
			ids = append(ids, s.TargetServerID.UUID)
		}
	}
	if len(ids) == 0 {
		return failed, nil
	}
	out.Progress(fmt.Sprintf("health check of batch %d (%d servers)", batch+1, len(ids)), percent(ro))
	results := checkBatch(ctx, m.Health, hc, ids, m.cfg.HealthPollInterval.Duration, m.now)
	if ctx.Err() != nil {
		return failed, ctx.Err()
	}
	for _, s := range check {
		r := results[s.TargetServerID.UUID]
		if len(r.Reasons) > 0 {
			cleaned := make([]string, len(r.Reasons))
			for i, reason := range r.Reasons {
				cleaned[i] = textutil.Clean(reason, 500)
			}
			r.Reasons = cleaned
		}
		if r.Healthy {
			if err := m.q.SetWorkflowStepHealth(ctx, sqlc.SetWorkflowStepHealthParams{ID: s.ID, Health: mustJSON(r)}); err != nil {
				return failed, err
			}
			continue
		}
		msg := "health check failed: " + joinReasons(r.Reasons)
		n, err := m.q.FailWorkflowStepHealth(ctx, sqlc.FailWorkflowStepHealthParams{ID: s.ID, Error: msg, Health: mustJSON(r)})
		if err != nil {
			return failed, err
		}
		if n == 1 {
			failed++
			out.Log(fmt.Sprintf("%s: %s", textutil.Clean(s.ServerName, 256), msg))
		}
	}
	if err := m.q.BumpWorkflowRev(ctx, ro.ID); err != nil {
		return failed, err
	}
	m.hub.publish(ro.ID)
	return failed, nil
}

func joinReasons(r []string) string {
	if len(r) == 0 {
		return "unhealthy"
	}
	s := r[0]
	for _, x := range r[1:] {
		s += "; " + x
	}
	return truncate(s, 900)
}

// runStep executes one step and stores its final state. It returns the
// final state, or "" when the runner was interrupted (the step stays as it
// is and is picked up again by the next runner).
func (m *Manager) runStep(ctx context.Context, ro Rollout, s Step, jobID uuid.UUID, out output) (StepStatus, error) {
	// A step found "running" was interrupted by a panel restart.
	childID := uuid.NullUUID{}
	switch {
	case s.Status == StepRunning && s.Action.delegated() && s.ChildJobID.Valid:
		childID = s.ChildJobID // resume waiting for the same child job
	case s.Status == StepRunning && s.Action.delegated():
		// The child job is enqueued and recorded atomically: none was started.
	case s.Status == StepRunning && !s.Action.idempotent():
		return m.finishStep(ctx, ro.ID, s, StepFailed, nil, "outcome unknown: the panel stopped while the step was running", "")
	}
	if !s.ServerID.Valid {
		return m.skipStep(ctx, ro.ID, s, "server was deleted")
	}
	if !ro.IncludeMaintenance && !childID.Valid {
		rows, err := m.q.GetServersByIDs(ctx, []uuid.UUID{s.ServerID.UUID})
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return m.skipStep(ctx, ro.ID, s, "server was deleted")
		}
		if u := rows[0].MaintenanceUntil; u != nil && u.After(m.now()) {
			return m.skipStep(ctx, ro.ID, s, "in maintenance until "+u.UTC().Format(time.RFC3339))
		}
	}
	if _, err := m.q.StartWorkflowStep(ctx, sqlc.StartWorkflowStepParams{ID: s.ID, Message: "running"}); err != nil {
		return "", err
	}
	if err := m.q.BumpWorkflowRev(ctx, ro.ID); err != nil {
		return "", err
	}
	m.hub.publish(ro.ID)

	sctx, cancel := context.WithTimeoutCause(ctx, m.cfg.StepTimeout.Duration, ErrStepTimeout)
	defer cancel()
	res, err := m.Executor.Execute(sctx, StepRun{
		WorkflowID: ro.ID, StepID: s.ID, ServerID: s.ServerID.UUID, ServerName: s.ServerName, Action: s.Action,
		RequestedBy: ro.CreatedBy, ChildJobID: childID,
		EnqueueChild: func(ctx context.Context, kind string, payload any) (uuid.UUID, error) {
			return m.enqueueChild(ctx, ro, s, jobID, kind, payload)
		},
		Log: out.Log,
	})
	if ctx.Err() != nil {
		return "", nil // interrupted (shutdown, abort): leave the step as it is
	}
	if err != nil {
		msg := truncate(err.Error(), 1000)
		out.Log(fmt.Sprintf("%s: %s", textutil.Clean(s.ServerName, 256), msg))
		return m.finishStep(ctx, ro.ID, s, StepFailed, res, msg, "failed")
	}
	return m.finishStep(ctx, ro.ID, s, StepSucceeded, res, "", "done")
}

func (m *Manager) enqueueChild(ctx context.Context, ro Rollout, s Step, jobID uuid.UUID, kind string, payload any) (uuid.UUID, error) {
	var id uuid.UUID
	err := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		rec, err := m.Jobs.Enqueue(ctx, tx, kind, payload, jobs.EnqueueOptions{
			ParentID: jobID, CreatedBy: textutil.Clean(ro.CreatedBy, audit.MaxFieldLen), TargetKind: "server", TargetID: s.ServerID.UUID.String(),
		})
		if err != nil {
			return err
		}
		id = rec.ID
		q := m.q.WithTx(tx)
		if err := q.SetWorkflowStepChildJob(ctx, sqlc.SetWorkflowStepChildJobParams{ID: s.ID, ChildJobID: uuid.NullUUID{UUID: id, Valid: true}}); err != nil {
			return err
		}
		return q.BumpWorkflowRev(ctx, ro.ID)
	})
	if err == nil {
		m.hub.publish(ro.ID)
	}
	return id, err
}

func (m *Manager) finishStep(ctx context.Context, wfID uuid.UUID, s Step, st StepStatus, res json.RawMessage, errMsg, msg string) (StepStatus, error) {
	if len(res) == 0 || !json.Valid(res) {
		res = nil
	}
	// FinishWorkflowStep only updates running steps (aborted stays aborted).
	n, err := m.q.FinishWorkflowStep(ctx, sqlc.FinishWorkflowStepParams{
		ID: s.ID, Status: string(st), Error: textutil.Clean(errMsg, 1000), Result: res, Message: textutil.Clean(msg, 1000),
	})
	if err != nil {
		return "", err
	}
	if err := m.q.BumpWorkflowRev(ctx, wfID); err != nil {
		return "", err
	}
	m.hub.publish(wfID)
	if n == 0 {
		return StepAborted, nil
	}
	return st, nil
}

func (m *Manager) skipStep(ctx context.Context, wfID uuid.UUID, s Step, msg string) (StepStatus, error) {
	if _, err := m.q.SkipWorkflowStep(ctx, sqlc.SkipWorkflowStepParams{ID: s.ID, Message: textutil.Clean(msg, 1000)}); err != nil {
		return "", err
	}
	if err := m.q.BumpWorkflowRev(ctx, wfID); err != nil {
		return "", err
	}
	m.hub.publish(wfID)
	return StepSkipped, nil
}

// complete finishes a workflow without open steps.
func (m *Manager) complete(ctx context.Context, ro Rollout, out output) (any, error) {
	c := ro.Counts()
	st, msg := StatusSucceeded, ""
	if c[StepFailed] > 0 {
		st, msg = StatusFailed, fmt.Sprintf("%d of %d steps failed", c[StepFailed], len(ro.Steps))
	}
	var aerr error
	if msg != "" {
		aerr = errors.New(msg)
	}
	changed := false
	err := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		if _, err := m.q.WithTx(tx).SetWorkflowStatus(ctx, sqlc.SetWorkflowStatusParams{ID: ro.ID, Status: string(st), Error: truncate(msg, 1000),
			FromStatuses: []string{string(StatusRunning), string(StatusPaused)}}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		changed = true
		return m.Audit.WriteTx(ctx, tx, m.systemEntry("rollout.finish", ro, aerr))
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctxErr(ctx)
		}
		return nil, jobs.Retryable(err)
	}
	if !changed {
		return RunResult{Status: ro.Status}, nil
	}
	m.Metrics.RolloutsFinished.WithLabelValues(string(st)).Inc()
	m.hub.publish(ro.ID)
	out.Progress(fmt.Sprintf("%s: %d succeeded, %d failed, %d skipped", st, c[StepSucceeded], c[StepFailed], c[StepSkipped]), 100)
	return RunResult{Status: st}, nil
}

func (m *Manager) systemEntry(action string, ro Rollout, err error) audit.Entry {
	e := audit.Entry{
		Actor: "system", Action: action, TargetKind: "workflow", TargetID: ro.ID.String(),
		Details: map[string]any{"name": ro.Name, "kind": ro.Kind, "requested_by": ro.CreatedBy},
		Result:  audit.ResultOK,
	}
	if err != nil {
		e.Result, e.Error = audit.ResultError, truncate(err.Error(), 500)
	}
	return sanitizeAuditEntry(e)
}
