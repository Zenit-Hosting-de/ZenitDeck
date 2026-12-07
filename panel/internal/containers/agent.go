package containers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Agent errors.
var (
	// ErrNotConnected: the agent has no control stream (or lost it while the
	// action was in flight).
	ErrNotConnected = errors.New("agent not connected")
	// ErrRejected: the agent rejected the action or reported an error.
	ErrRejected = errors.New("rejected by agent")
	// ErrUnsupported: the agent (or the codec) does not support the
	// operation, e.g. no container runtime or an older agent.
	ErrUnsupported = errors.New("operation not supported by the agent")
)

// Op is a container operation executed by the agent.
type Op string

// Operations. The agent-side ContainerAction (agent proto, ActionEnvelope
// field 80) carries one of them.
const (
	OpRuntime          Op = "runtime"
	OpListContainers   Op = "list_containers"
	OpInspectContainer Op = "inspect_container"
	OpStartContainer   Op = "start_container"
	OpStopContainer    Op = "stop_container"
	OpRestartContainer Op = "restart_container"
	OpRemoveContainer  Op = "remove_container"
	OpListImages       Op = "list_images"
	OpPullImage        Op = "pull_image"
	OpRemoveImage      Op = "remove_image"
	OpPruneImages      Op = "prune_images"
	OpListVolumes      Op = "list_volumes"
	OpListNetworks     Op = "list_networks"
	OpStats            Op = "stats"
	OpComposeUp        Op = "compose_up"
	OpComposeDown      Op = "compose_down"
	OpComposePs        Op = "compose_ps"
	OpRegistryDigest   Op = "registry_digest"
)

// Request is a validated container operation. Only the fields used by Op are
// set.
type Request struct {
	Op             Op
	ContainerID    string
	All            bool   // list_containers: include stopped; prune_images: all unused
	Force          bool   // remove_container, remove_image
	RemoveVolumes  bool   // remove_container, compose_down
	TimeoutSeconds uint32 // stop/restart
	ImageRef       string // pull_image, registry_digest
	ImageID        string // remove_image
	Project        string // compose_*
	ComposeYAML    string // compose_up
	Env            map[string]string
	Pull           bool // compose_up: pull images first
}

// Response carries the result of a Request (the field matching Op is set).
type Response struct {
	Runtime    RuntimeInfo
	Containers []Container
	Container  Container
	Details    ContainerDetails
	Images     []Image
	Image      Image
	Removal    ImageRemoval
	Prune      PruneResult
	Volumes    []Volume
	Networks   []Network
	Stats      []Stats
	Output     string
	Digest     string
}

// Call identifies who requests an operation on which server.
type Call struct {
	ServerID    uuid.UUID
	RequestedBy string
	// AuditID is ActionEnvelope.audit_id (audit.NewActionID), empty for
	// read-only calls.
	AuditID string
}

// Agent executes container operations on node agents. GatewayAgent
// implements it; tests use fakes.
type Agent interface {
	IsConnected(serverID uuid.UUID) bool
	Do(ctx context.Context, c Call, r Request) (Response, error)
}

// Codec maps Requests to the agent proto ContainerAction and the
// ActionResult back. It is the only place that knows the agent-side message
// layout (agent proto fields 80-89); see doc.go for the expected mapping.
type Codec interface {
	// Encode returns the setter for ActionEnvelope.action. It returns
	// ErrUnsupported for operations the agent protocol lacks.
	Encode(r Request) (func(*agentv1.ActionEnvelope), error)
	// Decode converts a successful ActionResult.
	Decode(r Request, res *agentv1.ActionResult) (Response, error)
}

// Gateway is the subset of *gateway.Gateway used by GatewayAgent.
type Gateway interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ Gateway = (*gateway.Gateway)(nil)

// GatewayAgent implements Agent with signed actions over the gateway.
type GatewayAgent struct {
	GW    Gateway
	Codec Codec
	// RequestedBy is used for calls without a user (default "system").
	RequestedBy string
}

var _ Agent = (*GatewayAgent)(nil)

// IsConnected implements Agent.
func (g *GatewayAgent) IsConnected(id uuid.UUID) bool { return g.GW.IsConnected(id) }

// Do implements Agent.
func (g *GatewayAgent) Do(ctx context.Context, c Call, r Request) (Response, error) {
	if g.Codec == nil {
		return Response{}, fmt.Errorf("%w: no agent codec configured", ErrUnsupported)
	}
	set, err := g.Codec.Encode(r)
	if err != nil {
		return Response{}, err
	}
	by := c.RequestedBy
	if by == "" {
		by = g.RequestedBy
	}
	if by == "" {
		by = "system"
	}
	res, err := g.GW.Execute(ctx, gateway.Request{AgentID: c.ServerID, RequestedBy: by, AuditID: c.AuditID, Set: set})
	switch {
	case errors.Is(err, gateway.ErrNotConnected), errors.Is(err, gateway.ErrDisconnected):
		return Response{}, fmt.Errorf("%w: %w", ErrNotConnected, err)
	case errors.Is(err, gateway.ErrRejected):
		return Response{}, fmt.Errorf("%w: %s", ErrRejected, strings.TrimPrefix(err.Error(), gateway.ErrRejected.Error()+": "))
	case err != nil:
		return Response{}, err
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := truncate(res.GetError(), 1000)
		if msg == "" {
			msg = res.GetStatus().String()
		}
		return Response{}, fmt.Errorf("%w: %s", ErrRejected, msg)
	}
	out, err := g.Codec.Decode(r, res)
	if err != nil {
		return Response{}, fmt.Errorf("decode %s result: %w", r.Op, err)
	}
	for i := range out.Containers {
		out.Containers[i].FillComposeLabels()
	}
	out.Container.FillComposeLabels()
	out.Details.Container.FillComposeLabels()
	return out, nil
}
