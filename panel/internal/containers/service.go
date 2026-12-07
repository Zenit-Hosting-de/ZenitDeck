package containers

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Service validates container operations and executes them on the agents
// with the configured timeouts. It holds no state.
type Service struct {
	agent Agent
	cfg   Config
}

// NewService returns a service. cfg must be validated.
func NewService(agent Agent, cfg Config) (*Service, error) {
	if agent == nil {
		return nil, errors.New("containers: agent is required")
	}
	return &Service{agent: agent, cfg: cfg}, nil
}

// Config returns the configuration.
func (s *Service) Config() Config { return s.cfg }

// IsConnected reports whether the server's agent is connected.
func (s *Service) IsConnected(id uuid.UUID) bool { return s.agent.IsConnected(id) }

func (s *Service) do(ctx context.Context, c Call, r Request, timeout time.Duration) (Response, error) {
	if c.ServerID == uuid.Nil {
		return Response{}, invalidf("server id is required")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.agent.Do(ctx, c, r)
}

func (s *Service) short(ctx context.Context, c Call, r Request) (Response, error) {
	return s.do(ctx, c, r, s.cfg.ActionTimeout.Duration)
}

// Runtime returns the container runtime of a server.
func (s *Service) Runtime(ctx context.Context, c Call) (RuntimeInfo, error) {
	r, err := s.short(ctx, c, Request{Op: OpRuntime})
	return r.Runtime, err
}

// ListContainers lists containers (all includes stopped ones).
func (s *Service) ListContainers(ctx context.Context, c Call, all bool) ([]Container, error) {
	r, err := s.short(ctx, c, Request{Op: OpListContainers, All: all})
	return r.Containers, err
}

// InspectContainer returns container details (env values included; callers
// that return them to users must use RedactEnv).
func (s *Service) InspectContainer(ctx context.Context, c Call, container string) (ContainerDetails, error) {
	if err := ValidateContainerRef(container); err != nil {
		return ContainerDetails{}, err
	}
	r, err := s.short(ctx, c, Request{Op: OpInspectContainer, ContainerID: container})
	return r.Details, err
}

// ContainerOp is a lifecycle operation.
type ContainerOp struct {
	Op             Op // start, stop, restart, remove
	ContainerID    string
	TimeoutSeconds uint32
	Force          bool
	RemoveVolumes  bool
}

// ContainerAction starts, stops, restarts or removes a container.
func (s *Service) ContainerAction(ctx context.Context, c Call, o ContainerOp) (Container, error) {
	switch o.Op {
	case OpStartContainer, OpStopContainer, OpRestartContainer, OpRemoveContainer:
	default:
		return Container{}, invalidf("unknown container operation %q", o.Op)
	}
	if err := ValidateContainerRef(o.ContainerID); err != nil {
		return Container{}, err
	}
	if o.TimeoutSeconds > s.cfg.StopTimeoutMax {
		return Container{}, invalidf("timeout must be at most %d seconds", s.cfg.StopTimeoutMax)
	}
	timeout := s.cfg.ActionTimeout.Duration + time.Duration(o.TimeoutSeconds)*time.Second
	r, err := s.do(ctx, c, Request{Op: o.Op, ContainerID: o.ContainerID, TimeoutSeconds: o.TimeoutSeconds,
		Force: o.Force, RemoveVolumes: o.RemoveVolumes}, timeout)
	return r.Container, err
}

// ListImages lists local images.
func (s *Service) ListImages(ctx context.Context, c Call) ([]Image, error) {
	r, err := s.short(ctx, c, Request{Op: OpListImages})
	return r.Images, err
}

// PullImage pulls an image.
func (s *Service) PullImage(ctx context.Context, c Call, ref string) (Image, string, error) {
	if err := ValidateImageRef(ref); err != nil {
		return Image{}, "", err
	}
	r, err := s.do(ctx, c, Request{Op: OpPullImage, ImageRef: ref}, s.cfg.PullTimeout.Duration)
	return r.Image, r.Output, err
}

// RemoveImage removes an image.
func (s *Service) RemoveImage(ctx context.Context, c Call, imageID string, force bool) (ImageRemoval, error) {
	if err := ValidateImageID(imageID); err != nil {
		return ImageRemoval{}, err
	}
	r, err := s.short(ctx, c, Request{Op: OpRemoveImage, ImageID: imageID, Force: force})
	return r.Removal, err
}

// PruneImages removes dangling (all: also unused) images.
func (s *Service) PruneImages(ctx context.Context, c Call, all bool) (PruneResult, error) {
	r, err := s.do(ctx, c, Request{Op: OpPruneImages, All: all}, s.cfg.PullTimeout.Duration)
	return r.Prune, err
}

// ListVolumes lists volumes.
func (s *Service) ListVolumes(ctx context.Context, c Call) ([]Volume, error) {
	r, err := s.short(ctx, c, Request{Op: OpListVolumes})
	return r.Volumes, err
}

// ListNetworks lists networks.
func (s *Service) ListNetworks(ctx context.Context, c Call) ([]Network, error) {
	r, err := s.short(ctx, c, Request{Op: OpListNetworks})
	return r.Networks, err
}

// Stats returns resource usage of one ("" = all running) container.
func (s *Service) Stats(ctx context.Context, c Call, container string) ([]Stats, error) {
	if container != "" {
		if err := ValidateContainerRef(container); err != nil {
			return nil, err
		}
	}
	r, err := s.short(ctx, c, Request{Op: OpStats, ContainerID: container})
	return r.Stats, err
}

// ComposeUp deploys a compose project ("compose up -d --remove-orphans").
func (s *Service) ComposeUp(ctx context.Context, c Call, project, yaml string, env map[string]string, pull bool) (string, error) {
	if err := ValidateProjectName(project); err != nil {
		return "", err
	}
	if err := ValidateEnv(env, s.cfg.MaxEnvVars, s.cfg.MaxEnvValueBytes); err != nil {
		return "", err
	}
	if _, err := AnalyzeCompose(yaml, s.cfg); err != nil {
		return "", err
	}
	r, err := s.do(ctx, c, Request{Op: OpComposeUp, Project: project, ComposeYAML: yaml, Env: env, Pull: pull}, s.cfg.ComposeTimeout.Duration)
	return r.Output, err
}

// ComposeDown removes a compose project from a server.
func (s *Service) ComposeDown(ctx context.Context, c Call, project string, removeVolumes bool) (string, error) {
	if err := ValidateProjectName(project); err != nil {
		return "", err
	}
	r, err := s.do(ctx, c, Request{Op: OpComposeDown, Project: project, RemoveVolumes: removeVolumes}, s.cfg.ComposeTimeout.Duration)
	return r.Output, err
}

// ComposePs lists the containers of a compose project.
func (s *Service) ComposePs(ctx context.Context, c Call, project string) ([]Container, error) {
	if err := ValidateProjectName(project); err != nil {
		return nil, err
	}
	r, err := s.short(ctx, c, Request{Op: OpComposePs, Project: project})
	return r.Containers, err
}

// RegistryDigest asks the agent for the current registry digest of an image
// reference (the agent uses the server's registry credentials).
func (s *Service) RegistryDigest(ctx context.Context, c Call, ref string) (string, error) {
	if err := ValidateImageRef(ref); err != nil {
		return "", err
	}
	r, err := s.short(ctx, c, Request{Op: OpRegistryDigest, ImageRef: ref})
	return r.Digest, err
}
