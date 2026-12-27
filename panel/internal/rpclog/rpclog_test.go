package rpclog

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

type recorder struct {
	mu      sync.Mutex
	records []slog.Record
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	r.records = append(r.records, rec)
	r.mu.Unlock()
	return nil
}
func (r *recorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *recorder) WithGroup(string) slog.Handler      { return r }

func (r *recorder) take(msg string) []slog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []slog.Record
	for _, rec := range r.records {
		if rec.Message == msg {
			out = append(out, rec)
		}
	}
	r.records = nil
	return out
}

func attrs(rec slog.Record) map[string]any {
	m := map[string]any{}
	rec.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value.Any(); return true })
	return m
}

// fakeAuth returns the configured error from Me and panics in Login.
type fakeAuth struct {
	apiv1connect.UnimplementedAuthServiceHandler
	mu  sync.Mutex
	err error
}

func (f *fakeAuth) Me(context.Context, *connect.Request[apiv1.MeRequest]) (*connect.Response[apiv1.MeResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&apiv1.MeResponse{}), nil
}

func (f *fakeAuth) Login(context.Context, *connect.Request[apiv1.LoginRequest]) (*connect.Response[apiv1.LoginResponse], error) {
	panic("handler panic (test)")
}

func newServer(t *testing.T, svc *fakeAuth, user string) (apiv1connect.AuthServiceClient, *recorder) {
	t.Helper()
	return newServerWithToken(t, svc, user, "")
}

func newServerWithToken(t *testing.T, svc *fakeAuth, user, token string) (apiv1connect.AuthServiceClient, *recorder) {
	t.Helper()
	rec := &recorder{}
	log := slog.New(rec)
	path, h := apiv1connect.NewAuthServiceHandler(svc,
		connect.WithInterceptors(Interceptor(log), CaptureUser(func(context.Context) string { return user }),
			CaptureAPIToken(func(context.Context) string { return token })),
		Recover(log))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(web.ClientIPMiddleware(nil, mux))
	t.Cleanup(srv.Close)
	return apiv1connect.NewAuthServiceClient(srv.Client(), srv.URL), rec
}

func TestInterceptorRecords(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		user      string
		token     string
		wantLevel slog.Level
		wantCode  string
	}{
		{"api token request", nil, "ci", "0193a5f0-7c1e-7000-8000-000000000001", slog.LevelDebug, "ok"},
		{"ok", nil, "alice", "", slog.LevelDebug, "ok"},
		{"invalid argument", connect.NewError(connect.CodeInvalidArgument, errors.New("bad")), "alice", "", slog.LevelInfo, "invalid_argument"},
		{"not found", connect.NewError(connect.CodeNotFound, errors.New("missing")), "alice", "", slog.LevelInfo, "not_found"},
		{"permission denied", connect.NewError(connect.CodePermissionDenied, errors.New("no")), "alice", "", slog.LevelInfo, "permission_denied"},
		{"unauthenticated without user", connect.NewError(connect.CodeUnauthenticated, errors.New("login")), "", "", slog.LevelInfo, "unauthenticated"},
		{"internal", connect.NewError(connect.CodeInternal, errors.New("db down")), "alice", "", slog.LevelError, "internal"},
		{"plain error is unknown", errors.New("oops"), "alice", "", slog.LevelError, "unknown"},
		{"unavailable", connect.NewError(connect.CodeUnavailable, errors.New("later")), "alice", "", slog.LevelWarn, "unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &fakeAuth{err: tt.err}
			client, rec := newServerWithToken(t, svc, tt.user, tt.token)
			_, err := client.Me(context.Background(), connect.NewRequest(&apiv1.MeRequest{}))
			if (err != nil) != (tt.err != nil) {
				t.Fatalf("Me: %v", err)
			}
			recs := rec.take("rpc")
			if len(recs) != 1 {
				t.Fatalf("%d records, want 1", len(recs))
			}
			r := recs[0]
			a := attrs(r)
			if r.Level != tt.wantLevel {
				t.Errorf("level %v, want %v", r.Level, tt.wantLevel)
			}
			if a["procedure"] != apiv1connect.AuthServiceMeProcedure || a["code"] != tt.wantCode || a["client_ip"] != "127.0.0.1" {
				t.Errorf("attributes %v", a)
			}
			if _, ok := a["duration_ms"].(int64); !ok {
				t.Errorf("duration_ms missing: %v", a)
			}
			if u, ok := a["user"]; tt.user == "" && ok || tt.user != "" && u != tt.user {
				t.Errorf("user %v, want %q", u, tt.user)
			}
			if tok, ok := a["api_token"]; tt.token == "" && ok || tt.token != "" && tok != tt.token {
				t.Errorf("api_token %v, want %q", tok, tt.token)
			}
		})
	}
}

