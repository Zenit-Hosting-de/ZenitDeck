package containers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sync"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// StreamConn is the agent end of a data stream (*streams.Stream).
type StreamConn interface {
	Send(*agentv1.StreamFrame) error
	Incoming() <-chan *agentv1.StreamFrame
}

// Exec runs an interactive exec session in a container and bridges it to
// c: StreamData from the panel goes to stdin, output goes back as
// StreamData, StreamResize resizes the TTY. It returns the exit code of the
// command. Protected containers are refused.
func (s *Service) Exec(ctx context.Context, e *agentv1.ContainerExec, c StreamConn) (int32, error) {
	if err := ValidateExec(e); err != nil {
		return 1, err
	}
	ictx, cancel := s.reqCtx(ctx)
	ci, err := s.checkNotProtected(ictx, e.GetId())
	if err != nil {
		cancel()
		return 1, err
	}
	create := map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true,
		"Tty": e.GetTty(), "Cmd": e.GetCmd(),
	}
	if e.GetUser() != "" {
		create["User"] = e.GetUser()
	}
	if e.GetWorkdir() != "" {
		create["WorkingDir"] = e.GetWorkdir()
	}
	if e.GetTty() && e.GetCols() > 0 && e.GetRows() > 0 {
		create["ConsoleSize"] = []uint32{e.GetRows(), e.GetCols()}
	}
	var created struct {
		ID string `json:"Id"`
	}
	err = s.engine.callJSON(ictx, "POST", "/containers/"+url.PathEscape(ci.ID)+"/exec", nil, create, &created)
	cancel()
	if err != nil {
		return 1, err
	}
	if ValidateContainerID(created.ID) != nil {
		return 1, errors.New("engine returned an invalid exec id")
	}
	execPath := "/exec/" + url.PathEscape(created.ID)

	start := map[string]any{"Detach": false, "Tty": e.GetTty()}
	sctx, scancel := s.reqCtx(ctx)
	conn, err := s.engine.hijack(sctx, execPath+"/start", start)
	scancel()
	if err != nil {
		return 1, err
	}
	var closeOnce sync.Once
	closeConn := func() { closeOnce.Do(func() { conn.Close() }) }
	defer closeConn()
	go func() { <-ctx.Done(); closeConn() }()

	s.log.Info("container exec started", "container", ci.ID[:min(12, len(ci.ID))], "tty", e.GetTty())

	if e.GetTty() && e.GetCols() > 0 && e.GetRows() > 0 {
		s.resizeExec(ctx, execPath, e.GetCols(), e.GetRows())
	}

	// Input: panel -> container.
	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		for {
			select {
			case <-ctx.Done():
				return
			case f, ok := <-c.Incoming():
				if !ok {
					if cw, ok := conn.(interface{ CloseWrite() error }); ok {
						_ = cw.CloseWrite()
					}
					return
				}
				switch fr := f.GetFrame().(type) {
				case *agentv1.StreamFrame_Data:
					if _, err := conn.Write(fr.Data.GetData()); err != nil {
						return
					}
				case *agentv1.StreamFrame_Resize:
					if e.GetTty() {
						s.resizeExec(ctx, execPath, fr.Resize.GetCols(), fr.Resize.GetRows())
					}
				}
			}
		}
	}()

	// Output: container -> panel.
	send := func(p []byte) error {
		return c.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: p}}})
	}
	if e.GetTty() {
		err = copyChunks(conn, send)
	} else {
		err = Demux(conn, func(_ byte, p []byte) error { return emitChunks(p, send) })
	}
	closeConn()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 1, err
	}
	return s.execExitCode(ctx, execPath)
}

func (s *Service) resizeExec(ctx context.Context, execPath string, cols, rows uint32) {
	if cols == 0 || rows == 0 || cols > 1000 || rows > 1000 {
		return
	}
	rctx, cancel := s.reqCtx(ctx)
	defer cancel()
	q := url.Values{"h": {fmt.Sprint(rows)}, "w": {fmt.Sprint(cols)}}
	if err := s.engine.callJSON(rctx, "POST", execPath+"/resize", q, nil, nil); err != nil {
		s.log.Debug("exec resize failed", "err", err)
	}
}

// execExitCode waits briefly for the exec process to be reported as ended.
func (s *Service) execExitCode(ctx context.Context, execPath string) (int32, error) {
	rctx, cancel := s.reqCtx(ctx)
	defer cancel()
	for i := 0; ; i++ {
		var st struct {
			Running  bool   `json:"Running"`
			ExitCode *int32 `json:"ExitCode"`
		}
		if err := s.engine.getJSON(rctx, execPath+"/json", nil, &st); err != nil {
			return 1, err
		}
		if !st.Running && st.ExitCode != nil {
			return *st.ExitCode, nil
		}
		if i >= 20 {
			return 1, errors.New("exec process still running after its output ended")
		}
		select {
		case <-rctx.Done():
			return 1, rctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
