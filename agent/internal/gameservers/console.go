package gameservers

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// StreamConn is the agent end of a data stream (*streams.Stream).
type StreamConn interface {
	Send(*agentv1.StreamFrame) error
	Incoming() <-chan *agentv1.StreamFrame
}

// Follower follows the journal (*journal.Journal).
type Follower interface {
	Follow(ctx context.Context, f *agentv1.JournalFollow, emit journal.EmitFunc) error
}

// maxConsoleLine bounds one input line from the panel.
const maxConsoleInput = 8 << 10

// Console serves a GAMESERVER_CONSOLE stream: the unit's journal is sent as
// StreamData (one line per entry), every complete input line is executed as
// a console command (validated like GameserverConsoleCommand) and its RCON
// response is echoed. Games without a console only stream output.
func (s *Service) Console(ctx context.Context, a *agentv1.GameserverConsoleAttach, c StreamConn, f Follower) (int32, error) {
	id := a.GetInstanceId()
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return 1, err
	}
	if a.GetTailLines() > 1000 {
		return 1, errors.New("tail_lines must be at most 1000")
	}
	if f == nil {
		return 1, errors.New("journal follower not configured")
	}
	unit, interactive, err := s.ConsoleTarget(id)
	if err != nil {
		return 1, err
	}
	tail := a.GetTailLines()
	if tail == 0 {
		tail = uint32(s.cfg.ConsoleTail)
	}
	var sendMu sync.Mutex
	send := func(p []byte) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return c.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: p}}})
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		var buf []byte
		warned := false
		for {
			select {
			case <-ctx.Done():
				return
			case fr, ok := <-c.Incoming():
				if !ok {
					return
				}
				d := fr.GetData()
				if d == nil {
					continue
				}
				if !interactive {
					if !warned {
						warned = true
						_ = send([]byte("[zenitdeck] this game has no remote console; input is ignored\n"))
					}
					continue
				}
				buf = append(buf, d.GetData()...)
				if len(buf) > maxConsoleInput {
					buf = nil
					_ = send([]byte("[zenitdeck] input line too long, discarded\n"))
					continue
				}
				for {
					i := bytes.IndexAny(buf, "\r\n")
					if i < 0 {
						break
					}
					line := strings.TrimSpace(string(buf[:i]))
					buf = buf[i+1:]
					if line == "" {
						continue
					}
					s.consoleLine(ctx, id, line, send)
				}
			}
		}
	}()

	err = f.Follow(ctx, &agentv1.JournalFollow{Unit: unit, Backlog: tail}, func(b *agentv1.JournalEntries) error {
		var out bytes.Buffer
		for _, e := range b.GetEntries() {
			out.WriteString(e.GetMessage())
			out.WriteByte('\n')
		}
		if b.GetDropped() > 0 {
			out.WriteString("[zenitdeck] output rate limited, lines dropped\n")
		}
		if out.Len() == 0 {
			return nil
		}
		return send(out.Bytes())
	})
	if ctx.Err() != nil {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func (s *Service) consoleLine(ctx context.Context, id, line string, send func([]byte) error) {
	_ = send([]byte("> " + line + "\n"))
	res, err := s.ConsoleCommand(ctx, id, line)
	switch {
	case err != nil:
		_ = send([]byte("[zenitdeck] " + strings.ReplaceAll(err.Error(), "\n", " ") + "\n"))
	case res.GetOutput() != "":
		out := res.GetOutput()
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		_ = send([]byte(out))
	}
	s.o.Log.Info("gameserver console command", "instance", id, "bytes", len(line))
}
