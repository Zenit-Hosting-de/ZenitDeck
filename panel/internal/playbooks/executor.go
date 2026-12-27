package playbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// KindServer is the job kind that executes the steps of a run on one server.
// The rollout runner enqueues it as child job per server (rollout action type
// "playbook", see the wiring notes); it is not idempotent (LeaseFail).
const KindServer = rollout.KindPlaybookServer

// ServerPayload is the payload of a KindServer job.
type ServerPayload struct {
	RunID       uuid.UUID `json:"run_id"`
	ServerID    uuid.UUID `json:"server_id"`
	RequestedBy string    `json:"requested_by"`
}

// ServerResult is the job result of KindServer.
type ServerResult struct {
	Succeeded     int `json:"succeeded"`
	FailedIgnored int `json:"failed_ignored"`
	Skipped       int `json:"skipped"`
	Failed        int `json:"failed"`
}

// Step states (playbook_run_steps.status).
const (
	StepPending       = "pending"
	StepRunning       = "running"
	StepSucceeded     = "succeeded"
	StepFailed        = "failed"
	StepSkipped       = "skipped"
	StepFailedIgnored = "failed_ignored"
)

// ExecStore is the database access of the executor (*sqlc.Queries).
type ExecStore interface {
	ListPlaybookRunServerSteps(ctx context.Context, arg sqlc.ListPlaybookRunServerStepsParams) ([]sqlc.PlaybookRunStep, error)
	StartPlaybookRunStep(ctx context.Context, arg sqlc.StartPlaybookRunStepParams) (int64, error)
	FinishPlaybookRunStep(ctx context.Context, arg sqlc.FinishPlaybookRunStepParams) error
	ResetFailedPlaybookRunSteps(ctx context.Context, arg sqlc.ResetFailedPlaybookRunStepsParams) (int64, error)
}

var _ ExecStore = (*sqlc.Queries)(nil)

// AgentClient is the subset of *gateway.Gateway used by the executor.
type AgentClient interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ AgentClient = (*gateway.Gateway)(nil)

// FirewallApplier applies a ruleset with rollback protection and waits for
// the confirmation (FirewallManagerApplier).
type FirewallApplier interface {
	Apply(ctx context.Context, serverID uuid.UUID, rs firewall.Ruleset, rollbackAfter time.Duration, requestedBy, auditRef string) (json.RawMessage, error)
}

// JobRegistrar registers job kinds (*jobs.Engine).
type JobRegistrar interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

// Executor executes the steps of a run on one server.
type Executor struct {
	Store    ExecStore
	Agents   AgentClient
	Firewall FirewallApplier // nil: firewall steps fail
	Limits   Limits
	// ActionTimeout bounds one agent action (package steps get their own
	// timeout_seconds plus this).
	ActionTimeout time.Duration
	// MaxResultBytes bounds the stored result of a step.
	MaxResultBytes int
	Log            *slog.Logger
}

// Register registers KindServer.
func (x *Executor) Register(r JobRegistrar) error {
	return r.Register(KindServer, func(ctx context.Context, j *jobs.Job) (any, error) {
		var p ServerPayload
		if err := j.Decode(&p); err != nil {
			return nil, err
		}
		return x.RunServer(ctx, p, j.Log)
	}, jobs.KindOptions{MaxAttempts: 1, OnLeaseExpiry: jobs.LeaseFail})
}