func TestRecoverKeepsServing(t *testing.T) {
	client, rec := newServer(t, &fakeAuth{}, "")
	_, err := client.Login(context.Background(), connect.NewRequest(&apiv1.LoginRequest{}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("panicking handler: %v, want internal", err)
	}
	rec.mu.Lock()
	var panicRec, rpcRec *slog.Record
	for i := range rec.records {
		switch rec.records[i].Message {
		case "panic in RPC handler":
			panicRec = &rec.records[i]
		case "rpc":
			rpcRec = &rec.records[i]
		}
	}
	rec.mu.Unlock()
	if panicRec == nil || panicRec.Level != slog.LevelError || attrs(*panicRec)["stack"] == "" {
		t.Fatalf("panic not logged with stack: %v", panicRec)
	}
	if rpcRec == nil || rpcRec.Level != slog.LevelError || attrs(*rpcRec)["code"] != "internal" {
		t.Fatalf("rpc record of the panic: %v", rpcRec)
	}
	if _, err := client.Me(context.Background(), connect.NewRequest(&apiv1.MeRequest{})); err != nil {
		t.Fatalf("server stopped serving after a panic: %v", err)
	}
}

func TestSanitizeAndBoundLogFields(t *testing.T) {
	dirty := func(n int) string { return "a\x00\xff" + strings.Repeat("ä", n) }

	rec := &recorder{}
	i := &interceptor{log: slog.New(rec)}
	info := &callInfo{}
	info.setUser(dirty(300))
	info.setAPIToken(dirty(200))
	ctx := web.WithClientIP(context.Background(), dirty(200))

	i.record(ctx, dirty(300), info, time.Now(), connect.NewError(connect.CodeInvalidArgument, errors.New(dirty(1000))))
	recs := rec.take("rpc")
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	a := attrs(recs[0])
	limits := map[string]int{
		"procedure": maxProcedureLen,
		"client_ip": maxClientIPLen,
		"user":      maxUserLen,
		"api_token": maxTokenLen,
		"err":       maxErrLen,
	}
	for k, limit := range limits {
		v, ok := a[k].(string)
		if !ok {
			t.Fatalf("attr %q missing or not string: %#v", k, a[k])
		}
		if !textutil.IsClean(v) {
			t.Errorf("attr %q is not clean: %q", k, v)
		}
		if len(v) > limit {
			t.Errorf("attr %q len = %d > %d", k, len(v), limit)
		}
	}

	// Plain error and typed-nil *connect.Error.
	i.record(ctx, "/svc/M", info, time.Now(), errors.New(dirty(1000)))
	var nilCE *connect.Error
	i.record(ctx, "/svc/M", info, time.Now(), nilCE)
	recs = rec.take("rpc")
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2", len(recs))
	}
	for idx, r := range recs {
		errAttr, _ := attrs(r)["err"].(string)
		if !textutil.IsClean(errAttr) || len(errAttr) > maxErrLen {
			t.Errorf("record %d err not clean/bounded: len=%d %q", idx, len(errAttr), errAttr)
		}
	}
}

func TestRecoverSanitizesAndBoundsPanic(t *testing.T) {
	rec := &recorder{}
	log := slog.New(rec)
	svc := &panickingAuth{val: "boom\x00\xff" + strings.Repeat("ä", 1000)}
	path, h := apiv1connect.NewAuthServiceHandler(svc, connect.WithInterceptors(Interceptor(log)), Recover(log))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := apiv1connect.NewAuthServiceClient(srv.Client(), srv.URL)

	if _, err := client.Login(context.Background(), connect.NewRequest(&apiv1.LoginRequest{})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("err = %v, want internal", err)
	}
	recs := rec.take("panic in RPC handler")
	if len(recs) != 1 {
		t.Fatalf("got %d panic records, want 1", len(recs))
	}
	a := attrs(recs[0])
	pStr, _ := a["panic"].(string)
	if !textutil.IsClean(pStr) || len(pStr) > maxPanicLen {
		t.Fatalf("panic field not clean/bounded: len=%d %q", len(pStr), pStr)
	}
	stackStr, _ := a["stack"].(string)
	if !textutil.IsClean(stackStr) || len(stackStr) > maxStackLen || stackStr == "" {
		t.Fatalf("stack field not clean/bounded: len=%d", len(stackStr))
	}
}

type panickingAuth struct {
	apiv1connect.UnimplementedAuthServiceHandler
	val any
}

func (p *panickingAuth) Login(context.Context, *connect.Request[apiv1.LoginRequest]) (*connect.Response[apiv1.LoginResponse], error) {
	panic(p.val)
}

func TestNilLoggerAndCallInfoRace(t *testing.T) {
	path, h := apiv1connect.NewAuthServiceHandler(&fakeAuth{}, connect.WithInterceptors(Interceptor(nil)), Recover(nil))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := apiv1connect.NewAuthServiceClient(srv.Client(), srv.URL)

	if _, err := client.Me(context.Background(), connect.NewRequest(&apiv1.MeRequest{})); err != nil {
		t.Fatalf("Me with nil logger: %v", err)
	}
	if _, err := client.Login(context.Background(), connect.NewRequest(&apiv1.LoginRequest{})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("Login panic with nil logger: %v", err)
	}

	info := &callInfo{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				info.setUser("alice\x00")
				_ = info.getUser()
				info.setAPIToken("tok\xff")
				_ = info.getAPIToken()
			}
		}()
	}
	wg.Wait()
}
