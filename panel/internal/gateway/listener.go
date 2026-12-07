package gateway

import (
	"net"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// limitListener caps the number of open connections of the agent listener
// (agent.max_connections). Accept waits while the limit is reached, so excess
// peers queue in the kernel backlog instead of consuming handshakes,
// goroutines and memory. Unauthenticated peers count as well: together with
// the handshake timeout (agent.handshake_timeout) this bounds what clients
// without a valid certificate can hold.
type limitListener struct {
	net.Listener
	sem   chan struct{}
	open  prometheus.Gauge
	done  chan struct{}
	close sync.Once
}

// LimitListener wraps l so that at most limit connections are open at once.
// open (may be nil) tracks the number of open connections. limit <= 0 means
// no limit.
func LimitListener(l net.Listener, limit int, open prometheus.Gauge) net.Listener {
	if limit <= 0 {
		return &limitListener{Listener: l, open: open, done: make(chan struct{})}
	}
	return &limitListener{Listener: l, sem: make(chan struct{}, limit), open: open, done: make(chan struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
	if l.sem != nil {
		select {
		case l.sem <- struct{}{}:
		case <-l.done:
			return nil, net.ErrClosed
		}
	}
	c, err := l.Listener.Accept()
	if err != nil {
		if l.sem != nil {
			<-l.sem
		}
		return nil, err
	}
	if l.open != nil {
		l.open.Inc()
	}
	return &limitConn{Conn: c, release: func() {
		if l.sem != nil {
			<-l.sem
		}
		if l.open != nil {
			l.open.Dec()
		}
	}}, nil
}

func (l *limitListener) Close() error {
	l.close.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