// RunServer executes the open steps of one server in order. Steps left
// running by a crashed panel are marked failed (outcome unknown). Failed steps
// of an earlier attempt (rollout resumed with retry) run again.
func (x *Executor) RunServer(ctx context.Context, p ServerPayload, logf func(string)) (ServerResult, error) {
	if logf == nil {
		logf = func(string) {}
	}
	if p.RunID == uuid.Nil || p.ServerID == uuid.Nil {
		return ServerResult{}, errors.New("invalid payload")
	}
	if _, err := x.Store.ResetFailedPlaybookRunSteps(ctx, sqlc.ResetFailedPlaybookRunStepsParams{RunID: p.RunID, ServerID: p.ServerID}); err != nil {
		return ServerResult{}, err
	}
	steps, err := x.Store.ListPlaybookRunServerSteps(ctx, sqlc.ListPlaybookRunServerStepsParams{RunID: p.RunID, ServerID: p.ServerID})
	if err != nil {
		return ServerResult{}, err
	}
	if len(steps) == 0 {
		return ServerResult{}, errors.New("no steps for this server in the run")
	}
	var res ServerResult
	var failure error
	for _, s := range steps {
		if failure != nil {
			if s.Status == StepPending {
				if err := x.finish(ctx, s, StepSkipped, "skipped: a previous step failed", nil); err != nil {
					return res, err
				}
				res.Skipped++
			}
			continue
		}
		switch s.Status {
		case StepSucceeded:
			res.Succeeded++
			continue
		case StepFailedIgnored:
			res.FailedIgnored++
			continue
		case StepSkipped:
			res.Skipped++
			continue
		case StepRunning:
			msg := "outcome unknown: the panel stopped while the step was running"
			if err := x.finish(ctx, s, StepFailed, msg, nil); err != nil {
				return res, err
			}
			res.Failed++
			failure = fmt.Errorf("step %s: %s", s.StepID, msg)
			continue
		case StepPending:
		default:
			continue
		}
		n, err := x.Store.StartPlaybookRunStep(ctx, sqlc.StartPlaybookRunStepParams{RunID: s.RunID, ServerID: s.ServerID, Idx: s.Idx})
		if err != nil {
			return res, err
		}
		if n == 0 {
			continue
		}
		logf(fmt.Sprintf("step %d %s: %s", s.Idx+1, s.StepID, s.Name))
		out, execErr := x.execute(ctx, p, s)
		if ctx.Err() != nil {
			// Canceled (rollout aborted, shutdown): record and stop.
			_ = x.finish(context.WithoutCancel(ctx), s, StepFailed, "canceled", out)
			return res, context.Cause(ctx)
		}
		switch {
		case execErr == nil:
			if err := x.finish(ctx, s, StepSucceeded, "", out); err != nil {
				return res, err
			}
			res.Succeeded++
		case s.ContinueOnError:
			if err := x.finish(ctx, s, StepFailedIgnored, truncate(execErr.Error(), 1000), out); err != nil {
				return res, err
			}
			res.FailedIgnored++
			logf(fmt.Sprintf("step %s failed (ignored): %v", s.StepID, execErr))
		default:
			if err := x.finish(ctx, s, StepFailed, truncate(execErr.Error(), 1000), out); err != nil {
				return res, err
			}
			res.Failed++
			failure = fmt.Errorf("step %s: %w", s.StepID, execErr)
		}
	}
	return res, failure
}

func (x *Executor) finish(ctx context.Context, s sqlc.PlaybookRunStep, status, msg string, result json.RawMessage) error {
	return x.Store.FinishPlaybookRunStep(ctx, sqlc.FinishPlaybookRunStepParams{
		RunID: s.RunID, ServerID: s.ServerID, Idx: s.Idx, Status: status, Error: textutil.Clean(msg, 0), Result: result,
	})
}

func (x *Executor) execute(ctx context.Context, p ServerPayload, s sqlc.PlaybookRunStep) (json.RawMessage, error) {
	r := Rendered{Kind: ActionKind(s.Kind), Action: s.Action}
	sp, err := r.decode()
	if err != nil {
		return nil, fmt.Errorf("stored action is invalid: %w", err)
	}
	// Validate again: the stored action must still satisfy the rules.
	if err := sp.validate(x.Limits); err != nil {
		return nil, fmt.Errorf("stored action is invalid: %w", err)
	}
	auditRef := "playbook_run:" + p.RunID.String()
	if fw, ok := sp.(*FirewallSpec); ok {
		if x.Firewall == nil {
			return nil, errors.New("firewall steps are not available")
		}
		rs, err := fw.Ruleset(x.Limits.Firewall)
		if err != nil {
			return nil, err
		}
		return x.Firewall.Apply(ctx, p.ServerID, rs, time.Duration(fw.RollbackAfterSeconds)*time.Second, p.RequestedBy, auditRef)
	}
	aa, ok := sp.(agentAction)
	if !ok {
		return nil, fmt.Errorf("unsupported action kind %q", s.Kind)
	}
	if !x.Agents.IsConnected(p.ServerID) {
		return nil, errors.New("agent not connected")
	}
	timeout := x.ActionTimeout
	switch v := sp.(type) {
	case *PackagesSpec:
		timeout += time.Duration(v.TimeoutSeconds) * time.Second
	case *PackageUpgradeSpec:
		timeout += time.Duration(v.TimeoutSeconds) * time.Second
	}
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := x.Agents.Execute(actx, gateway.Request{AgentID: p.ServerID, RequestedBy: p.RequestedBy, AuditID: auditRef, Set: aa.set})
	if err != nil {
		if errors.Is(err, gateway.ErrNotConnected) {
			return nil, errors.New("agent not connected")
		}
		return nil, err
	}
	out := x.resultJSON(res)
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := res.GetError()
		if msg == "" {
			msg = "action failed"
		}
		return out, errors.New("agent: " + truncate(msg, 500))
	}
	if rep := res.GetUpgradeReport(); rep != nil && (rep.GetExitCode() != 0 || len(rep.GetFailed()) > 0) {
		return out, fmt.Errorf("upgrade failed for %d package(s): %s", len(rep.GetFailed()), truncate(rep.GetError(), 300))
	}
	return out, nil
}

