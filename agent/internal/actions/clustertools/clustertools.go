// Package clustertools implements the action handler for the "clustertools"
// field of ActionEnvelope.action (Phase 3 step 4): Proxmox VE, Ceph,
// keepalived, Patroni and Redis Sentinel operations, delegated to
// *clustertools.Service (agent/internal/clustertools).
//
// All operations require the local policy capability "clustertools".
// Secrets of the action (Proxmox join password, keepalived auth_pass) are
// removed from every error and progress message before they leave the
// handler.
package clustertools

import (
	"context"
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	ct "github.com/zenit-hosting-de/zenitdeck/agent/internal/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kind is the ActionEnvelope "action" field handled here.
const Kind = "clustertools"

// CapabilityClusterTools is the policy capability of all cluster tool
// actions (policy.clustertools). config has no constant for it yet; until
// config.Policy.Allows knows it, the policy denies it (fail closed).
const CapabilityClusterTools = config.CapabilityClusterTools

// Service is implemented by *clustertools.Service.
type Service interface {
	ValidateAction(a *agentv1.ClusterToolAction) error
	PveStatus(ctx context.Context) (*agentv1.PveClusterStatus, error)
	PveCreate(ctx context.Context, op *agentv1.PveCreate) (*agentv1.ClusterToolCommandResult, error)
	PveJoin(ctx context.Context, op *agentv1.PveJoin) (*agentv1.ClusterToolCommandResult, error)
	PveDelNode(ctx context.Context, op *agentv1.PveDelNode) (*agentv1.ClusterToolCommandResult, error)
	CephStatus(ctx context.Context) (*agentv1.CephClusterStatus, error)
	CephOsdList(ctx context.Context) (*agentv1.CephOsdTree, error)
	CephOsdMark(ctx context.Context, id uint32, in bool) (*agentv1.ClusterToolCommandResult, error)
	CephOsdSafeToDestroy(ctx context.Context, id uint32) (*agentv1.CephOsdSafety, error)
	CephOsdPurge(ctx context.Context, op *agentv1.CephOsdPurge, progress func(string)) (*agentv1.ClusterToolCommandResult, error)
	KeepalivedRender(ctx context.Context, op *agentv1.KeepalivedRender, progress func(string)) (*agentv1.KeepalivedRenderResult, error)
	KeepalivedStatus(ctx context.Context) (*agentv1.KeepalivedState, error)
	PatroniStatus(ctx context.Context, restURL string) (*agentv1.PatroniClusterState, error)
	PatroniSwitchover(ctx context.Context, op *agentv1.PatroniSwitchover) (*agentv1.ClusterToolCommandResult, error)
	PatroniFailover(ctx context.Context, op *agentv1.PatroniFailover) (*agentv1.ClusterToolCommandResult, error)
	RedisSentinelStatus(ctx context.Context) (*agentv1.RedisSentinelState, error)
	RedisSentinelFailover(ctx context.Context, master string) (*agentv1.ClusterToolCommandResult, error)
}

var _ Service = (*ct.Service)(nil)

// Register adds the "clustertools" action handler to d.
func Register(d *actions.Dispatcher, svc Service) {
	d.Register(Kind, Handler{Svc: svc})
}

// Handler handles ClusterToolAction.
type Handler struct {
	Svc Service
}

// Capability implements actions.Handler.
func (Handler) Capability() config.Capability { return CapabilityClusterTools }

// Validate implements actions.Handler.
func (h Handler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetClustertools()
	if a == nil {
		return errors.New("cluster tool action missing")
	}
	if err := h.Svc.ValidateAction(a); err != nil {
		return errors.New(ct.Redact(err.Error(), ct.Secrets(a)))
	}
	return nil
}

// Execute implements actions.Handler.
func (h Handler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	a := env.GetClustertools()
	secrets := ct.Secrets(a)
	pf := func(msg string) {
		if progress != nil {
			progress(ct.Redact(msg, secrets), 0)
		}
	}
	// Validate again: Execute must never run unchecked parameters.
	if err := h.Svc.ValidateAction(a); err != nil {
		return nil, errors.New(ct.Redact(err.Error(), secrets))
	}
	res, err := h.execute(ctx, a, pf)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New(ct.Redact(err.Error(), secrets))
	}
	return res, nil
}

