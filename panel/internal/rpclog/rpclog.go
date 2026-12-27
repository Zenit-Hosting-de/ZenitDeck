// Package rpclog provides the request log and panic recovery of the Connect
// API: one structured record per RPC or stream, and panics converted into
// CodeInternal errors instead of reaching net/http.
package rpclog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
)

const (
	maxProcedureLen = 256
	maxClientIPLen  = 128
	maxUserLen      = 256
	maxTokenLen     = 128
	maxErrLen       = 1024
	maxPanicLen     = 1024
	maxStackLen     = 16 << 10
)

type ctxKey struct{}

// callInfo is filled in by inner interceptors and read by the log record.
type callInfo struct {
	mu       sync.Mutex
	user     string
	apiToken string
}

func (i *callInfo) setAPIToken(id string) {
	id = textutil.Clean(id, maxTokenLen)
	i.mu.Lock()
	i.apiToken = id
	i.mu.Unlock()
}

func (i *callInfo) getAPIToken() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.apiToken
}

func (i *callInfo) setUser(u string) {
	u = textutil.Clean(u, maxUserLen)
	i.mu.Lock()
	i.user = u
	i.mu.Unlock()
}

func (i *callInfo) getUser() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.user
}

// Level returns the log level of a finished call with the given code: Debug
// for success, Error for server faults (Internal, Unknown, DataLoss), Warn for
// availability problems and Info for client errors.
func Level(code connect.Code, err error) slog.Level {
	if err == nil {
		return slog.LevelDebug
	}
	switch code {
	case connect.CodeInternal, connect.CodeUnknown, connect.CodeDataLoss:
		return slog.LevelError
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeUnimplemented:
		return slog.LevelWarn
	}
	return slog.LevelInfo
}

// Interceptor logs one record per RPC (unary) or stream with procedure, code,
// duration_ms, user (when authenticated), api_token (the token id of a
// request authenticated with an API token) and client_ip. It must be the
// outermost interceptor so that it also sees denials of the auth interceptor;
// CaptureUser, placed after the auth interceptor, supplies the user.
func Interceptor(log *slog.Logger) connect.Interceptor {
	return &interceptor{log: log}
}

type interceptor struct{ log *slog.Logger }

func (i *interceptor) record(ctx context.Context, procedure string, info *callInfo, start time.Time, err error) {
	code := connect.CodeOf(err)
	codeName := "ok"
	if err != nil {
		codeName = code.String()
	}
	lvl := Level(code, err)
	if i.log == nil || !i.log.Enabled(ctx, lvl) {
		return
	}
	attrs := []slog.Attr{
		slog.String("procedure", textutil.Clean(procedure, maxProcedureLen)),
		slog.String("code", codeName),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()),
		slog.String("client_ip", textutil.Clean(web.ClientIP(ctx), maxClientIPLen)),
	}
	if u := info.getUser(); u != "" {
		attrs = append(attrs, slog.String("user", u))
	}
	if t := info.getAPIToken(); t != "" {
		attrs = append(attrs, slog.String("api_token", t))
	}
	if err != nil {
		// Messages of Connect errors are already sent to the client; they do
		// not contain secrets.
		var ce *connect.Error
		if errors.As(err, &ce) && ce != nil {
			attrs = append(attrs, slog.String("err", textutil.Clean(ce.Message(), maxErrLen)))
		} else {
			attrs = append(attrs, slog.String("err", textutil.Clean(err.Error(), maxErrLen)))
		}
	}
	i.log.LogAttrs(ctx, lvl, "rpc", attrs...)
}

func (i *interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		info := &callInfo{}
		start := time.Now()
		res, err := next(context.WithValue(ctx, ctxKey{}, info), req)
		i.record(ctx, req.Spec().Procedure, info, start, err)
		return res, err
	}
}

func (i *interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i *interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		info := &callInfo{}
		start := time.Now()
		err := next(context.WithValue(ctx, ctxKey{}, info), conn)
		i.record(ctx, conn.Spec().Procedure, info, start, err)
		return err
	}
}

// CaptureUser returns an interceptor that stores the user returned by userOf
// (e.g. the authenticated principal) for the record of Interceptor. Place it
// after the auth interceptor.
func CaptureUser(userOf func(context.Context) string) connect.Interceptor {
	return captureUser(userOf)
}

type captureUser func(context.Context) string

func (f captureUser) capture(ctx context.Context) {
	if info, ok := ctx.Value(ctxKey{}).(*callInfo); ok {
		info.setUser(f(ctx))
	}
}

func (f captureUser) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		f.capture(ctx)
		return next(ctx, req)
	}
}

func (f captureUser) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (f captureUser) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		f.capture(ctx)
		return next(ctx, conn)
	}
}

// CaptureAPIToken returns an interceptor that stores the API token id
// returned by tokenOf ("" for session requests) for the record of
// Interceptor, so token misuse can be traced from the log. Place it after
// the auth interceptor.
func CaptureAPIToken(tokenOf func(context.Context) string) connect.Interceptor {
	return captureAPIToken(tokenOf)
}

type captureAPIToken func(context.Context) string

func (f captureAPIToken) capture(ctx context.Context) {
	if info, ok := ctx.Value(ctxKey{}).(*callInfo); ok {
		if id := f(ctx); id != "" {
			info.setAPIToken(id)
		}
	}
}

func (f captureAPIToken) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		f.capture(ctx)
		return next(ctx, req)
	}
}

func (f captureAPIToken) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (f captureAPIToken) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		f.capture(ctx)
		return next(ctx, conn)
	}
}

// Recover returns a handler option that turns a panic in a handler into a
// CodeInternal error and logs it with its stack at Error. The server keeps
// serving. Pass it after the interceptors so that the log interceptor records
// the resulting Internal error.
func Recover(log *slog.Logger) connect.HandlerOption {
	return connect.WithRecover(func(ctx context.Context, spec connect.Spec, _ http.Header, p any) error {
		if log != nil {
			log.ErrorContext(ctx, "panic in RPC handler",
				"procedure", textutil.Clean(spec.Procedure, maxProcedureLen),
				"panic", textutil.Clean(fmt.Sprint(p), maxPanicLen),
				"stack", textutil.Clean(string(debug.Stack()), maxStackLen))
		}
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	})
}
