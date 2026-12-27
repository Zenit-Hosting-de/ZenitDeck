// Package tunnel adapts a K8S_TUNNEL stream (zenitdeck.clusteragent.v1
// TunnelFrame, docs/ARCHITECTURE.md 5.1) to a net.Conn, so that both ends can
// use the standard library HTTP/1.1 implementation: the cluster agent serves
// the stream with net/http + httputil.ReverseProxy, the panel dials it from
// an http.Transport used by client-go.
//
// TunnelData frames carry raw bytes (the HTTP request, the response, and after
// "101 Switching Protocols" the upgraded SPDY/WebSocket stream). CloseWrite
// sends TunnelHalfClose (the peer reads io.EOF), Close sends TunnelClose and
// ends both directions.
//
// The package is shared by the cluster agent and the panel; it depends only
// on the generated protocol code.
package tunnel

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// DefaultFrameBytes is the default maximum payload of one TunnelData frame.
const DefaultFrameBytes = 32 << 10

// defaultCloseSendTimeout bounds how long CloseWithError waits for sendMu and
// a best-effort TunnelClose frame before closing done and invoking OnClose.
const defaultCloseSendTimeout = 200 * time.Millisecond

// Stream is the common subset of the gRPC client and server streams of
// ClusterAgentGatewayService.Tunnel.
type Stream interface {
	Send(*clusteragentv1.TunnelFrame) error
	Recv() (*clusteragentv1.TunnelFrame, error)
}

// ErrRemoteClosed is returned by Read when the peer ended the tunnel with an error.
var ErrRemoteClosed = errors.New("tunnel closed by peer")

// Options configures a Conn.
type Options struct {
	// FrameBytes bounds the payload of one data frame (default DefaultFrameBytes).
	FrameBytes int
	// MaxRecvFrameBytes rejects larger incoming data frames (default 4*FrameBytes).
	MaxRecvFrameBytes int
	// OnClose is called once after Close (e.g. CloseSend / context cancel).
	OnClose func()
	// LocalAddr and RemoteAddr are reported by the Conn (informational).
	LocalAddr, RemoteAddr net.Addr
}

// Conn is a net.Conn over a tunnel stream. It is safe for one concurrent
// reader and multiple writers.
type Conn struct {
	s        Stream
	streamID string
	opts     Options

	data     chan []byte   // filled by the receive loop; closed at EOF
	done     chan struct{} // closed by Close
	recvDone chan struct{} // closed when the receive loop ended
	pending  []byte

	errMu   sync.Mutex
	recvErr error // error to return after data is drained (nil = io.EOF)

	sendMu       sync.Mutex
	writeClosed  bool
	closing      atomic.Bool
	closeOnce    sync.Once
	closeTimeout time.Duration

	readDeadline deadline
}

// Addr is a simple net.Addr.
type Addr string

// Network implements net.Addr.
func (a Addr) Network() string { return "zenitdeck-tunnel" }
func (a Addr) String() string  { return string(a) }

// NewConn wraps s. Frames of other streams than streamID are rejected;
// TunnelHello frames are ignored. The receive loop starts immediately.
func NewConn(s Stream, streamID string, opts Options) *Conn {
	if opts.FrameBytes <= 0 {
		opts.FrameBytes = DefaultFrameBytes
	}
	if opts.MaxRecvFrameBytes <= 0 {
		opts.MaxRecvFrameBytes = 4 * opts.FrameBytes
	}
	if opts.LocalAddr == nil {
		opts.LocalAddr = Addr("tunnel/" + streamID)
	}
	if opts.RemoteAddr == nil {
		opts.RemoteAddr = Addr("tunnel/" + streamID)
	}
	c := &Conn{
		s: s, streamID: streamID, opts: opts,
		data: make(chan []byte, 8), done: make(chan struct{}), recvDone: make(chan struct{}),
		closeTimeout: defaultCloseSendTimeout,
		readDeadline: makeDeadline(),
	}
	go c.recvLoop()
	return c
}

// StreamID returns the id of the tunnel.
func (c *Conn) StreamID() string { return c.streamID }

// RecvDone is closed when the peer finished sending (or the stream broke).
func (c *Conn) RecvDone() <-chan struct{} { return c.recvDone }

func (c *Conn) recvLoop() {
	defer close(c.recvDone)
	defer close(c.data)
	for {
		f, err := c.s.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.setRecvErr(err)
			}
			return
		}
		if f.GetStreamId() != "" && f.GetStreamId() != c.streamID {
			c.setRecvErr(errors.New("tunnel frame for another stream"))
			return
		}
		switch fr := f.GetFrame().(type) {
		case *clusteragentv1.TunnelFrame_Hello:
			// The agent's first frame; nothing to deliver.
		case *clusteragentv1.TunnelFrame_Data:
			b := fr.Data.GetData()
			if len(b) > c.opts.MaxRecvFrameBytes {
				c.setRecvErr(errors.New("tunnel data frame too large"))
				return
			}
			if len(b) == 0 {
				continue
			}
			select {
			case c.data <- b:
			case <-c.done:
				return
			}
		case *clusteragentv1.TunnelFrame_HalfClose:
			return
		case *clusteragentv1.TunnelFrame_Close:
			if msg := fr.Close.GetError(); msg != "" {
				c.setRecvErr(errors.Join(ErrRemoteClosed, errors.New(msg)))
			}
			return
		default:
			c.setRecvErr(errors.New("unexpected tunnel frame"))
			return
		}
	}
}

