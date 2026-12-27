package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ErrStepTimeout is the cancel cause of a step that ran longer than
// rollout.step_timeout.
var ErrStepTimeout = errors.New("step timed out")

// StepRun is the input of Executor.Execute.
type StepRun struct {
	WorkflowID  uuid.UUID
	StepID      uuid.UUID
	ServerID    uuid.UUID
	ServerName  string
	Action      Action
	RequestedBy string
	// ChildJobID is set when a delegated step is resumed after a restart:
	// the executor must wait for that job instead of starting a new one.
	ChildJobID uuid.NullUUID
	// EnqueueChild enqueues a child job of the runner job and records it on
	// the step in one transaction (so a restart can find it again).
	EnqueueChild func(ctx context.Context, kind string, payload any) (uuid.UUID, error)
	// Log adds a progress line to the runner job.
	Log func(msg string)
}

// AuditID is the audit reference sent with agent actions of a step.
func (r StepRun) AuditID() string { return "workflow:" + r.WorkflowID.String() }

// Executor executes one step on one server. It returns the step result (JSON,
// may be nil). A canceled ctx must be returned as error without side effects
// on the step's state (the runner decides).
type Executor interface {
	Execute(ctx context.Context, r StepRun) (json.RawMessage, error)
}

// JobReader reads and cancels jobs (*jobs.Engine).
type JobReader interface {
	Get(ctx context.Context, id uuid.UUID) (jobs.Record, error)
	Cancel(ctx context.Context, id uuid.UUID, by string) (jobs.Record, error)
}

// Reconciler applies configuration items (*drift.Checker).
type Reconciler interface {
	ReconcileItem(ctx context.Context, clusterID, serverID uuid.UUID, item drift.Item, requestedBy, auditID string) (drift.ReconcileResult, error)
}

var _ Reconciler = (*drift.Checker)(nil)

// DefaultExecutor executes the built in actions:
//
//   - restart_unit: ServiceAction control RESTART through the gateway;
//   - install_updates / reboot: delegated to the job kinds updates.install /
//     updates.reboot of panel/internal/updates (child jobs of the runner);
//   - reconcile: drift.Checker.ReconcileItem per item;
//   - playbook: delegated to the job kind playbook.server of
//     panel/internal/playbooks.
type DefaultExecutor struct {
	Agents AgentClient
	Jobs   JobReader
	Drift  Reconciler // nil: reconcile fails
	Cfg    Config
}

// Execute implements Executor.
func (x *DefaultExecutor) Execute(ctx context.Context, r StepRun) (json.RawMessage, error) {
	r.RequestedBy = textutil.Clean(r.RequestedBy, audit.MaxFieldLen)
	r.ServerName = textutil.Clean(r.ServerName, 256)
	switch r.Action.Type {
	case ActionRestartUnit:
		return x.restartUnit(ctx, r)
	case ActionInstallUpdates:
		iu := r.Action.InstallUpdates
		return x.delegate(ctx, r, updates.KindInstall, updates.InstallPayload{
			ServerID: r.ServerID, Mode: iu.Mode, Names: iu.Names, Autoremove: iu.Autoremove,
			RebootPolicy: iu.RebootPolicy, RequestedBy: r.RequestedBy,
		})
	case ActionReboot:
		return x.delegate(ctx, r, updates.KindReboot, updates.RebootPayload{
			ServerID: r.ServerID, DelaySeconds: r.Action.Reboot.DelaySeconds, RequestedBy: r.RequestedBy,
		})
	case ActionReconcile:
		return x.reconcile(ctx, r)
	case ActionPlaybook:
		if r.Action.Playbook == nil {
			return nil, errors.New("playbook parameters missing")
		}
		return x.delegate(ctx, r, KindPlaybookServer, PlaybookServerPayload{
			RunID: r.Action.Playbook.RunID, ServerID: r.ServerID, RequestedBy: r.RequestedBy,
		})
	}
	return nil, fmt.Errorf("unsupported action %q", r.Action.Type)
}

func (x *DefaultExecutor) restartUnit(ctx context.Context, r StepRun) (json.RawMessage, error) {
	if !x.Agents.IsConnected(r.ServerID) {
		return nil, errors.New("agent not connected")
	}
	unit := r.Action.RestartUnit.Unit
	actx, cancel := context.WithTimeout(ctx, x.Cfg.ActionTimeout.Duration)
	defer cancel()
	res, err := x.Agents.Execute(actx, gateway.Request{AgentID: r.ServerID, RequestedBy: r.RequestedBy, AuditID: r.AuditID(),
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{Op: &agentv1.ServiceAction_Control{
				Control: &agentv1.ControlUnit{Unit: unit, Op: agentv1.UnitOperation_UNIT_OPERATION_RESTART},
			}}}
		}})
	if err != nil {
		if errors.Is(err, gateway.ErrNotConnected) {
			return nil, errors.New("agent not connected")
		}
		return nil, err
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := truncate(res.GetError(), 500)
		if msg == "" {
			msg = "restart failed"
		}
		return nil, errors.New("agent: " + msg)
	}
	state := textutil.Clean(res.GetUnit().GetActiveState(), 128)
	out, _ := json.Marshal(map[string]string{"unit": unit, "active_state": state})
	if state == "failed" || state == "inactive" {
		return out, fmt.Errorf("unit %s is %s after restart", unit, state)
	}
	return out, nil
}

