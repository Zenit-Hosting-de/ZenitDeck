package containersapi

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// GetRuntime implements ContainerServiceHandler.
func (s *Service) GetRuntime(ctx context.Context, req *connect.Request[apiv1.GetContainerRuntimeRequest]) (*connect.Response[apiv1.GetContainerRuntimeResponse], error) {
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	if !s.o.Service.IsConnected(c.ServerID) {
		return connect.NewResponse(&apiv1.GetContainerRuntimeResponse{Connected: false}), nil
	}
	rt, err := s.o.Service.Runtime(ctx, c)
	if err != nil {
		return nil, s.toConnect(err)
	}
	return connect.NewResponse(&apiv1.GetContainerRuntimeResponse{Connected: true, Runtime: runtimeToProto(rt)}), nil
}

// ListContainers implements ContainerServiceHandler.
func (s *Service) ListContainers(ctx context.Context, req *connect.Request[apiv1.ListContainersRequest]) (*connect.Response[apiv1.ListContainersResponse], error) {
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	cs, err := s.o.Service.ListContainers(ctx, c, req.Msg.GetAll())
	if err != nil {
		return nil, s.toConnect(err)
	}
	return connect.NewResponse(&apiv1.ListContainersResponse{Containers: containersToProto(cs)}), nil
}

// InspectContainer implements ContainerServiceHandler.
func (s *Service) InspectContainer(ctx context.Context, req *connect.Request[apiv1.InspectContainerRequest]) (*connect.Response[apiv1.InspectContainerResponse], error) {
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	d, err := s.o.Service.InspectContainer(ctx, c, req.Msg.GetContainerId())
	if err != nil {
		return nil, s.toConnect(err)
	}
	return connect.NewResponse(&apiv1.InspectContainerResponse{Details: detailsToProto(d)}), nil
}

func (s *Service) lifecycle(ctx context.Context, action string, op containers.ContainerOp, serverID string, prepare func(c containers.Call) error) (*connect.Response[apiv1.ContainerActionResponse], error) {
	auditID := audit.NewActionID()
	e := actorEntry(ctx, action, "server", serverID)
	e.Details["container"] = op.ContainerID
	e.Details[audit.DetailAuditID] = auditID
	if op.TimeoutSeconds > 0 {
		e.Details["timeout_seconds"] = op.TimeoutSeconds
	}
	c, err := s.serverCall(ctx, serverID, auditID)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if prepare != nil {
		if err := prepare(c); err != nil {
			return nil, s.fail(ctx, e, err)
		}
	}
	ct, err := s.o.Service.ContainerAction(ctx, c, op)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	s.ok(ctx, e)
	out := &apiv1.ContainerActionResponse{}
	if op.Op != containers.OpRemoveContainer && ct.ID != "" {
		out.Container = containerToProto(ct)
	}
	return connect.NewResponse(out), nil
}

// StartContainer implements ContainerServiceHandler.
func (s *Service) StartContainer(ctx context.Context, req *connect.Request[apiv1.ContainerActionRequest]) (*connect.Response[apiv1.ContainerActionResponse], error) {
	m := req.Msg
	return s.lifecycle(ctx, "container.start", containers.ContainerOp{Op: containers.OpStartContainer, ContainerID: m.GetContainerId()}, m.GetServerId(), nil)
}

// StopContainer implements ContainerServiceHandler.
func (s *Service) StopContainer(ctx context.Context, req *connect.Request[apiv1.ContainerActionRequest]) (*connect.Response[apiv1.ContainerActionResponse], error) {
	m := req.Msg
	return s.lifecycle(ctx, "container.stop", containers.ContainerOp{Op: containers.OpStopContainer, ContainerID: m.GetContainerId(),
		TimeoutSeconds: m.GetTimeoutSeconds()}, m.GetServerId(), nil)
}

