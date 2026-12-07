// Package gameservers implements the action handler for gameservers (Phase 3
// step 3): the "gameservers" field of ActionEnvelope.action, and the
// GAMESERVER_CONSOLE data-stream handler.
//
// All operations require the local policy capability "gameservers". The
// stream-only operation (console attach) is verified like any action but
// fails when executed as a plain action.
package gameservers

import (
	"context"
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kind is the ActionEnvelope "action" field handled here.
const Kind = "gameservers"

// CapabilityGameservers is the policy capability of all gameserver actions
// (policy.gameservers). config has no constant for it yet; until
// config.Policy.Allows knows it, the policy denies it (fail closed).
const CapabilityGameservers = config.CapabilityGameservers

// ErrStreamOnly is returned when a console attach arrives as a plain action.
var ErrStreamOnly = errors.New("gameserver console attach is only valid as data stream authorization")

// Service is implemented by *gameservers.Service.
type Service interface {
	ValidateAction(a *agentv1.GameserverAction) error
	Install(ctx context.Context, in *agentv1.GameserverInstall, progress func(string)) (*agentv1.GameserverOperationResult, error)
	Update(ctx context.Context, in *agentv1.GameserverUpdate, progress func(string)) (*agentv1.GameserverOperationResult, error)
	Uninstall(ctx context.Context, in *agentv1.GameserverUninstall, progress func(string)) (*agentv1.GameserverOperationResult, error)
	Control(ctx context.Context, id, verb string) (*agentv1.GameserverInstance, error)
	Status(ctx context.Context, id string, players bool) (*agentv1.GameserverInstance, error)
	List(ctx context.Context, players bool) (*agentv1.GameserverInstanceList, error)
	Configure(ctx context.Context, in *agentv1.GameserverConfigure) (*agentv1.GameserverInstance, error)
	ConsoleCommand(ctx context.Context, id, command string) (*agentv1.GameserverConsoleResult, error)
	BuildInfo(ctx context.Context, id string) (*agentv1.GameserverBuildInfo, error)
	Console(ctx context.Context, a *agentv1.GameserverConsoleAttach, c gameservers.StreamConn, f gameservers.Follower) (int32, error)
}

var _ Service = (*gameservers.Service)(nil)

// Register adds the "gameservers" action handler to d.
func Register(d *actions.Dispatcher, svc Service) {
	d.Register(Kind, Handler{Svc: svc})
}

// Handler handles GameserverAction.
type Handler struct {
	Svc Service
}

// Capability implements actions.Handler.
func (Handler) Capability() config.Capability { return CapabilityGameservers }

// Validate implements actions.Handler.
func (h Handler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetGameservers()
	if a == nil {
		return errors.New("missing gameserver action")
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
	op := func(r *agentv1.GameserverOperationResult, err error) (*agentv1.ActionResult, error) {
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_GameserverOperation{GameserverOperation: r}})
	}
	inst := func(r *agentv1.GameserverInstance, err error) (*agentv1.ActionResult, error) {
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_GameserverInstance{GameserverInstance: r}})
	}
	switch o := env.GetGameservers().GetOp().(type) {
	case *agentv1.GameserverAction_Install:
		return op(s.Install(ctx, o.Install, msg))
	case *agentv1.GameserverAction_Update:
		return op(s.Update(ctx, o.Update, msg))
	case *agentv1.GameserverAction_Uninstall:
		return op(s.Uninstall(ctx, o.Uninstall, msg))
	case *agentv1.GameserverAction_Start:
		return inst(s.Control(ctx, o.Start.GetInstanceId(), "start"))
	case *agentv1.GameserverAction_Stop:
		return inst(s.Control(ctx, o.Stop.GetInstanceId(), "stop"))
	case *agentv1.GameserverAction_Restart:
		return inst(s.Control(ctx, o.Restart.GetInstanceId(), "restart"))
	case *agentv1.GameserverAction_Status:
		return inst(s.Status(ctx, o.Status.GetInstanceId(), o.Status.GetPlayers()))
	case *agentv1.GameserverAction_Configure:
		return inst(s.Configure(ctx, o.Configure))
	case *agentv1.GameserverAction_List:
		r, err := s.List(ctx, o.List.GetPlayers())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_GameserverInstances{GameserverInstances: r}})
	case *agentv1.GameserverAction_ConsoleCommand:
		r, err := s.ConsoleCommand(ctx, o.ConsoleCommand.GetInstanceId(), o.ConsoleCommand.GetCommand())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_GameserverConsole{GameserverConsole: r}})
	case *agentv1.GameserverAction_BuildInfo:
		r, err := s.BuildInfo(ctx, o.BuildInfo.GetInstanceId())
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_GameserverBuildInfo{GameserverBuildInfo: r}})
	case *agentv1.GameserverAction_Console:
		return nil, ErrStreamOnly
	}
	return nil, errors.New("gameserver action without operation")
}

func wrap(err error, res *agentv1.ActionResult) (*agentv1.ActionResult, error) {
	if err != nil {
		return nil, err
	}
	return res, nil
}

// RegisterStreams adds the GAMESERVER_CONSOLE stream handler to m under the
// given purpose (STREAM_PURPOSE_GAMESERVER_CONSOLE, assigned in streams.proto
// by the integrator). f follows the journal (*journal.Journal).
func RegisterStreams(m *streams.Manager, svc Service, f gameservers.Follower, consolePurpose agentv1.StreamPurpose) {
	m.Register(consolePurpose, ConsoleStreamHandler{Svc: svc, Journal: f})
}

// ConsoleStreamHandler serves GAMESERVER_CONSOLE: journal output as
// StreamData to the panel, StreamData lines from the panel are console
// commands.
type ConsoleStreamHandler struct {
	Svc     Service
	Journal gameservers.Follower
}

// Kind implements streams.Handler.
func (ConsoleStreamHandler) Kind() string { return Kind }

// Serve implements streams.Handler.
func (h ConsoleStreamHandler) Serve(ctx context.Context, env *agentv1.ActionEnvelope, s *streams.Stream) (int32, error) {
	return h.ServeConn(ctx, env, s)
}

// ServeConn is Serve on any gameservers.StreamConn (tests).
func (h ConsoleStreamHandler) ServeConn(ctx context.Context, env *agentv1.ActionEnvelope, c gameservers.StreamConn) (int32, error) {
	a := env.GetGameservers().GetConsole()
	if a == nil {
		return 1, errors.New("gameserver console stream requires a console authorization")
	}
	return h.Svc.Console(ctx, a, c, h.Journal)
}
