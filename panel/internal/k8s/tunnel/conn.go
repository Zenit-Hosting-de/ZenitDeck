package tunnel

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// FrameBytes is the largest TunnelData payload the panel sends (the protocol
// allows at most 32 KiB per frame).
const FrameBytes = 32 << 10

// frameStream is the part of the gRPC server stream a Conn uses.
type frameStream interface {
	Send(*clusteragentv1.TunnelFrame) error
	Recv() (*clusteragentv1.TunnelFrame, error)
}

type writeReq struct {
	frame *clusteragentv1.TunnelFrame
	errCh chan error
}

// Conn is one open Kubernetes tunnel as a net.Conn: writes become TunnelData
// frames to the cluster agent, reads return the TunnelData the agent sends.
// The bytes are raw HTTP/1.1 (one request and its response; after "101
// Switching Protocols" the upgraded stream). The data comes from the cluster
// agent and is untrusted.
//
// Read deadlines are supported; a write deadline is checked before each frame
// (a Send blocked by gRPC flow control is ended by Close).
type Conn struct {
	stream   frameStream
	streamID string
	cluster  string

	frames   chan recvResult // filled by the receive pump, unbuffered
	pumpDone chan struct{}   // closed when the receive pump ended
	recvDone chan struct{}   // closed once pump will no longer call stream.Recv
	recvOnce sync.Once
	rmu      sync.Mutex // serializes Read
	rbuf     []byte     // rest of the current data frame
	rerr     error      // sticky read error (EOF after half close/close)

	writeCh   chan writeReq // serialized requests for the writer goroutine
	stopWrite chan struct{} // closed to exit writer without closing c.closed
	stopOnce  sync.Once
	writeDone chan struct{} // closed once writer will no longer call stream.Send

	wmu    sync.Mutex // serializes Write/CloseWrite callers and guards halfClosed
	closed chan struct{}
	once   sync.Once
	onEnd  func() // ends the RPC handler

	dmu           sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time
	deadlineCh    chan struct{} // closed and replaced when the read deadline changes
	halfClosed    bool
}

type recvResult struct {
	data []byte
	err  error
}

func newConn(stream frameStream, streamID, cluster string, onEnd func()) *Conn {
	c := &Conn{
		stream: stream, streamID: streamID, cluster: cluster,
		frames: make(chan recvResult), pumpDone: make(chan struct{}), recvDone: make(chan struct{}),
		writeCh: make(chan writeReq), stopWrite: make(chan struct{}), writeDone: make(chan struct{}),
		closed: make(chan struct{}), onEnd: onEnd,
		deadlineCh: make(chan struct{}),
	}
	go c.pump()
	go c.writer()
	return c
}

// errProtocol marks unexpected frames from the agent.
var errProtocol = errors.New("tunnel protocol error")

func (c *Conn) markRecvDone() { c.recvOnce.Do(func() { close(c.recvDone) }) }

func (c *Conn) stopIO() { c.stopOnce.Do(func() { close(c.stopWrite) }) }

// writer is the sole goroutine that calls stream.Send. When Close closes
// c.closed it sends a best-effort TunnelClose (unless stopWrite already ended
// stream I/O) and exits.
func (c *Conn) writer() {
	defer close(c.writeDone)
	for {
		select {
		case <-c.stopWrite:
			return
		case <-c.closed:
			c.sendCloseFrame()
			return
		default:
		}
		select {
		case req := <-c.writeCh:
			err := c.stream.Send(req.frame)
			req.errCh <- err
			if err != nil {
				return
			}
		case <-c.stopWrite:
			return
		case <-c.closed:
			c.sendCloseFrame()
			return
		}
	}
}

func (c *Conn) sendCloseFrame() {
	select {
	case <-c.stopWrite:
		return
	default:
	}
	_ = c.stream.Send(&clusteragentv1.TunnelFrame{
		StreamId: c.streamID,
		Frame:    &clusteragentv1.TunnelFrame_Close{Close: &clusteragentv1.TunnelClose{}},
	})
}

func (c *Conn) sendFrame(frame *clusteragentv1.TunnelFrame) error {
	req := writeReq{frame: frame, errCh: make(chan error, 1)}
	select {
	case <-c.closed:
		return net.ErrClosed
	case <-c.stopWrite:
		return net.ErrClosed
	case <-c.writeDone:
		return net.ErrClosed
	default:
	}
	select {
	case c.writeCh <- req:
	case <-c.closed:
		return net.ErrClosed
	case <-c.stopWrite:
		return net.ErrClosed
	case <-c.writeDone:
		return net.ErrClosed
	}
	select {
	case err := <-req.errCh:
		return err
	case <-c.closed:
		return net.ErrClosed
	case <-c.stopWrite:
		return net.ErrClosed
	case <-c.writeDone:
		select {
		case err := <-req.errCh:
			return err
		default:
			return net.ErrClosed
		}
	}
}

