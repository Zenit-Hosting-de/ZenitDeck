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

// Interceptor enforces the access policy for every procedure. Procedures missing
// from the policy are denied (default deny).
func Interceptor(svc *Service, policy map[string]Access) connect.Interceptor {
	return &interceptor{svc: svc, policy: policy}
}

type interceptor struct {
	svc    *Service
	policy map[string]Access
}

func (i *interceptor) authorize(ctx context.Context, procedure string, header http.Header) (context.Context, error) {
	access, ok := i.policy[procedure]
	if !ok {
		return ctx, connect.NewError(connect.CodePermissionDenied, errors.New("procedure not allowed"))
	}
	token := cookieValue(header, SessionCookie)
	ctx = context.WithValue(ctx, tokenKey, token)
	if access.Public {
		return ctx, nil
	}
	p, err := i.svc.Authenticate(ctx, token)
	if err != nil {
		return ctx, connect.NewError(connect.CodeUnauthenticated, ErrUnauthenticated)
	}
	ctx = WithPrincipal(ctx, p)
	if !p.MFA {
		if access.AllowPending {
			return ctx, nil
		}
		return ctx, connect.NewError(connect.CodeUnauthenticated, ErrMFARequired)
	}
	if p.Role < access.MinRole {
		return ctx, connect.NewError(connect.CodePermissionDenied, errors.New("insufficient role"))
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
