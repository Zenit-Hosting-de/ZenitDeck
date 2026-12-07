package tunnel

import (
	"context"
	"net"
	"sync"
)

// Listener is a net.Listener fed with already established connections
// (Deliver). The cluster agent serves its tunnels with one http.Server on it.
type Listener struct {
	ch        chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

// NewListener returns an open Listener.
func NewListener() *Listener {
	return &Listener{ch: make(chan net.Conn), done: make(chan struct{})}
}

// Deliver hands c to the next Accept. It fails with net.ErrClosed after Close.
func (l *Listener) Deliver(ctx context.Context, c net.Conn) error {
	select {
	case l.ch <- c:
		return nil
	case <-l.done:
		return net.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Accept implements net.Listener.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener.
func (l *Listener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

// Addr implements net.Listener.
func (l *Listener) Addr() net.Addr { return Addr("tunnel-listener") }
