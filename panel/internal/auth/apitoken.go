package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
)

// API token authentication (Phase 3 step 2, panel/internal/apitokens).
//
// Requests with "Authorization: Bearer zdp_..." are authenticated with the
// API token instead of the session cookie. The same access policy applies
// (Decide), with these differences:
//
//   - A token principal always counts as fully authenticated (MFA=true): the
//     token was created in a session with a second factor. Its MFAAt is the
//     zero time, so every handler check for a fresh second factor
//     (Principal.FreshMFA) fails, unless the token carries the explicit
//     "dangerous" flag (created with a fresh second factor; then MFAAt is the
//     time of the request). This is decided by the APITokenAuthenticator.
//   - Procedures in APITokenOptions.Denied (by default the session procedures
//     Login, VerifyTotp and Logout) are rejected for tokens.
//   - A request with a bearer header is never authenticated with a cookie,
//     even if the token is invalid (no fallback).
//   - Rate limiting per token and of failed authentications per client IP is
//     done by the authenticator (ErrAPITokenRateLimited -> ResourceExhausted).
//   - When the token cannot be checked because the database is unavailable,
//     the authenticator returns ErrAPITokenUnavailable (-> Unavailable), so
//     clients can tell an outage from an invalid token.
//
// Streams are re-validated with RevalidateAPIToken like sessions, and count
// against the per user stream limit together with session streams.

// APITokenPrefix is the prefix of every API token secret.
const APITokenPrefix = "zdp_"

// ErrAPITokenRateLimited is returned by an APITokenAuthenticator when the
// token exceeded its request budget.
var ErrAPITokenRateLimited = errors.New("api token rate limit exceeded")

// ErrAPITokenUnavailable is returned by an APITokenAuthenticator when the
// token could not be checked (database error), as opposed to an invalid
// token.
var ErrAPITokenUnavailable = errors.New("api token authentication temporarily unavailable, retry later")

// errAPITokenNotAllowed rejects procedures that API tokens may not call.
var errAPITokenNotAllowed = errors.New("procedure not available with an api token")

// APITokenInfo describes the token of a token-authenticated request.
type APITokenInfo struct {
	ID        uuid.UUID
	Dangerous bool
}

// APITokenAuthenticator validates API tokens (*apitokens.Service).
type APITokenAuthenticator interface {
	// AuthenticateAPIToken validates the secret, records its use (ip) and
	// applies the per token rate limit.
	AuthenticateAPIToken(ctx context.Context, secret, ip string) (Principal, APITokenInfo, error)
	// RevalidateAPIToken checks that the token is still valid without
	// recording a use or consuming rate limit budget (long-lived streams).
	RevalidateAPIToken(ctx context.Context, secret string) (Principal, error)
}

// APITokenOptions configures token authentication.
type APITokenOptions struct {
	// Denied lists procedures API tokens may not call. nil means
	// DefaultAPITokenDenied().
	Denied map[string]bool
}

// DefaultAPITokenDenied returns the procedures that only make sense for a
// browser session.
func DefaultAPITokenDenied() map[string]bool {
	return map[string]bool{
		"/zenitdeck.api.v1.AuthService/Login":      true,
		"/zenitdeck.api.v1.AuthService/VerifyTotp": true,
		"/zenitdeck.api.v1.AuthService/Logout":     true,
	}
}

type apiTokenCtxKey struct{}

// APITokenFrom returns the API token of a token-authenticated request.
// Session requests return false.
func APITokenFrom(ctx context.Context) (APITokenInfo, bool) {
	t, ok := ctx.Value(apiTokenCtxKey{}).(APITokenInfo)
	return t, ok
}

// WithAPIToken marks ctx as token-authenticated (tests and internal callers).
// Audit entries written with the returned context record the token
// (audit.DetailViaAPIToken).
func WithAPIToken(ctx context.Context, t APITokenInfo) context.Context {
	return audit.WithAPIToken(context.WithValue(ctx, apiTokenCtxKey{}, t), t.ID.String())
}

// BearerAPIToken extracts an API token from the Authorization header. ok is
// true when a bearer credential is present at all (also a malformed one).
func BearerAPIToken(h http.Header) (token string, ok bool) {
	v := h.Get("Authorization")
	if v == "" {
		return "", false
	}
	scheme, cred, found := strings.Cut(v, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", true
	}
	cred = strings.TrimSpace(cred)
	if !strings.HasPrefix(cred, APITokenPrefix) {
		return "", true
	}
	return cred, true
}

