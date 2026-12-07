// Package containers implements the action handler for Docker / Podman
// (Phase 3 step 1): the "containers" field of ActionEnvelope.action, and the
// data-stream handlers for container logs and container exec.
//
// All operations require the local policy capability "containers". The
// stream-only operations (logs, exec) are verified like any action but fail
// when executed as a plain action.
package containers

import (
	"context"
	"errors"
	"fmt"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/containers"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kind is the ActionEnvelope "action" field handled here.
const Kind = "containers"

// CapabilityContainers is the policy capability of all container actions
// (policy.containers). config has no constant for it yet; until
// config.Policy.Allows knows it, the policy denies it (fail closed).
const CapabilityContainers = config.CapabilityContainers

// ErrStreamOnly is returned when logs/exec arrive as plain actions.
var ErrStreamOnly = errors.New("container logs/exec are only valid as data stream authorization")

// Service is implemented by *containers.Service.
type Service interface {
	ValidateAction(a *agentv1.ContainerAction) error
	Detect(ctx context.Context) (*agentv1.ContainerRuntimeInfo, error)
	ListContainers(ctx context.Context, all bool) (*agentv1.ContainerList, error)
	InspectContainer(ctx context.Context, id string) (*agentv1.ContainerDetails, error)
	ControlContainer(ctx context.Context, c *agentv1.ControlContainer) (*agentv1.ContainerDetails, error)
	ListImages(ctx context.Context, all bool) (*agentv1.ImageList, error)
	PullImage(ctx context.Context, p *agentv1.PullImage, progress func(string)) (*agentv1.ImageOperationResult, error)
	RemoveImage(ctx context.Context, r *agentv1.RemoveImage) (*agentv1.ImageOperationResult, error)
	PruneImages(ctx context.Context, danglingOnly bool) (*agentv1.ImageOperationResult, error)
	ListNetworks(ctx context.Context) (*agentv1.ContainerNetworkList, error)
	ListVolumes(ctx context.Context) (*agentv1.ContainerVolumeList, error)
	ComposeList(ctx context.Context) (*agentv1.ComposeProjectList, error)
	ComposeUp(ctx context.Context, u *agentv1.ComposeUp, progress func(string)) (*agentv1.ComposeResult, error)
	ComposeDown(ctx context.Context, d *agentv1.ComposeDown) (*agentv1.ComposeResult, error)
	ComposePs(ctx context.Context, project string) (*agentv1.ComposeResult, error)
	Stats(ctx context.Context, ids []string) (*agentv1.ContainerStatsList, error)
	Logs(ctx context.Context, l *agentv1.ContainerLogs, emit func([]byte) error) error
	Exec(ctx context.Context, e *agentv1.ContainerExec, c containers.StreamConn) (int32, error)
}

var _ Service = (*containers.Service)(nil)

// Register adds the "containers" action handler to d.
func Register(d *actions.Dispatcher, svc Service) {
	d.Register(Kind, Handler{Svc: svc})
}

// Handler handles ContainerAction.
type Handler struct {
	Svc Service
}

// Capability implements actions.Handler.
func (Handler) Capability() config.Capability { return CapabilityContainers }

// Validate implements actions.Handler.
func (h Handler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetContainers()
	if a == nil {
		return errors.New("missing container action")
	}
	return h.Svc.ValidateAction(a)
}

// Execute implements actions.Handler.
func (h Handler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if progress == nil {
		progress = func(string, uint32) {}
	}
	msg := func(m string) { progress(m, 0) }
	s := h.Svc
	switch op := env.GetContainers().GetOp().(type) {
	case *agentv1.ContainerAction_Detect:
		r, err := s.Detect(ctx)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ContainerRuntime{ContainerRuntime: r}})
	case *agentv1.ContainerAction_ListContainers:
		r, err := s.ListContainers(ctx, op.ListContainers.GetAll())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ContainerList{ContainerList: r}})
	case *agentv1.ContainerAction_InspectContainer:
		r, err := s.InspectContainer(ctx, op.InspectContainer.GetId())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ContainerDetails{ContainerDetails: r}})
	case *agentv1.ContainerAction_Control:
		msg(fmt.Sprintf("%s %s", opName(op.Control.GetOp()), op.Control.GetId()))
		r, err := s.ControlContainer(ctx, op.Control)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ContainerDetails{ContainerDetails: r}})
	case *agentv1.ContainerAction_ListImages:
		r, err := s.ListImages(ctx, op.ListImages.GetAll())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ImageList{ImageList: r}})
	case *agentv1.ContainerAction_PullImage:
		msg("pull " + op.PullImage.GetRef())
		r, err := s.PullImage(ctx, op.PullImage, msg)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ImageOperation{ImageOperation: r}})
	case *agentv1.ContainerAction_RemoveImage:
		r, err := s.RemoveImage(ctx, op.RemoveImage)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ImageOperation{ImageOperation: r}})
	case *agentv1.ContainerAction_PruneImages:
		r, err := s.PruneImages(ctx, op.PruneImages.GetDanglingOnly())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ImageOperation{ImageOperation: r}})
	case *agentv1.ContainerAction_ListNetworks:
		r, err := s.ListNetworks(ctx)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ContainerNetworks{ContainerNetworks: r}})
	case *agentv1.ContainerAction_ListVolumes:
		r, err := s.ListVolumes(ctx)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ContainerVolumes{ContainerVolumes: r}})
	case *agentv1.ContainerAction_ComposeList:
		r, err := s.ComposeList(ctx)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ComposeProjects{ComposeProjects: r}})
	case *agentv1.ContainerAction_ComposeUp:
		r, err := s.ComposeUp(ctx, op.ComposeUp, msg)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ComposeResult{ComposeResult: r}})
	case *agentv1.ContainerAction_ComposeDown:
		msg("compose down " + op.ComposeDown.GetProject())
		r, err := s.ComposeDown(ctx, op.ComposeDown)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ComposeResult{ComposeResult: r}})
	case *agentv1.ContainerAction_ComposePs:
		r, err := s.ComposePs(ctx, op.ComposePs.GetProject())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ComposeResult{ComposeResult: r}})
	case *agentv1.ContainerAction_Stats:
		r, err := s.Stats(ctx, op.Stats.GetIds())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_ContainerStats{ContainerStats: r}})
	case *agentv1.ContainerAction_Logs, *agentv1.ContainerAction_Exec:
		return nil, ErrStreamOnly
	}
	return nil, errors.New("container action without operation")
}

func wrap(err error, res *agentv1.ActionResult) (*agentv1.ActionResult, error) {
	if err != nil {
		return nil, err
	}
	return res, nil
}

func opName(op agentv1.ContainerOperation) string {
	switch op {
	case agentv1.ContainerOperation_CONTAINER_OPERATION_START:
		return "start"
	case agentv1.ContainerOperation_CONTAINER_OPERATION_STOP:
		return "stop"
	case agentv1.ContainerOperation_CONTAINER_OPERATION_RESTART:
		return "restart"
	case agentv1.ContainerOperation_CONTAINER_OPERATION_REMOVE:
		return "remove"
	}
	return op.String()
}