// pump receives frames and hands them to Read one at a time, which keeps gRPC
// flow control effective (the agent cannot make the panel buffer unbounded data).
func (c *Conn) pump() {
	defer close(c.pumpDone)
	defer c.markRecvDone()
	for {
		select {
		case <-c.closed:
			return
		default:
		}
		f, err := c.stream.Recv()
		var r recvResult
		switch {
		case err != nil:
			r.err = err
		case f.GetStreamId() != "" && f.GetStreamId() != c.streamID:
			r.err = errProtocol
		case f.GetData() != nil:
			r.data = f.GetData().GetData()
			if len(r.data) == 0 {
				continue
			}
		case f.GetHalfClose() != nil:
			r.err = io.EOF
		case f.GetClose() != nil:
			if msg := f.GetClose().GetError(); msg != "" {
				r.err = &RemoteError{Msg: clean(msg, 512)}
			} else {
				r.err = io.EOF
			}
		default:
			r.err = errProtocol
		}
		if r.err != nil {
			// Recv will not be called again; signal stream teardown now so
			// Gateway.Tunnel does not block while the reader drains frames.
			c.markRecvDone()
		}
		select {
		case c.frames <- r:
		case <-c.closed:
			return
		}
		if r.err != nil {
			return
		}
	}
}

// RemoteError is a TunnelClose error reported by the cluster agent.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return "cluster agent: " + e.Msg }

// Read implements net.Conn.
func (c *Conn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	if len(c.rbuf) > 0 {
		n := copy(p, c.rbuf)
		c.rbuf = c.rbuf[n:]
		return n, nil
	}
	if c.rerr != nil {
		return 0, c.rerr
	}
	for {
		c.dmu.Lock()
		dl, dch := c.readDeadline, c.deadlineCh
		c.dmu.Unlock()
		var t *time.Timer
		var timer <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			t = time.NewTimer(d)
			timer = t.C
		}
		select {
		case r := <-c.frames:
			if t != nil {
				t.Stop()
			}
			if r.err != nil {
				if errors.Is(r.err, io.EOF) {
					c.rerr = io.EOF
				} else {
					c.rerr = r.err
				}
				return 0, c.rerr
			}
			n := copy(p, r.data)
			c.rbuf = r.data[n:]
			return n, nil
		case <-c.closed:
			if t != nil {
				t.Stop()
			}
			return 0, net.ErrClosed
		case <-timer:
			return 0, os.ErrDeadlineExceeded
		case <-dch:
			if t != nil {
				t.Stop()
			}
			// deadline changed, re-evaluate
		}
	}
}

// Write implements net.Conn.
func (c *Conn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	n := 0
	for len(p) > 0 {
		select {
		case <-c.closed:
			return n, net.ErrClosed
		default:
		}
		if c.halfClosed {
			return n, errors.New("tunnel: write after CloseWrite")
		}
		c.dmu.Lock()
		dl := c.writeDeadline
		c.dmu.Unlock()
		if !dl.IsZero() && !time.Now().Before(dl) {
			return n, os.ErrDeadlineExceeded
		}
		chunk := p
		if len(chunk) > FrameBytes {
			chunk = chunk[:FrameBytes]
		}
		buf := append([]byte(nil), chunk...)
		if err := c.sendFrame(&clusteragentv1.TunnelFrame{StreamId: c.streamID,
			Frame: &clusteragentv1.TunnelFrame_Data{Data: &clusteragentv1.TunnelData{Data: buf}}}); err != nil {
			return n, err
		}
		n += len(chunk)
		p = p[len(chunk):]
	}
	return n, nil
}

// CloseWrite tells the agent that the panel sends no more data (TCP FIN).
func (c *Conn) CloseWrite() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.halfClosed {
		return nil
	}
	select {
	case <-c.closed:
		return net.ErrClosed
	case <-c.stopWrite:
		return net.ErrClosed
	default:
	}
	c.halfClosed = true
	return c.sendFrame(&clusteragentv1.TunnelFrame{StreamId: c.streamID,
		Frame: &clusteragentv1.TunnelFrame_HalfClose{HalfClose: &clusteragentv1.TunnelHalfClose{}}})
}

// Close ends the tunnel in both directions.
func (c *Conn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		if c.onEnd != nil {
			c.onEnd()
		}
	})
	return nil
}

// Done is closed when the tunnel was closed by the panel.
func (c *Conn) Done() <-chan struct{} { return c.closed }

// StreamID returns the tunnel stream id.
func (c *Conn) StreamID() string { return c.streamID }

// Addr is the pseudo address of a tunnel.
type Addr struct{ Cluster, Stream string }

// Network implements net.Addr.
func (a Addr) Network() string { return "zenitdeck-tunnel" }

func (a Addr) String() string {
	if a.Stream == "" {
		return "cluster-" + a.Cluster
	}
	return "cluster-" + a.Cluster + "/" + a.Stream
}

// LocalAddr implements net.Conn.
func (c *Conn) LocalAddr() net.Addr { return Addr{Cluster: c.cluster, Stream: c.streamID} }

// RemoteAddr implements net.Conn.
func (c *Conn) RemoteAddr() net.Addr { return Addr{Cluster: c.cluster} }

// SetDeadline implements net.Conn.
func (c *Conn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

// SetReadDeadline implements net.Conn.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.dmu.Lock()
	c.readDeadline = t
	close(c.deadlineCh)
	c.deadlineCh = make(chan struct{})
	c.dmu.Unlock()
	return nil
}

// SetWriteDeadline implements net.Conn.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.dmu.Lock()
	c.writeDeadline = t
	c.dmu.Unlock()
	return nil
}

var _ net.Conn = (*Conn)(nil)
