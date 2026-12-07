package tunnel

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// memStream is one end of an in-memory bidirectional frame stream.
type memStream struct {
	in   chan *clusteragentv1.TunnelFrame
	out  chan *clusteragentv1.TunnelFrame
	once *sync.Once
	done chan struct{}
}

func memPair() (*memStream, *memStream) {
	a2b, b2a := make(chan *clusteragentv1.TunnelFrame, 64), make(chan *clusteragentv1.TunnelFrame, 64)
	once, done := &sync.Once{}, make(chan struct{})
	return &memStream{in: b2a, out: a2b, once: once, done: done}, &memStream{in: a2b, out: b2a, once: once, done: done}
}

func (m *memStream) Send(f *clusteragentv1.TunnelFrame) error {
	select {
	case m.out <- f:
		return nil
	case <-m.done:
		return io.EOF
	}
}

func (m *memStream) Recv() (*clusteragentv1.TunnelFrame, error) {
	select {
	case f := <-m.in:
		return f, nil
	case <-m.done:
		return nil, io.EOF
	}
}

func (m *memStream) end() { m.once.Do(func() { close(m.done) }) }

func TestConnFrames(t *testing.T) {
	tests := []struct {
		name       string
		frameBytes int
		payload    string
	}{
		{"small", 0, "hello"},
		{"split into frames", 4, "0123456789abcdef"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sa, sb := memPair()
			defer sa.end()
			a := NewConn(sa, "s1", Options{FrameBytes: tt.frameBytes})
			b := NewConn(sb, "s1", Options{})
			go func() {
				_, _ = a.Write([]byte(tt.payload))
				_ = a.CloseWrite()
			}()
			got, err := io.ReadAll(b)
			if err != nil || string(got) != tt.payload {
				t.Fatalf("got %q, %v", got, err)
			}
			if _, err := a.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("write after CloseWrite: %v", err)
			}
			// The other direction still works after a half close.
			go func() { _, _ = b.Write([]byte("reply")); _ = b.Close() }()
			got, err = io.ReadAll(a)
			if err != nil || string(got) != "reply" {
				t.Fatalf("reply %q, %v", got, err)
			}
		})
	}
}

func TestConnCloseWithError(t *testing.T) {
	sa, sb := memPair()
	defer sa.end()
	closed := make(chan struct{})
	a := NewConn(sa, "s1", Options{OnClose: func() { close(closed) }})
	b := NewConn(sb, "s1", Options{})
	_ = a.CloseWithError("boom")
	<-closed
	_, err := b.Read(make([]byte, 1))
	if !errors.Is(err, ErrRemoteClosed) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if _, err := a.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("read after close: %v", err)
	}
}

func TestConnRejectsForeignAndOversizedFrames(t *testing.T) {
	tests := []struct {
		name  string
		frame *clusteragentv1.TunnelFrame
	}{
		{"other stream", &clusteragentv1.TunnelFrame{StreamId: "s2", Frame: &clusteragentv1.TunnelFrame_Data{Data: &clusteragentv1.TunnelData{Data: []byte("x")}}}},
		{"too large", &clusteragentv1.TunnelFrame{StreamId: "s1", Frame: &clusteragentv1.TunnelFrame_Data{Data: &clusteragentv1.TunnelData{Data: make([]byte, 5000)}}}},
		{"empty frame", &clusteragentv1.TunnelFrame{StreamId: "s1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sa, sb := memPair()
			defer sa.end()
			b := NewConn(sb, "s1", Options{FrameBytes: 1024})
			_ = sa.Send(tt.frame)
			if _, err := io.ReadAll(b); err == nil {
				t.Fatal("frame accepted")
			}
		})
	}
}

func TestConnReadDeadline(t *testing.T) {
	sa, sb := memPair()
	defer sa.end()
	b := NewConn(sb, "s1", Options{})
	_ = b.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, err := b.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	_ = b.SetReadDeadline(time.Time{})
	a := NewConn(sa, "s1", Options{})
	go func() { _, _ = a.Write([]byte("z")) }()
	buf := make([]byte, 1)
	if n, err := b.Read(buf); n != 1 || err != nil {
		t.Fatalf("read after reset: %d %v", n, err)
	}
}

// TestHTTPOverTunnel serves one HTTP/1.1 request over a tunnel with net/http
// on both ends, as the cluster agent and the panel do.
func TestHTTPOverTunnel(t *testing.T) {
	sa, sb := memPair()
	defer sa.end()
	ln := NewListener()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write([]byte(r.Method + " " + r.URL.Path + " " + string(body)))
	})}
	srv.SetKeepAlivesEnabled(false)
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	if err := ln.Deliver(context.Background(), NewConn(sb, "s1", Options{})); err != nil {
		t.Fatal(err)
	}
	client := NewConn(sa, "s1", Options{})
	req, _ := http.NewRequest(http.MethodPost, "http://cluster/api/v1/pods", strings.NewReader("payload"))
	if err := req.Write(client); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "POST /api/v1/pods payload" {
		t.Fatalf("body %q", body)
	}
	_ = ln.Close()
	if err := ln.Deliver(context.Background(), client); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("deliver after close: %v", err)
	}
}
