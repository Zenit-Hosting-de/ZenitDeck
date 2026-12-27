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
	"sync/atomic"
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

// blockingSendStream blocks Send until released and asserts Send is never
// called concurrently.
type blockingSendStream struct {
	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
	done      chan struct{}
	doneOnce  sync.Once
	inSend    atomic.Int32
	overlap   atomic.Bool
	sends     atomic.Int32
}

func newBlockingSendStream() *blockingSendStream {
	return &blockingSendStream{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan struct{}),
	}
}

func (s *blockingSendStream) Send(*clusteragentv1.TunnelFrame) error {
	if s.inSend.Add(1) > 1 {
		s.overlap.Store(true)
	}
	defer s.inSend.Add(-1)
	s.sends.Add(1)
	s.enterOnce.Do(func() { close(s.entered) })
	<-s.release
	return io.EOF
}

func (s *blockingSendStream) Recv() (*clusteragentv1.TunnelFrame, error) {
	<-s.done
	return nil, io.EOF
}

func (s *blockingSendStream) close() {
	s.doneOnce.Do(func() { close(s.done) })
}

func TestConnCloseWithErrorBlockedWrite(t *testing.T) {
	s := newBlockingSendStream()
	defer s.close()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(s.release) }) }
	defer release()

	onCloseCalled := make(chan struct{})
	c := NewConn(s, "s1", Options{
		FrameBytes: 4,
		OnClose:    func() { close(onCloseCalled) },
	})
	c.closeTimeout = 50 * time.Millisecond

	writeDone := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("abcdefgh"))
		writeDone <- err
	}()
	<-s.entered

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- c.CloseWithError("shutting down")
	}()

	select {
	case <-onCloseCalled:
	case <-time.After(time.Second):
		t.Fatal("CloseWithError deadlocked waiting on blocked Write/Send")
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("CloseWithError err = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("CloseWithError did not return")
	}
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("read after close = %v, want ErrClosed", err)
	}
	// Release the blocked Send and verify no second Send (neither chunk 2 nor Close) runs.
	release()
	select {
	case <-writeDone:
	case <-time.After(time.Second):
		t.Fatal("Write did not exit after release")
	}
	if s.overlap.Load() {
		t.Fatal("concurrent Send detected")
	}
	if got := s.sends.Load(); got != 1 {
		t.Fatalf("sends = %d, want 1", got)
	}
}

func TestConnCloseWithErrorBlockedCloseSend(t *testing.T) {
	s := newBlockingSendStream()
	defer s.close()
	unblocked := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(s.release) }) }
	defer release()

	c := NewConn(s, "s1", Options{
		OnClose: func() {
			close(unblocked)
			release()
		},
	})
	c.closeTimeout = 50 * time.Millisecond

	closeDone := make(chan error, 1)
	go func() { closeDone <- c.CloseWithError("boom") }()
	<-s.entered

	select {
	case <-unblocked:
	case <-time.After(time.Second):
		t.Fatal("OnClose not called when Send(TunnelClose) blocked")
	}
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("CloseWithError did not return when Send(TunnelClose) blocked")
	}
	if s.overlap.Load() {
		t.Fatal("concurrent Send detected")
	}
	if _, err := c.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after close = %v, want ErrClosed", err)
	}
}

func TestConnDeadlineConcurrentSet(t *testing.T) {
	sa, sb := memPair()
	defer sa.end()
	c := NewConn(sb, "s1", Options{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 16)
		for i := 0; i < 50; i++ {
			_, err := c.Read(buf)
			if errors.Is(err, net.ErrClosed) {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			switch i % 3 {
			case 0:
				_ = c.SetReadDeadline(time.Now().Add(time.Millisecond))
			case 1:
				_ = c.SetReadDeadline(time.Now().Add(-time.Millisecond))
			case 2:
				_ = c.SetReadDeadline(time.Time{})
			}
		}
		_ = c.Close()
	}()
	wg.Wait()
}
