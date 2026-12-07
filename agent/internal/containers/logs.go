package containers

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// maxChunk is the largest data chunk sent per stream frame.
const maxChunk = 32 << 10

// Logs streams container logs to emit (one call per chunk, at most 32 KiB)
// until the logs end (follow = false), the container stops, or ctx is
// canceled. stdout and stderr are merged.
func (s *Service) Logs(ctx context.Context, l *agentv1.ContainerLogs, emit func([]byte) error) error {
	if err := ValidateLogs(l); err != nil {
		return err
	}
	ictx, cancel := s.reqCtx(ctx)
	ci, err := s.inspectRaw(ictx, l.GetId())
	cancel()
	if err != nil {
		return err
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}}
	if l.GetFollow() {
		q.Set("follow", "1")
	}
	if l.GetTail() > 0 {
		q.Set("tail", fmt.Sprint(l.GetTail()))
	} else {
		q.Set("tail", "all")
	}
	if l.GetSince() != nil {
		q.Set("since", fmt.Sprintf("%d.%09d", l.GetSince().GetSeconds(), l.GetSince().GetNanos()))
	}
	if l.GetTimestamps() {
		q.Set("timestamps", "1")
	}
	body, _, err := s.engine.stream(ctx, "GET", "/containers/"+url.PathEscape(ci.ID)+"/logs", q)
	if err != nil {
		return err
	}
	defer body.Close()
	go func() { <-ctx.Done(); body.Close() }()
	if ci.Config.Tty {
		err = copyChunks(body, emit)
	} else {
		err = Demux(body, func(_ byte, p []byte) error { return emitChunks(p, emit) })
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func copyChunks(r io.Reader, emit func([]byte) error) error {
	buf := make([]byte, maxChunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if e := emit(append([]byte(nil), buf[:n]...)); e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func emitChunks(p []byte, emit func([]byte) error) error {
	for len(p) > 0 {
		n := min(len(p), maxChunk)
		if err := emit(append([]byte(nil), p[:n]...)); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// maxFrame bounds one multiplexed frame (the engine sends small frames).
const maxFrame = 16 << 20

// Demux reads the engine's multiplexed stdout/stderr stream (8-byte header:
// stream type, 3 zero bytes, big-endian uint32 length) and calls fn per
// frame. A clean EOF between frames returns nil.
func Demux(r io.Reader, fn func(stream byte, p []byte) error) error {
	var hdr [8]byte
	buf := make([]byte, 0, maxChunk)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		n := binary.BigEndian.Uint32(hdr[4:])
		if n > maxFrame {
			return fmt.Errorf("multiplexed frame too large (%d bytes)", n)
		}
		if int(n) > cap(buf) {
			buf = make([]byte, n)
		}
		buf = buf[:n]
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		if err := fn(hdr[0], buf); err != nil {
			return err
		}
	}
}