// delegate starts (or, after a restart, resumes waiting for) a child job and
// waits for its final state.
func (x *DefaultExecutor) delegate(ctx context.Context, r StepRun, kind string, payload any) (json.RawMessage, error) {
	logf := r.Log
	if logf == nil {
		logf = func(string) {}
	}
	id := r.ChildJobID.UUID
	if !r.ChildJobID.Valid {
		var err error
		if id, err = r.EnqueueChild(ctx, kind, payload); err != nil {
			return nil, fmt.Errorf("start %s: %w", kind, err)
		}
		logf(fmt.Sprintf("%s: started job %s", r.ServerName, id))
	} else {
		logf(fmt.Sprintf("%s: waiting for job %s", r.ServerName, id))
	}
	t := time.NewTicker(x.Cfg.ChildPollInterval.Duration)
	defer t.Stop()
	for {
		rec, err := x.Jobs.Get(ctx, id)
		switch {
		case errors.Is(err, jobs.ErrNotFound):
			return nil, fmt.Errorf("job %s disappeared", id)
		case err != nil && ctx.Err() == nil:
			// Transient database error: keep waiting.
		case err == nil:
			switch jobs.State(rec.State) {
			case jobs.StateSucceeded:
				return json.RawMessage(rec.Result), nil
			case jobs.StateFailed:
				msg := rec.Error
				if msg == "" {
					msg = "job failed"
				}
				return json.RawMessage(rec.Result), errors.New(truncate(msg, 1000))
			case jobs.StateCanceled:
				return nil, errors.New("job canceled")
			}
		}
		select {
		case <-ctx.Done():
			cause := context.Cause(ctx)
			if errors.Is(cause, jobs.ErrCanceled) || errors.Is(cause, ErrStepTimeout) || errors.Is(cause, context.DeadlineExceeded) {
				// The rollout was aborted or the step ran out of time: stop the
				// child too (best effort), so that it does not keep upgrading or
				// rebooting the server while the rollout moves on or retries.
				// On shutdown the child keeps running and is waited for again
				// after the restart.
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_, cerr := x.Jobs.Cancel(cctx, id, r.RequestedBy)
				cancel()
				if cerr != nil && !errors.Is(cerr, jobs.ErrNotCancelable) && !errors.Is(cerr, jobs.ErrNotFound) {
					logf(fmt.Sprintf("%s: cancel job %s failed: %s", r.ServerName, id, truncate(cerr.Error(), 200)))
					if errors.Is(cause, ErrStepTimeout) {
						return nil, fmt.Errorf("%w; cancel job %s failed: %s", ErrStepTimeout, id, truncate(cerr.Error(), 200))
					}
				}
				if errors.Is(cause, ErrStepTimeout) {
					logf(fmt.Sprintf("%s: step timed out, job %s canceled", r.ServerName, id))
					return nil, fmt.Errorf("%w; job %s canceled", ErrStepTimeout, id)
				}
			}
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

type reconcileResult struct {
	Items []drift.ReconcileResult `json:"items"`
}

func (x *DefaultExecutor) reconcile(ctx context.Context, r StepRun) (json.RawMessage, error) {
	if x.Drift == nil {
		return nil, errors.New("reconcile is not available")
	}
	logf := r.Log
	if logf == nil {
		logf = func(string) {}
	}
	rc := r.Action.Reconcile
	var (
		res  reconcileResult
		errs []string
	)
	for _, it := range rc.Items {
		ir, err := x.Drift.ReconcileItem(ctx, rc.ClusterID, r.ServerID, it, r.RequestedBy, r.AuditID())
		ir.Name = textutil.Clean(ir.Name, 256)
		ir.Summary = textutil.Clean(ir.Summary, 1000)
		ir.Error = textutil.Clean(ir.Error, 1000)
		res.Items = append(res.Items, ir)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch {
		case err != nil:
			errs = append(errs, fmt.Sprintf("%s: %s", textutil.Clean(it.Name, 256), err))
		case ir.Changed:
			logf(fmt.Sprintf("%s: %s reconciled (%s)", r.ServerName, textutil.Clean(it.Name, 256), truncate(ir.Summary, 500)))
		}
	}
	out, _ := json.Marshal(res)
	if len(errs) > 0 {
		return out, errors.New(truncate(strings.Join(errs, "; "), 1000))
	}
	return out, nil
}
