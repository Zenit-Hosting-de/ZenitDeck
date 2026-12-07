package auth

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// fakeSessions accepts one token until it is revoked.
type fakeSessions struct {
	mu      sync.Mutex
	p       Principal
	revoked atomic.Bool
	touches atomic.Int32
}

func (f *fakeSessions) setRole(r Role) {
	f.mu.Lock()
	f.p.Role = r
	f.mu.Unlock()
}

func (f *fakeSessions) Authenticate(_ context.Context, token string) (Principal, error) {
	f.touches.Add(1)
	return f.Revalidate(context.Background(), token)
}

func (f *fakeSessions) Revalidate(_ context.Context, token string) (Principal, error) {
	if token != "good" || f.revoked.Load() {
		return Principal{}, ErrUnauthenticated
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.p, nil
}

type fakeStreamConn struct {
	connect.StreamingHandlerConn
	header http.Header
}

func (c fakeStreamConn) Spec() connect.Spec         { return connect.Spec{Procedure: "/test.v1.Svc/Watch"} }
func (c fakeStreamConn) RequestHeader() http.Header { return c.header }

func streamConn(token string) fakeStreamConn {
	h := http.Header{}
	h.Set("Cookie", SessionCookie+"="+token)
	return fakeStreamConn{header: h}
}

// blockUntilDone is a stream handler that, like WatchLatest, ends cleanly
// when its context is canceled.
func blockUntilDone(started chan<- struct{}) connect.StreamingHandlerFunc {
	return func(ctx context.Context, _ connect.StreamingHandlerConn) error {
		if started != nil {
			started <- struct{}{}
		}
		<-ctx.Done()
		return nil
	}
}

func TestStreamLimits(t *testing.T) {
	policy := map[string]Access{"/test.v1.Svc/Watch": {MinRole: RoleReadonly}}
	user := Principal{UserID: uuid.New(), Role: RoleReadonly, MFA: true}

	tests := []struct {
		name     string
		limits   StreamLimits
		action   func(f *fakeSessions)
		wantCode connect.Code // 0: clean end
		within   time.Duration
	}{
		{"revoked session ends the stream", StreamLimits{RecheckInterval: 10 * time.Millisecond},
			func(f *fakeSessions) { f.revoked.Store(true) }, connect.CodeUnauthenticated, 2 * time.Second},
		{"role removed ends the stream", StreamLimits{RecheckInterval: 10 * time.Millisecond},
			func(f *fakeSessions) { f.setRole(RoleNone) }, connect.CodeUnauthenticated, 2 * time.Second},
		{"maximum duration ends the stream cleanly", StreamLimits{MaxDuration: 50 * time.Millisecond},
			func(*fakeSessions) {}, 0, 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeSessions{p: user}
			i := newInterceptor(f, policy, WithStreamLimits(tt.limits))
			started := make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() {
				done <- i.WrapStreamingHandler(blockUntilDone(started))(context.Background(), streamConn("good"))
			}()
			<-started
			tt.action(f)
			select {
			case err := <-done:
				if tt.wantCode == 0 && err != nil || tt.wantCode != 0 && connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("stream ended with %v, want code %v", err, tt.wantCode)
				}
			case <-time.After(tt.within):
				t.Fatal("stream not ended")
			}
			if n := f.touches.Load(); n != 1 {
				t.Fatalf("session touched %d times, want 1 (rechecks must not extend the idle timeout)", n)
			}
		})
	}
}

func TestStreamLimitPerUser(t *testing.T) {
	policy := map[string]Access{"/test.v1.Svc/Watch": {MinRole: RoleReadonly}}
	f := &fakeSessions{p: Principal{UserID: uuid.New(), Role: RoleReadonly, MFA: true}}
	i := newInterceptor(f, policy, WithStreamLimits(StreamLimits{MaxPerUser: 2}))
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = i.WrapStreamingHandler(blockUntilDone(started))(ctx, streamConn("good"))
		}()
	}
	<-started
	<-started
	err := i.WrapStreamingHandler(blockUntilDone(nil))(ctx, streamConn("good"))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("third stream: %v, want ResourceExhausted", err)
	}
	cancel()
	wg.Wait()
	// Slots are released when streams end.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if err := i.WrapStreamingHandler(blockUntilDone(nil))(ctx2, streamConn("good")); err != nil {
		t.Fatalf("stream after release: %v", err)
	}
	if err := i.WrapStreamingHandler(blockUntilDone(nil))(ctx2, streamConn("bad")); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("bad token: %v", err)
	}
}
