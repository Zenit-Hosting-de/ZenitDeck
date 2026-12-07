package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// SessionCookie is the name of the session cookie. The __Host- prefix forces
// Secure, Path=/ and no Domain attribute.
const SessionCookie = "__Host-zd_session"

// Access describes who may call a procedure.
type Access struct {
	// Public procedures need no session (only Login).
	Public bool
	// AllowPending allows sessions that have not completed the second factor yet.
	AllowPending bool
	// MinRole is required for fully authenticated sessions.
	MinRole Role
}

type ctxKey int

const (
	principalKey ctxKey = iota
	tokenKey
)

// PrincipalFrom returns the authenticated principal of a request.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey).(Principal)
	return p, ok
}

// WithPrincipal stores a principal in ctx (used by tests and internal callers).
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey, p)
}

// TokenFrom returns the raw session token of a request.
func TokenFrom(ctx context.Context) string {
	t, _ := ctx.Value(tokenKey).(string)
	return t
}

// DeniedHook is called when an authenticated principal is denied access to a
// procedure (unknown procedure or insufficient role), e.g. to audit the denial.
// Unauthenticated requests do not trigger it.
type DeniedHook func(ctx context.Context, procedure string, p Principal, err error)

// InterceptorOption configures Interceptor.
type InterceptorOption func(*interceptor)

// WithDeniedHook registers a hook for authorization denials.
func WithDeniedHook(h DeniedHook) InterceptorOption {
	return func(i *interceptor) { i.denied = h }
}

// StreamLimits bounds long-lived streaming procedures (SECURITY.md 4.8).
type StreamLimits struct {
	// RecheckInterval is how often the session is validated again; the stream
	// ends with Unauthenticated once it is no longer valid. Zero disables it.
	RecheckInterval time.Duration
	// MaxDuration ends a stream after this time (clients reconnect). Zero: no limit.
	MaxDuration time.Duration
	// MaxPerUser bounds the concurrent streams of one user. Zero: no limit.
	MaxPerUser int
}

// WithStreamLimits applies limits to streaming procedures.
func WithStreamLimits(l StreamLimits) InterceptorOption {
	return func(i *interceptor) { i.streams = l }
}

// sessionValidator is the part of *Service the interceptor needs.
type sessionValidator interface {
	Authenticate(ctx context.Context, token string) (Principal, error)
	Revalidate(ctx context.Context, token string) (Principal, error)
}

// Interceptor enforces the access policy for every procedure. Procedures missing
// from the policy are denied (default deny).
func Interceptor(svc *Service, policy map[string]Access, opts ...InterceptorOption) connect.Interceptor {
	return newInterceptor(svc, policy, opts...)
}

func newInterceptor(svc sessionValidator, policy map[string]Access, opts ...InterceptorOption) *interceptor {
	i := &interceptor{svc: svc, policy: policy, active: map[uuid.UUID]int{}}
	for _, o := range opts {
		o(i)
	}
	return i
}

type interceptor struct {
	svc     sessionValidator
	policy  map[string]Access
	denied  DeniedHook
	streams StreamLimits

	mu     sync.Mutex
	active map[uuid.UUID]int // open streams per user
}

// errSessionEnded ends a stream whose session is no longer valid.
var errSessionEnded = errors.New("session no longer valid")

// Decide applies an access policy entry to a (possibly nil) principal. It is the
// pure decision function used by the interceptor and is exported for tests.
func Decide(access Access, known bool, p *Principal) error {
	switch {
	case !known:
		return connect.NewError(connect.CodePermissionDenied, errors.New("procedure not allowed"))
	case access.Public:
		return nil
	case p == nil:
		return connect.NewError(connect.CodeUnauthenticated, ErrUnauthenticated)
	case !p.MFA && access.AllowPending:
		return nil
	case !p.MFA:
		return connect.NewError(connect.CodeUnauthenticated, ErrMFARequired)
	case p.Role < access.MinRole || access.MinRole == RoleNone:
		return connect.NewError(connect.CodePermissionDenied, errors.New("insufficient role"))
	}
	return nil
}

func (i *interceptor) authorize(ctx context.Context, procedure string, header http.Header) (context.Context, error) {
	access, known := i.policy[procedure]
	token := cookieValue(header, SessionCookie)
	ctx = context.WithValue(ctx, tokenKey, token)
	var principal *Principal
	if known && !access.Public {
		if p, err := i.svc.Authenticate(ctx, token); err == nil {
			principal = &p
			ctx = WithPrincipal(ctx, p)
		}
	}
	if err := Decide(access, known, principal); err != nil {
		if i.denied != nil && connect.CodeOf(err) == connect.CodePermissionDenied {
			var p Principal
			if principal != nil {
				p = *principal
			}
			i.denied(ctx, procedure, p, err)
		}
		return ctx, err
	}
	return ctx, nil
}

func (i *interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ctx, err := i.authorize(ctx, req.Spec().Procedure, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (i *interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i *interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		procedure := conn.Spec().Procedure
		ctx, err := i.authorize(ctx, procedure, conn.RequestHeader())
		if err != nil {
			return err
		}
		p, ok := PrincipalFrom(ctx)
		if !ok {
			// Public procedure: nothing to re-validate.
			return next(ctx, conn)
		}
		if !i.acquire(p.UserID) {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("too many open streams"))
		}
		defer i.release(p.UserID)

		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		if i.streams.MaxDuration > 0 {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, i.streams.MaxDuration)
			defer stop()
		}
		if i.streams.RecheckInterval > 0 {
			go i.recheck(ctx, cancel, i.policy[procedure], TokenFrom(ctx))
		}
		err = next(ctx, conn)
		if errors.Is(context.Cause(ctx), errSessionEnded) {
			return connect.NewError(connect.CodeUnauthenticated, ErrUnauthenticated)
		}
		return err
	}
}

// recheck validates the session of a stream periodically and cancels the
// stream once it is no longer valid or no longer allowed.
func (i *interceptor) recheck(ctx context.Context, cancel context.CancelCauseFunc, access Access, token string) {
	t := time.NewTicker(i.streams.RecheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		p, err := i.svc.Revalidate(ctx, token)
		if ctx.Err() != nil {
			return
		}
		if err != nil || Decide(access, true, &p) != nil {
			cancel(errSessionEnded)
			return
		}
	}
}

func (i *interceptor) acquire(user uuid.UUID) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.streams.MaxPerUser > 0 && i.active[user] >= i.streams.MaxPerUser {
		return false
	}
	i.active[user]++
	return true
}

func (i *interceptor) release(user uuid.UUID) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.active[user]--; i.active[user] <= 0 {
		delete(i.active, user)
	}
}

func cookieValue(h http.Header, name string) string {
	r := http.Request{Header: h}
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

// SessionCookieHeader builds the Set-Cookie value. maxAge < 0 deletes the cookie.
func SessionCookieHeader(token string, maxAge int) string {
	c := &http.Cookie{
		Name:     SessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
	return c.String()
}