// RestartContainer implements ContainerServiceHandler.
func (s *Service) RestartContainer(ctx context.Context, req *connect.Request[apiv1.ContainerActionRequest]) (*connect.Response[apiv1.ContainerActionResponse], error) {
	m := req.Msg
	return s.lifecycle(ctx, "container.restart", containers.ContainerOp{Op: containers.OpRestartContainer, ContainerID: m.GetContainerId(),
		TimeoutSeconds: m.GetTimeoutSeconds()}, m.GetServerId(), nil)
}

// RemoveContainer implements ContainerServiceHandler. confirm_name must equal
// the container name as reported by the agent, and a fresh second factor is
// required (dangerous action).
func (s *Service) RemoveContainer(ctx context.Context, req *connect.Request[apiv1.RemoveContainerRequest]) (*connect.Response[apiv1.ContainerActionResponse], error) {
	m := req.Msg
	op := containers.ContainerOp{Op: containers.OpRemoveContainer, ContainerID: m.GetContainerId(), Force: m.GetForce(), RemoveVolumes: m.GetRemoveVolumes()}
	return s.lifecycle(ctx, "container.remove", op, m.GetServerId(), func(c containers.Call) error {
		if err := s.requireFreshMFA(ctx); err != nil {
			return err
		}
		d, err := s.o.Service.InspectContainer(ctx, c, m.GetContainerId())
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(d.Container.Name, "/")
		if m.GetConfirmName() == "" || m.GetConfirmName() != name {
			return invalid(errors.New("confirm_name must equal the container name"))
		}
		return nil
	})
}

// ListImages implements ContainerServiceHandler.
func (s *Service) ListImages(ctx context.Context, req *connect.Request[apiv1.ListContainerImagesRequest]) (*connect.Response[apiv1.ListContainerImagesResponse], error) {
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	imgs, err := s.o.Service.ListImages(ctx, c)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListContainerImagesResponse{}
	for _, i := range imgs {
		out.Images = append(out.Images, imageToProto(i))
	}
	return connect.NewResponse(out), nil
}

// PullImage implements ContainerServiceHandler.
func (s *Service) PullImage(ctx context.Context, req *connect.Request[apiv1.PullContainerImageRequest]) (*connect.Response[apiv1.PullContainerImageResponse], error) {
	auditID := audit.NewActionID()
	e := actorEntry(ctx, "container.image.pull", "server", req.Msg.GetServerId())
	e.Details["reference"], e.Details[audit.DetailAuditID] = req.Msg.GetReference(), auditID
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), auditID)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	img, out, err := s.o.Service.PullImage(ctx, c, req.Msg.GetReference())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["image_id"] = img.ID
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.PullContainerImageResponse{Image: imageToProto(img), Output: out}), nil
}

// RemoveImage implements ContainerServiceHandler.
func (s *Service) RemoveImage(ctx context.Context, req *connect.Request[apiv1.RemoveContainerImageRequest]) (*connect.Response[apiv1.RemoveContainerImageResponse], error) {
	auditID := audit.NewActionID()
	e := actorEntry(ctx, "container.image.remove", "server", req.Msg.GetServerId())
	e.Details["image"], e.Details["force"], e.Details[audit.DetailAuditID] = req.Msg.GetImageId(), req.Msg.GetForce(), auditID
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), auditID)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	r, err := s.o.Service.RemoveImage(ctx, c, req.Msg.GetImageId(), req.Msg.GetForce())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["deleted"] = len(r.Deleted)
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.RemoveContainerImageResponse{Deleted: r.Deleted, Untagged: r.Untagged}), nil
}

