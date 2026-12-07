package auth

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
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

// Interceptor enforces the access policy for every procedure. Procedures missing
// from the policy are denied (default deny).
func Interceptor(svc *Service, policy map[string]Access, opts ...InterceptorOption) connect.Interceptor {
	i := &interceptor{svc: svc, policy: policy}
	for _, o := range opts {
		o(i)
	}
	return i
}

type interceptor struct {
	svc    *Service
	policy map[string]Access
	denied DeniedHook
}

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
		ctx, err := i.authorize(ctx, conn.Spec().Procedure, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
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