func (x *Executor) resultJSON(res *agentv1.ActionResult) json.RawMessage {
	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(res)
	if err != nil {
		return nil
	}
	var compact map[string]any
	if json.Unmarshal(b, &compact) != nil {
		return nil
	}
	delete(compact, "action_id")
	compact = textutil.CleanMap(compact, 0)
	b, _ = json.Marshal(compact)
	limit := x.MaxResultBytes
	if limit <= 0 {
		limit = 16 << 10
	}
	if len(b) > limit {
		b, _ = json.Marshal(map[string]any{"status": compact["status"], "truncated": true})
	}
	return b
}

// ---- firewall ---------------------------------------------------------------

// FirewallStarter is the subset of *firewall.Manager used to apply rulesets.
type FirewallStarter interface {
	Plan(ctx context.Context, serverID uuid.UUID, rs firewall.Ruleset) firewall.Plan
	StartApply(ctx context.Context, tx sqlc.DBTX, p firewall.StartParams) (sqlc.FirewallApply, jobs.Record, error)
}

var _ FirewallStarter = (*firewall.Manager)(nil)

// JobReader reads jobs (*jobs.Engine).
type JobReader interface {
	Get(ctx context.Context, id uuid.UUID) (jobs.Record, error)
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// FirewallManagerApplier applies a firewall step through panel/internal/firewall
// (rollback timer, confirmation over a new agent connection) and waits for the
// apply job. Rulesets with blocking lockout warnings are refused: playbooks
// never force an apply.
type FirewallManagerApplier struct {
	Firewall FirewallStarter
	Jobs     JobReader
	Audit    Auditor
	// InTx runs fn in a transaction (pgx.BeginFunc on the pool).
	InTx func(ctx context.Context, fn func(pgx.Tx) error) error
	// Poll is the job polling interval (default 2s).
	Poll time.Duration
	// DefaultRollbackAfter is used when the step sets none (default 60s).
	DefaultRollbackAfter time.Duration
}

// Apply implements FirewallApplier.
func (a *FirewallManagerApplier) Apply(ctx context.Context, serverID uuid.UUID, rs firewall.Ruleset, rollbackAfter time.Duration, requestedBy, auditRef string) (json.RawMessage, error) {
	requestedBy = textutil.Clean(requestedBy, 256)
	auditRef = textutil.Clean(auditRef, 256)
	if rollbackAfter == 0 {
		rollbackAfter = a.DefaultRollbackAfter
		if rollbackAfter == 0 {
			rollbackAfter = 60 * time.Second
		}
	}
	plan := a.Firewall.Plan(ctx, serverID, rs)
	for _, w := range plan.Warnings {
		if w.Severity == firewall.SeverityBlocked {
			return nil, fmt.Errorf("firewall lockout warning: %s (playbooks never force an apply)", w.Message)
		}
	}
	if plan.AgentBlocked {
		return nil, errors.New("the agent refuses this ruleset without force")
	}
	if plan.CurrentKnown && plan.CurrentHash == plan.Hash {
		return json.Marshal(map[string]any{"unchanged": true, "ruleset_hash": plan.Hash})
	}
	var job jobs.Record
	var apply sqlc.FirewallApply
	err := a.InTx(ctx, func(tx pgx.Tx) error {
		var err error
		apply, job, err = a.Firewall.StartApply(ctx, tx, firewall.StartParams{
			ServerID: serverID, Ruleset: rs, Previous: plan.Current, Warnings: plan.Warnings,
			RollbackAfter: rollbackAfter, CreatedBy: requestedBy,
		})
		if err != nil {
			return err
		}
		return a.Audit.WriteTx(ctx, tx, audit.Entry{
			Actor: requestedBy, Action: "firewall.apply", TargetKind: "server", TargetID: serverID.String(), Result: audit.ResultOK,
			Details: map[string]any{"source": auditRef, "apply_id": apply.ID.String(), "job_id": job.ID.String(),
				"ruleset": rs, "previous": plan.Current, "ruleset_hash": plan.Hash},
		})
	})
	if err != nil {
		return nil, err
	}
	poll := a.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		rec, err := a.Jobs.Get(ctx, job.ID)
		if err != nil {
			return nil, err
		}
		if jobs.State(rec.State).Final() {
			out, _ := json.Marshal(map[string]any{"apply_id": apply.ID.String(), "job_id": job.ID.String(), "state": rec.State,
				"ruleset_hash": plan.Hash})
			if jobs.State(rec.State) != jobs.StateSucceeded {
				msg := rec.Error
				if msg == "" {
					msg = "firewall apply " + rec.State
				}
				return out, errors.New(truncate(msg, 500))
			}
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-t.C:
		}
	}
}