// InterceptorWithAPITokens is Interceptor plus API token authentication. It
// replaces auth.Interceptor in the server's interceptor chain.
func InterceptorWithAPITokens(svc *Service, tokens APITokenAuthenticator, policy map[string]Access, topts APITokenOptions, opts ...InterceptorOption) connect.Interceptor {
	return newTokenInterceptor(newInterceptor(svc, policy, opts...), tokens, topts)
}

func newTokenInterceptor(inner *interceptor, tokens APITokenAuthenticator, topts APITokenOptions) *tokenInterceptor {
	denied := topts.Denied
	if denied == nil {
		denied = DefaultAPITokenDenied()
	}
	return &tokenInterceptor{inner: inner, tokens: tokens, denied: denied}
}

type tokenInterceptor struct {
	inner  *interceptor
	tokens APITokenAuthenticator
	denied map[string]bool
}

func (t *tokenInterceptor) authorize(ctx context.Context, procedure, secret string) (context.Context, error) {
	access, known := t.inner.policy[procedure]
	if known && t.denied[procedure] {
		return ctx, connect.NewError(connect.CodePermissionDenied, errAPITokenNotAllowed)
	}
	var principal *Principal
	if known && !access.Public {
		if secret == "" {
			return ctx, connect.NewError(connect.CodeUnauthenticated, ErrUnauthenticated)
		}
		p, info, err := t.tokens.AuthenticateAPIToken(ctx, secret, web.ClientIP(ctx))
		switch {
		case errors.Is(err, ErrAPITokenRateLimited):
			return ctx, connect.NewError(connect.CodeResourceExhausted, ErrAPITokenRateLimited)
		case errors.Is(err, ErrAPITokenUnavailable):
			return ctx, connect.NewError(connect.CodeUnavailable, ErrAPITokenUnavailable)
		case err != nil:
			return ctx, connect.NewError(connect.CodeUnauthenticated, ErrUnauthenticated)
		}
		principal = &p
		ctx = WithPrincipal(ctx, p)
		ctx = WithAPIToken(ctx, info)
	}
	if err := Decide(access, known, principal); err != nil {
		if t.inner.denied != nil && connect.CodeOf(err) == connect.CodePermissionDenied && principal != nil {
			t.inner.denied(ctx, procedure, *principal, err)
		}
		return ctx, err
	}
	return ctx, nil
}

func (t *tokenInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	session := t.inner.WrapUnary(next)
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		secret, ok := BearerAPIToken(req.Header())
		if !ok {
			return session(ctx, req)
		}
		ctx, err := t.authorize(ctx, req.Spec().Procedure, secret)
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (t *tokenInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (t *tokenInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	session := t.inner.WrapStreamingHandler(next)
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		secret, ok := BearerAPIToken(conn.RequestHeader())
		if !ok {
			return session(ctx, conn)
		}
		procedure := conn.Spec().Procedure
		ctx, err := t.authorize(ctx, procedure, secret)
		if err != nil {
			return err
		}
		p, ok := PrincipalFrom(ctx)
		if !ok {
			return next(ctx, conn)
		}
		if !t.inner.acquire(p.UserID) {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("too many open streams"))
		}
		defer t.inner.release(p.UserID)

		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		if d := t.inner.streams.MaxDuration; d > 0 {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, d)
			defer stop()
		}
		if every := t.inner.streams.RecheckInterval; every > 0 {
			go t.recheck(ctx, cancel, every, t.inner.policy[procedure], secret)
		}
		err = next(ctx, conn)
		if errors.Is(context.Cause(ctx), errSessionEnded) {
			return connect.NewError(connect.CodeUnauthenticated, ErrUnauthenticated)
		}
		return err
	}
}

func (t *tokenInterceptor) recheck(ctx context.Context, cancel context.CancelCauseFunc, every time.Duration, access Access, secret string) {
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		p, err := t.tokens.RevalidateAPIToken(ctx, secret)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrAPITokenUnavailable) {
			continue // database outage: check again at the next interval
		}
		if err != nil || Decide(access, true, &p) != nil {
			cancel(errSessionEnded)
			return
		}
	}
}
