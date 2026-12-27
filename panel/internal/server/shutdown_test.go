package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
)

// TestDrainThenClose checks the shutdown order of App.Serve: the agent
// gateway is closed only after the job engine stopped, or once the bounded
// wait expired.
func TestDrainThenClose(t *testing.T) {
	tests := []struct {
		name      string
		stopAfter time.Duration // job engine stops after this (0 = never)
		timeout   time.Duration
		wantMin   time.Duration // closeFn not called before
		wantMax   time.Duration
	}{
		{name: "engine stops first", stopAfter: 50 * time.Millisecond, timeout: 5 * time.Second,
			wantMin: 50 * time.Millisecond, wantMax: 4 * time.Second},
		{name: "bounded wait expires", timeout: 100 * time.Millisecond,
			wantMin: 100 * time.Millisecond, wantMax: 4 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done := make(chan struct{})
			var engineStopped atomic.Bool
			if tt.stopAfter > 0 {
				go func() {
					time.Sleep(tt.stopAfter)
					engineStopped.Store(true)
					close(done)
				}()
			}
			start := time.Now()
			var closedAt time.Duration
			var stoppedBeforeClose bool
			drainThenClose(slog.New(slog.NewTextHandler(io.Discard, nil)), done, tt.timeout, func() {
				closedAt = time.Since(start)
				stoppedBeforeClose = engineStopped.Load()
			})
			if closedAt < tt.wantMin || closedAt > tt.wantMax {
				t.Fatalf("gateway closed after %s, want between %s and %s", closedAt, tt.wantMin, tt.wantMax)
			}
			if tt.stopAfter > 0 && !stoppedBeforeClose {
				t.Fatal("gateway closed before the job engine stopped")
			}
		})
	}
}

func TestOnceCloseListenerGracefulShutdown(t *testing.T) {
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &onceCloseListener{Listener: rawLn}

	inHandler := make(chan struct{})
	release := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inHandler)
		<-release
		w.WriteHeader(http.StatusOK)
	})}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()

	respCh := make(chan int, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			errCh <- err
			return
		}
		resp.Body.Close()
		respCh <- resp.StatusCode
	}()

	select {
	case <-inHandler:
	case <-time.After(3 * time.Second):
		t.Fatal("handler not entered")
	}

	// Closing the listener early stops new accepts while Shutdown stays graceful.
	if err := ln.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("listener still accepted connections after Close")
	}

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownDone <- srv.Shutdown(ctx)
	}()
	time.Sleep(30 * time.Millisecond)
	close(release)

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown err = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	select {
	case code := <-respCh:
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
	case err := <-errCh:
		t.Fatalf("in-flight request failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
}

func TestOpenPoolScrubsURL(t *testing.T) {
	const secret = "super-secret-db-pass-123"
	_, err := OpenPool(context.Background(), config.DBConfig{URL: "postgres://user:" + secret + "@bad host/db"})
	if err == nil {
		t.Fatal("expected parse error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked password: %v", err)
	}
}

func TestServeClosesListenersOnMissingListener(t *testing.T) {
	agentLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	telLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		agentLn.Close()
		t.Fatal(err)
	}
	app := &App{agentLn: agentLn, telemetryLn: telLn}
	if err := app.Serve(context.Background()); err == nil {
		t.Fatal("expected error when httpLn is nil")
	}
	if app.agentLn != nil || app.telemetryLn != nil {
		t.Fatal("listeners not cleared after close")
	}
	if _, err := agentLn.Accept(); err == nil {
		t.Fatal("agentLn still open")
	}
	if _, err := telLn.Accept(); err == nil {
		t.Fatal("telemetryLn still open")
	}
}