func result[T any](r T, err error, wrap func(T) *agentv1.ActionResult) (*agentv1.ActionResult, error) {
	if err != nil {
		return nil, err
	}
	return wrap(r), nil
}

func command(r *agentv1.ClusterToolCommandResult) *agentv1.ActionResult {
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_ClusterToolCommand{ClusterToolCommand: r}}
}

func (h Handler) execute(ctx context.Context, a *agentv1.ClusterToolAction, pf func(string)) (*agentv1.ActionResult, error) {
	s := h.Svc
	switch op := a.GetOp().(type) {
	case *agentv1.ClusterToolAction_PveStatus:
		r, err := s.PveStatus(ctx)
		return result(r, err, func(r *agentv1.PveClusterStatus) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_PveClusterStatus{PveClusterStatus: r}}
		})
	case *agentv1.ClusterToolAction_PveCreate:
		pf("pvecm create " + op.PveCreate.GetClusterName())
		r, err := s.PveCreate(ctx, op.PveCreate)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_PveJoin:
		pf("pvecm add " + op.PveJoin.GetPeerAddress())
		r, err := s.PveJoin(ctx, op.PveJoin)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_PveDelNode:
		pf("pvecm delnode " + op.PveDelNode.GetNode())
		r, err := s.PveDelNode(ctx, op.PveDelNode)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_CephStatus:
		r, err := s.CephStatus(ctx)
		return result(r, err, func(r *agentv1.CephClusterStatus) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_CephClusterStatus{CephClusterStatus: r}}
		})
	case *agentv1.ClusterToolAction_CephOsdList:
		r, err := s.CephOsdList(ctx)
		return result(r, err, func(r *agentv1.CephOsdTree) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_CephOsdTree{CephOsdTree: r}}
		})
	case *agentv1.ClusterToolAction_CephOsdOut:
		r, err := s.CephOsdMark(ctx, op.CephOsdOut.GetId(), false)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_CephOsdIn:
		r, err := s.CephOsdMark(ctx, op.CephOsdIn.GetId(), true)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_CephOsdSafeToDestroy:
		r, err := s.CephOsdSafeToDestroy(ctx, op.CephOsdSafeToDestroy.GetId())
		return result(r, err, func(r *agentv1.CephOsdSafety) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_CephOsdSafety{CephOsdSafety: r}}
		})
	case *agentv1.ClusterToolAction_CephOsdPurge:
		r, err := s.CephOsdPurge(ctx, op.CephOsdPurge, pf)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_KeepalivedRender:
		r, err := s.KeepalivedRender(ctx, op.KeepalivedRender, pf)
		return result(r, err, func(r *agentv1.KeepalivedRenderResult) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_KeepalivedRender{KeepalivedRender: r}}
		})
	case *agentv1.ClusterToolAction_KeepalivedStatus:
		r, err := s.KeepalivedStatus(ctx)
		return result(r, err, func(r *agentv1.KeepalivedState) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_KeepalivedState{KeepalivedState: r}}
		})
	case *agentv1.ClusterToolAction_PatroniStatus:
		r, err := s.PatroniStatus(ctx, op.PatroniStatus.GetRestUrl())
		return result(r, err, func(r *agentv1.PatroniClusterState) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_PatroniClusterState{PatroniClusterState: r}}
		})
	case *agentv1.ClusterToolAction_PatroniSwitchover:
		pf("patroni switchover from " + op.PatroniSwitchover.GetLeader())
		r, err := s.PatroniSwitchover(ctx, op.PatroniSwitchover)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_PatroniFailover:
		pf("patroni failover to " + op.PatroniFailover.GetCandidate())
		r, err := s.PatroniFailover(ctx, op.PatroniFailover)
		return result(r, err, command)
	case *agentv1.ClusterToolAction_RedisSentinelStatus:
		r, err := s.RedisSentinelStatus(ctx)
		return result(r, err, func(r *agentv1.RedisSentinelState) *agentv1.ActionResult {
			return &agentv1.ActionResult{Result: &agentv1.ActionResult_RedisSentinelState{RedisSentinelState: r}}
		})
	case *agentv1.ClusterToolAction_RedisSentinelFailover:
		pf("sentinel failover " + op.RedisSentinelFailover.GetMasterName())
		r, err := s.RedisSentinelFailover(ctx, op.RedisSentinelFailover.GetMasterName())
		return result(r, err, command)
	}
	return nil, errors.New("cluster tool action without operation")
}