// PruneImages implements ContainerServiceHandler.
func (s *Service) PruneImages(ctx context.Context, req *connect.Request[apiv1.PruneContainerImagesRequest]) (*connect.Response[apiv1.PruneContainerImagesResponse], error) {
	auditID := audit.NewActionID()
	e := actorEntry(ctx, "container.image.prune", "server", req.Msg.GetServerId())
	e.Details["all"], e.Details[audit.DetailAuditID] = req.Msg.GetAll(), auditID
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), auditID)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	r, err := s.o.Service.PruneImages(ctx, c, req.Msg.GetAll())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["deleted"], e.Details["reclaimed_bytes"] = len(r.Deleted), r.ReclaimedBytes
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.PruneContainerImagesResponse{Deleted: r.Deleted, ReclaimedBytes: r.ReclaimedBytes}), nil
}

// ListVolumes implements ContainerServiceHandler.
func (s *Service) ListVolumes(ctx context.Context, req *connect.Request[apiv1.ListContainerVolumesRequest]) (*connect.Response[apiv1.ListContainerVolumesResponse], error) {
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	vs, err := s.o.Service.ListVolumes(ctx, c)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListContainerVolumesResponse{}
	for _, v := range vs {
		out.Volumes = append(out.Volumes, volumeToProto(v))
	}
	return connect.NewResponse(out), nil
}

// ListNetworks implements ContainerServiceHandler.
func (s *Service) ListNetworks(ctx context.Context, req *connect.Request[apiv1.ListContainerNetworksRequest]) (*connect.Response[apiv1.ListContainerNetworksResponse], error) {
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	ns, err := s.o.Service.ListNetworks(ctx, c)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListContainerNetworksResponse{}
	for _, n := range ns {
		out.Networks = append(out.Networks, networkToProto(n))
	}
	return connect.NewResponse(out), nil
}

// GetContainerStats implements ContainerServiceHandler.
func (s *Service) GetContainerStats(ctx context.Context, req *connect.Request[apiv1.GetContainerStatsRequest]) (*connect.Response[apiv1.GetContainerStatsResponse], error) {
	c, err := s.serverCall(ctx, req.Msg.GetServerId(), "")
	if err != nil {
		return nil, err
	}
	st, err := s.o.Service.Stats(ctx, c, req.Msg.GetContainerId())
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.GetContainerStatsResponse{CollectedAt: ts(s.now())}
	for _, x := range st {
		out.Stats = append(out.Stats, statsToProto(x))
	}
	return connect.NewResponse(out), nil
}

// StartImageUpdateCheck implements ContainerServiceHandler.
func (s *Service) StartImageUpdateCheck(ctx context.Context, req *connect.Request[apiv1.StartImageUpdateCheckRequest]) (*connect.Response[apiv1.StartImageUpdateCheckResponse], error) {
	e := actorEntry(ctx, "container.image_update_check", "containers", "")
	e.Details["server_ids"] = req.Msg.GetServerIds()
	if s.o.Jobs == nil || s.o.JobsDB == nil {
		return nil, s.fail(ctx, e, unavailable("the job engine"))
	}
	if !s.cfg.ImageUpdateCheck.Enabled {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition, errors.New("the image update check is disabled")))
	}
	ids, err := parseIDs(req.Msg.GetServerIds(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if len(ids) > s.cfg.MaxTargetServers {
		return nil, s.fail(ctx, e, invalid(errors.New("too many servers")))
	}
	for _, id := range ids {
		if _, err := s.server(ctx, id); err != nil {
			return nil, s.fail(ctx, e, err)
		}
	}
	p := principal(ctx)
	rec, err := s.o.Jobs.Enqueue(ctx, s.o.JobsDB, containers.JobImageUpdateCheck, containers.ImageCheckPayload{ServerIDs: ids},
		jobs.EnqueueOptions{DedupeKey: containers.JobImageUpdateCheck, CreatedBy: p.Username, CreatedByID: p.UserID, TargetKind: "containers"})
	var dup *jobs.DuplicateError
	if errors.As(err, &dup) {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeAlreadyExists, errors.New("an image update check is already running: "+dup.ExistingID.String())))
	}
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["job_id"] = rec.ID.String()
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.StartImageUpdateCheckResponse{JobId: rec.ID.String()}), nil
}
