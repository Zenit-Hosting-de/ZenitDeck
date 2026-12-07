package nodes

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
)

// StepExecutor executes the Kubernetes operations of cluster workflows
// (clustertypes.K8sOperation: cordon, drain, uncordon, wait-node-ready,
// delete-node; ARCHITECTURE.md 7) through the tunnel. Writes are impersonated
// as the user who confirmed the workflow; the user's current role is resolved
// when the step runs. wait-node-ready only reads (background identity).
//
// It is the hook of the provisioning executor (panel/internal/provisioning)
// for the steps kubedist.AddDrainSteps adds (StepDrain, StepUncordon) and
// can replace its NodeDeleter (DeleteNode with WithActor).
type StepExecutor struct {
	Svc     *Service
	Drainer *Drainer
	Users   UserResolver
	// sleep is replaced by tests.
	sleep func(ctx context.Context, d time.Duration) error
}

// NewStepExecutor returns the executor.
func NewStepExecutor(svc *Service, drainer *Drainer, users UserResolver) (*StepExecutor, error) {
	if svc == nil || drainer == nil || users == nil {
		return nil, errors.New("nodes: step executor needs service, drainer and users")
	}
	return &StepExecutor{Svc: svc, Drainer: drainer, Users: users, sleep: sleepCtx}, nil
}

type actorKey struct{}

// WithActor attaches the acting username of a workflow to ctx (DeleteNode).
func WithActor(ctx context.Context, username string) context.Context {
	return context.WithValue(ctx, actorKey{}, username)
}

// ActorFrom returns the username attached by WithActor.
func ActorFrom(ctx context.Context) (string, bool) {
	u, ok := ctx.Value(actorKey{}).(string)
	return u, ok && u != ""
}

// ExecuteStep runs a Kubernetes step of a kubedist plan (drain, uncordon,
// delete_node; wait_ready is executed by the provisioning executor via the
// node agent).
func (x *StepExecutor) ExecuteStep(ctx context.Context, clusterID uuid.UUID, actor string, s kubedist.Step, p Progress) (string, error) {
	op := kubedist.K8sOperationOf(s)
	if op == nil {
		return "", fmt.Errorf("step kind %q is not a Kubernetes operation", s.Kind)
	}
	return x.ExecuteK8sOp(ctx, clusterID, actor, *op, p)
}

// DeleteNode deletes a node object as the actor attached with WithActor
// (implements provisioning.NodeDeleter; idempotent).
func (x *StepExecutor) DeleteNode(ctx context.Context, clusterID uuid.UUID, nodeName string) error {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return errors.New("delete node: no acting user in context (nodes.WithActor)")
	}
	_, err := x.ExecuteK8sOp(ctx, clusterID, actor, clustertypes.K8sOperation{Op: kubedist.K8sOpDeleteNode, Node: nodeName}, nil)
	return err
}

// ExecuteK8sOp runs one operation on clusterID as actor and returns a short
// message for the step log.
func (x *StepExecutor) ExecuteK8sOp(ctx context.Context, clusterID uuid.UUID, actor string, op clustertypes.K8sOperation, p Progress) (string, error) {
	if p == nil {
		p = nopProgress{}
	}
	if err := ValidateNodeName(op.Node); err != nil {
		return "", err
	}
	cfg := x.Svc.cfg
	if op.Op == kubedist.K8sOpWaitNodeReady {
		return x.waitReady(ctx, clusterID, op, p)
	}
	a, err := x.Users.ResolveActor(ctx, actor)
	if err != nil {
		return "", fmt.Errorf("actor %s: %w", actor, err)
	}
	_, cs, err := x.Svc.userClient(ctx, clusterID, a)
	if err != nil {
		return "", err
	}
	switch op.Op {
	case kubedist.K8sOpCordon, kubedist.K8sOpUncordon:
		rctx, cancel := x.Svc.reqCtx(ctx)
		defer cancel()
		if _, err := SetUnschedulable(rctx, cs, op.Node, op.Op == kubedist.K8sOpCordon); err != nil {
			if errors.Is(err, ErrNodeNotFound) {
				return "", err
			}
			return "", mapErr(err)
		}
		return "node " + op.Node + " " + op.Op + "ed", nil
	case kubedist.K8sOpDrain:
		timeout := op.Timeout
		if timeout <= 0 {
			timeout = cfg.Workflow.DrainTimeout.Duration
		}
		res, err := x.Drainer.Drain(ctx, cs, op.Node, DrainOptions{DeleteEmptyDirData: cfg.Workflow.DeleteEmptyDirData,
			Force: cfg.Workflow.Force, GracePeriodSeconds: -1, Timeout: timeout}, p)
		if err != nil {
			if !errors.Is(err, ErrDrainTimeout) && !errors.Is(err, ErrDrainBlocked) && !errors.Is(err, ErrNodeNotFound) {
				err = mapErr(err)
			}
			return "", err
		}
		return fmt.Sprintf("node %s drained: %d pod(s) evicted, %d DaemonSet pod(s) ignored", op.Node, len(res.Evicted),
			len(res.SkippedDaemonSet)), nil
	case kubedist.K8sOpDeleteNode:
		rctx, cancel := x.Svc.reqCtx(ctx)
		defer cancel()
		err := cs.CoreV1().Nodes().Delete(rctx, op.Node, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return "", mapErr(err)
		}
		return "node " + op.Node + " deleted", nil
	}
	return "", fmt.Errorf("unknown Kubernetes operation %q", op.Op)
}

// waitReady polls the node (background identity) until its Ready condition
// is True.
func (x *StepExecutor) waitReady(ctx context.Context, clusterID uuid.UUID, op clustertypes.K8sOperation, p Progress) (string, error) {
	timeout := op.Timeout
	if timeout <= 0 {
		timeout = x.Svc.cfg.Workflow.NodeReadyTimeout.Duration
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		if _, err := x.Svc.cluster(ctx, clusterID, false); err != nil && !errors.Is(err, ErrClusterOffline) {
			return "", err
		} else if err == nil {
			cs, err := x.Svc.d.Clients.Background(clusterID)
			if err != nil {
				return "", err
			}
			rctx, rcancel := x.Svc.reqCtx(ctx)
			n, err := cs.CoreV1().Nodes().Get(rctx, op.Node, metav1.GetOptions{})
			rcancel()
			switch {
			case err == nil && NodeReady(n):
				p.Log("node " + op.Node + " is Ready")
				return "node " + op.Node + " is Ready", nil
			case err == nil:
				last = errors.New("node is not Ready")
			default:
				last = mapErr(err)
			}
		} else {
			last = err
		}
		if err := x.sleep(ctx, x.Svc.cfg.PollInterval.Duration); err != nil {
			return "", fmt.Errorf("node %s not Ready within %s: %w", op.Node, timeout, last)
		}
	}
}
