package clustertools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// RuntimeFiller fills runtime secrets (Step.Runtime) into a copy of the
// step's action right before it runs. The secrets are never stored.
type RuntimeFiller interface {
	Fill(ctx context.Context, s Step, env *agentv1.ActionEnvelope) error
}

// InternalOps executes the panel side steps (memberships, finalize).
type InternalOps interface {
	Internal(ctx context.Context, s Step) error
}

// StepEvent reports progress of a step.
type StepEvent struct {
	Index  int
	Step   Step
	Status string // "running", "succeeded", "failed"
	Err    error
	Result *agentv1.ActionResult
}

// Executor runs a neutral plan: batches in order, the steps of a batch in
// parallel; the first failing batch stops the plan. It holds no state; a
// persistent workflow (panel/internal/rollout or a job) can call RunStep per
// step instead.
type Executor struct {
	Agent    Agent
	Internal InternalOps
	Runtime  RuntimeFiller // optional unless a step has Runtime entries
	Meta     RunMeta
	Progress func(StepEvent) // optional
	// Sleep is replaceable in tests.
	Sleep func(ctx context.Context, d time.Duration) error
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Execute runs the plan.
func (e *Executor) Execute(ctx context.Context, p Plan) error {
	for start := 0; start < len(p.Steps); {
		end := start
		for end < len(p.Steps) && p.Steps[end].Batch == p.Steps[start].Batch {
			end++
		}
		errs := make([]error, end-start)
		ForEach(end-start, end-start, func(i int) {
			idx := start + i
			e.emit(StepEvent{Index: idx, Step: p.Steps[idx], Status: "running"})
			res, err := e.RunStep(ctx, p.Steps[idx])
			ev := StepEvent{Index: idx, Step: p.Steps[idx], Status: "succeeded", Result: res}
			if err != nil {
				ev.Status, ev.Err = "failed", err
			}
			e.emit(ev)
			errs[i] = err
		})
		if err := errors.Join(errs...); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (e *Executor) emit(ev StepEvent) {
	if e.Progress != nil {
		e.Progress(ev)
	}
}

func (e *Executor) sleep(ctx context.Context, d time.Duration) error {
	if e.Sleep != nil {
		return e.Sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

// RunStep runs one step.
func (e *Executor) RunStep(ctx context.Context, s Step) (*agentv1.ActionResult, error) {
	switch s.Kind {
	case StepWait:
		return nil, e.sleep(ctx, s.Timeout)
	case StepMembershipAdd, StepMembershipRemove, StepFinalize:
		if e.Internal == nil {
			return nil, errors.New("no executor for panel steps")
		}
		return nil, e.Internal.Internal(ctx, s)
	case StepAgent, StepPoll:
	default:
		return nil, fmt.Errorf("unknown step kind %q", s.Kind)
	}
	id, err := uuid.Parse(s.ServerID)
	if err != nil {
		return nil, fmt.Errorf("step %q: invalid server id", s.Name)
	}
	env := proto.Clone(s.Action).(*agentv1.ActionEnvelope)
	if len(s.Runtime) > 0 {
		if e.Runtime == nil {
			return nil, fmt.Errorf("step %q needs runtime secrets", s.Name)
		}
		if err := e.Runtime.Fill(ctx, s, env); err != nil {
			return nil, err
		}
	}
	run := func() (*agentv1.ActionResult, error) {
		if !e.Agent.Connected(id) {
			return nil, ErrNotConnected
		}
		cctx, cancel := context.WithTimeout(ctx, max(s.Timeout, time.Second))
		defer cancel()
		return e.Agent.Run(cctx, id, env, e.Meta)
	}
	if s.Kind == StepAgent {
		return run()
	}
	deadline := time.Now().Add(s.Timeout)
	for {
		res, err := run()
		if err == nil && Satisfied(s.Until, res) {
			return res, nil
		}
		if time.Now().Add(s.Poll).After(deadline) {
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Name, err)
			}
			return res, fmt.Errorf("%s: condition %s not reached within %s", s.Name, s.Until, s.Timeout)
		}
		if err := e.sleep(ctx, s.Poll); err != nil {
			return nil, err
		}
	}
}

// Satisfied evaluates a poll condition on a result.
func Satisfied(until string, res *agentv1.ActionResult) bool {
	switch until {
	case UntilCephSafeToDestroy:
		return res.GetCephOsdSafety().GetSafeToDestroy()
	case UntilPveQuorate:
		return res.GetPveClusterStatus().GetQuorate()
	}
	return false
}
