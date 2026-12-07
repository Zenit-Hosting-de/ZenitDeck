package containers

import (
	"context"
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Stream kinds. Both are authorized by a "containers" action whose op is
// logs (CONTAINER_LOGS) or exec (CONTAINER_EXEC); the StreamPurpose enum
// values are assigned in streams.proto by the integrator and passed to
// RegisterStreams.

// RegisterStreams adds the container-logs and container-exec stream
// handlers to m under the given purposes (STREAM_PURPOSE_CONTAINER_LOGS,
// STREAM_PURPOSE_CONTAINER_EXEC).
func RegisterStreams(m *streams.Manager, svc Service, logsPurpose, execPurpose agentv1.StreamPurpose) {
	m.Register(logsPurpose, LogsStreamHandler{Svc: svc})
	m.Register(execPurpose, ExecStreamHandler{Svc: svc})
}

// LogsStreamHandler serves CONTAINER_LOGS: every StreamData frame carries
// raw log bytes (stdout and stderr merged).
type LogsStreamHandler struct{ Svc Service }

// Kind implements streams.Handler.
func (LogsStreamHandler) Kind() string { return Kind }

// Serve implements streams.Handler.
func (h LogsStreamHandler) Serve(ctx context.Context, env *agentv1.ActionEnvelope, s *streams.Stream) (int32, error) {
	return h.ServeConn(ctx, env, s)
}

// ServeConn is Serve on any containers.StreamConn (tests).
func (h LogsStreamHandler) ServeConn(ctx context.Context, env *agentv1.ActionEnvelope, c containers.StreamConn) (int32, error) {
	l := env.GetContainers().GetLogs()
	if l == nil {
		return 1, errors.New("container logs stream requires a logs authorization")
	}
	err := h.Svc.Logs(ctx, l, func(p []byte) error {
		return c.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: p}}})
	})
	if ctx.Err() != nil {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// ExecStreamHandler serves CONTAINER_EXEC: StreamData in both directions,
// StreamResize for TTY sessions; StreamClose carries the exit code.
type ExecStreamHandler struct{ Svc Service }

// Kind implements streams.Handler.
func (ExecStreamHandler) Kind() string { return Kind }

// Serve implements streams.Handler.
func (h ExecStreamHandler) Serve(ctx context.Context, env *agentv1.ActionEnvelope, s *streams.Stream) (int32, error) {
	return h.ServeConn(ctx, env, s)
}

// ServeConn is Serve on any containers.StreamConn (tests).
func (h ExecStreamHandler) ServeConn(ctx context.Context, env *agentv1.ActionEnvelope, c containers.StreamConn) (int32, error) {
	e := env.GetContainers().GetExec()
	if e == nil {
		return 1, errors.New("container exec stream requires an exec authorization")
	}
	code, err := h.Svc.Exec(ctx, e, c)
	if ctx.Err() != nil {
		return code, nil
	}
	return code, err
}