func (c *Conn) setRecvErr(err error) {
	c.errMu.Lock()
	c.recvErr = err
	c.errMu.Unlock()
}

func (c *Conn) eofErr() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if c.recvErr != nil {
		return c.recvErr
	}
	return io.EOF
}

// Read implements net.Conn.
func (c *Conn) Read(p []byte) (int, error) {
	if len(c.pending) == 0 {
		select {
		case <-c.done:
			return 0, net.ErrClosed
		default:
		}
		select {
		case b, ok := <-c.data:
			if !ok {
				return 0, c.eofErr()
			}
			c.pending = b
		case <-c.done:
			return 0, net.ErrClosed
		case <-c.readDeadline.wait():
			return 0, os.ErrDeadlineExceeded
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// Write implements net.Conn. Data is split into frames of at most FrameBytes.
func (c *Conn) Write(p []byte) (int, error) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.writeClosed || c.closing.Load() {
		return 0, net.ErrClosed
	}
	n := 0
	for len(p) > 0 {
		if c.closing.Load() {
			return n, net.ErrClosed
		}
		chunk := p
		if len(chunk) > c.opts.FrameBytes {
			chunk = chunk[:c.opts.FrameBytes]
		}
		err := c.s.Send(&clusteragentv1.TunnelFrame{
			StreamId: c.streamID,
			Frame:    &clusteragentv1.TunnelFrame_Data{Data: &clusteragentv1.TunnelData{Data: append([]byte(nil), chunk...)}},
		})
		if err != nil {
			return n, err
		}
		n += len(chunk)
		p = p[len(chunk):]
	}
	return n, nil
}

// CloseWrite sends TunnelHalfClose; further writes fail.
func (c *Conn) CloseWrite() error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closing.Load() {
		return net.ErrClosed
	}
	if c.writeClosed {
		return nil
	}
	c.writeClosed = true
	return c.s.Send(&clusteragentv1.TunnelFrame{
		StreamId: c.streamID,
		Frame:    &clusteragentv1.TunnelFrame_HalfClose{HalfClose: &clusteragentv1.TunnelHalfClose{}},
	})
}

// Close sends TunnelClose (unless CloseWrite was already called) and ends
// the Conn. It is idempotent.
func (c *Conn) Close() error { return c.CloseWithError("") }

// CloseWithError closes the Conn and reports msg to the peer.
func (c *Conn) CloseWithError(msg string) error {
	var err error
	c.closeOnce.Do(func() {
		c.closing.Store(true)
		err = c.sendCloseFrame(msg)
		c.readDeadline.stop()
		close(c.done)
		if c.opts.OnClose != nil {
			c.opts.OnClose()
		}
	})
	return err
}

func (c *Conn) sendCloseFrame(msg string) error {
	// Wait up to closeSendTimeout for sendMu and a best-effort TunnelClose
	// frame. If a writer or Send is blocked (e.g. HTTP/2 flow control),
	// proceed to close done and invoke OnClose so shutdown never deadlocks.
	var state atomic.Int32 // 0 = pending, 1 = sending/finished, 2 = timed out
	done := make(chan error, 1)
	go func() {
		c.sendMu.Lock()
		var err error
		sent := false
		func() {
			defer c.sendMu.Unlock()
			if !state.CompareAndSwap(0, 1) {
				c.writeClosed = true
				return
			}
			needSend := !c.writeClosed || msg != ""
			c.writeClosed = true
			sent = true
			if !needSend {
				return
			}
			err = c.s.Send(&clusteragentv1.TunnelFrame{
				StreamId: c.streamID,
				Frame:    &clusteragentv1.TunnelFrame_Close{Close: &clusteragentv1.TunnelClose{Error: msg}},
			})
		}()
		if sent {
			done <- err
		}
	}()
	t := time.NewTimer(c.closeTimeout)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		state.CompareAndSwap(0, 2)
		return nil
	}
}

// LocalAddr implements net.Conn.
func (c *Conn) LocalAddr() net.Addr { return c.opts.LocalAddr }

// RemoteAddr implements net.Conn.
func (c *Conn) RemoteAddr() net.Addr { return c.opts.RemoteAddr }

// SetDeadline implements net.Conn (only the read deadline is enforced).
func (c *Conn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

// SetReadDeadline implements net.Conn.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.readDeadline.set(t)
	return nil
}

// SetWriteDeadline implements net.Conn. Writes are bounded by the stream's
// flow control and context instead; the deadline is accepted and ignored.
func (c *Conn) SetWriteDeadline(time.Time) error { return nil }

// deadline is a resettable timer whose wait channel is closed when it passes
// (same approach as net.Pipe).
type deadline struct {
	mu     sync.Mutex
	timer  *time.Timer
	cancel chan struct{}
}

func makeDeadline() deadline { return deadline{cancel: make(chan struct{})} }

func (d *deadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil && !d.timer.Stop() {
		<-d.cancel // wait for the timer callback to close cancel
	}
	d.timer = nil
	closed := isClosed(d.cancel)
	if t.IsZero() {
		if closed {
			d.cancel = make(chan struct{})
		}
		return
	}
	if dur := time.Until(t); dur > 0 {
		if closed {
			d.cancel = make(chan struct{})
		}
		cancel := d.cancel
		d.timer = time.AfterFunc(dur, func() { close(cancel) })
		return
	}
	if !closed {
		close(d.cancel)
	}
}

func (d *deadline) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil && !d.timer.Stop() {
		<-d.cancel
	}
	d.timer = nil
}

func (d *deadline) wait() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cancel
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

var _ net.Conn = (*Conn)(nil)
