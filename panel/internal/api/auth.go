package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/ratelimit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Input limits; longer values are rejected before any expensive work.
const (
	maxUsernameLen = 64
	maxPasswordLen = 1024
)

// AuthOptions configures the AuthHandler.
type AuthOptions struct {
	// SessionMaxAge is the cookie lifetime of a fully authenticated session.
	SessionMaxAge time.Duration
	// PendingMFATimeout is the cookie lifetime of a session waiting for the second factor.
	PendingMFATimeout time.Duration
	// RateEvery and RateBurst limit login and second factor attempts per client IP.
	RateEvery time.Duration
	RateBurst int
	// RateMaxKeys bounds the number of client keys each limiter tracks
	// (ratelimit.DefaultMaxKeys if 0).
	RateMaxKeys int
}

// AuthHandler implements apiv1connect.AuthServiceHandler.
type AuthHandler struct {
	svc   *auth.Service
	q     *sqlc.Queries
	audit *audit.Logger
	log   *slog.Logger
	opts  AuthOptions

	loginLimiter *ratelimit.Limiter
	totpLimiter  *ratelimit.Limiter
	// totpUserLimiter limits second factor attempts per user across all
	// client IPs and sessions (SECURITY.md 4.8: per IP and per user).
	totpUserLimiter *ratelimit.Limiter
}

var _ apiv1connect.AuthServiceHandler = (*AuthHandler)(nil)

// NewAuthHandler returns the handler.
func NewAuthHandler(svc *auth.Service, q *sqlc.Queries, al *audit.Logger, log *slog.Logger, opts AuthOptions) *AuthHandler {
	return &AuthHandler{
		svc: svc, q: q, audit: al, log: log, opts: opts,
		loginLimiter: ratelimit.NewWithMax(opts.RateEvery, opts.RateBurst, opts.RateMaxKeys),
		totpLimiter:  ratelimit.NewWithMax(opts.RateEvery, opts.RateBurst, opts.RateMaxKeys),

		totpUserLimiter: ratelimit.NewWithMax(opts.RateEvery, opts.RateBurst, opts.RateMaxKeys),
	}
}

// Login verifies username and password and starts a pending session that still
// needs the second factor.
func (h *AuthHandler) Login(ctx context.Context, req *connect.Request[apiv1.LoginRequest]) (*connect.Response[apiv1.LoginResponse], error) {
	ip := web.ClientIP(ctx)
	if !h.loginLimiter.Allow(ratelimit.ClientKey(ip)) {
		// Not audited: the password is not checked, and auditing would let an
		// attacker flood the audit log.
		h.log.Warn("login rate limited", "ip", ip)
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("too many login attempts, try again later"))
	}
	username := strings.TrimSpace(req.Msg.GetUsername())
	entry := audit.Entry{Actor: "anonymous", IP: ip, Action: "auth.login", Details: map[string]any{"username": textutil.Clean(username, maxUsernameLen)}}
	// Control characters such as NUL are never part of a username (and
	// PostgreSQL rejects NUL in text): such input is denied like a wrong password.
	if username == "" || len(username) > maxUsernameLen || !textutil.IsClean(username) || len(req.Msg.GetPassword()) > maxPasswordLen {
		return nil, h.loginDenied(ctx, entry, "invalid input")
	}

	token, user, err := h.svc.Login(ctx, username, req.Msg.GetPassword(), ip, req.Header().Get("User-Agent"))
	if user.ID != uuid.Nil {
		entry.ActorUserID = uuid.NullUUID{UUID: user.ID, Valid: true}
		entry.Actor = user.Username
		entry.TargetKind, entry.TargetID = "user", user.ID.String()
	}
	if errors.Is(err, auth.ErrInvalidCredentials) {
		return nil, h.loginDenied(ctx, entry, "invalid credentials")
	}
	if err != nil {
		h.log.Error("login failed", "err", err)
		entry.Result, entry.Error = audit.ResultError, "internal error"
		_ = h.audit.Write(ctx, entry)
		return nil, connect.NewError(connect.CodeInternal, errors.New("login failed"))
	}
	entry.Details["stage"] = "password"
	if err := h.audit.Write(ctx, entry); err != nil {
		// No session without an audit record.
		_ = h.svc.Logout(ctx, token)
		return nil, connect.NewError(connect.CodeInternal, errors.New("login failed"))
	}
	resp := connect.NewResponse(&apiv1.LoginResponse{MfaRequired: true})
	resp.Header().Add("Set-Cookie", auth.SessionCookieHeader(token, int(h.opts.PendingMFATimeout/time.Second)))
	return resp, nil
}

func (h *AuthHandler) loginDenied(ctx context.Context, e audit.Entry, reason string) error {
	e.Result, e.Error = audit.ResultDenied, reason
	if err := h.audit.Write(ctx, e); err != nil {
		h.log.Error("audit failed login", "err", err)
	}
	return connect.NewError(connect.CodeUnauthenticated, auth.ErrInvalidCredentials)
}

// VerifyTotp verifies the second factor. A pending session becomes a full session;
// on a full session the time of the last verification is refreshed.
func (h *AuthHandler) VerifyTotp(ctx context.Context, req *connect.Request[apiv1.VerifyTotpRequest]) (*connect.Response[apiv1.VerifyTotpResponse], error) {
	ip := web.ClientIP(ctx)
	if !h.totpLimiter.Allow(ratelimit.ClientKey(ip)) {
		h.log.Warn("second factor rate limited", "ip", ip)
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("too many attempts, try again later"))
	}
	pending, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	if !h.totpUserLimiter.Allow(pending.UserID.String()) {
		h.log.Warn("second factor rate limited", "user", pending.Username)
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("too many attempts, try again later"))
	}
	entry := audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: pending.UserID, Valid: true}, Actor: pending.Username, IP: ip,
		Action: "auth.totp", TargetKind: "user", TargetID: pending.UserID.String(),
		Details: map[string]any{"refresh": pending.MFA},
	}
	p, err := h.svc.VerifyTOTP(ctx, auth.TokenFrom(ctx), req.Msg.GetCode())
	if err != nil {
		result, reason, cerr := verifyTOTPError(err)
		entry.Result, entry.Error = result, reason
		if result == audit.ResultDenied {
			if aerr := h.audit.Write(ctx, entry); aerr != nil {
				h.log.Error("audit failed second factor", "err", aerr)
			}
		} else {
			h.log.Error("second factor verification failed", "err", err)
			_ = h.audit.Write(ctx, entry)
		}
		return nil, cerr
	}
	if err := h.audit.Write(ctx, entry); err != nil {
		_ = h.svc.Logout(ctx, auth.TokenFrom(ctx))
		return nil, connect.NewError(connect.CodeInternal, errors.New("verification failed"))
	}
	user, err := h.currentUser(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	resp := connect.NewResponse(&apiv1.VerifyTotpResponse{User: user})
	if !pending.MFA {
		resp.Header().Add("Set-Cookie", auth.SessionCookieHeader(auth.TokenFrom(ctx), int(h.opts.SessionMaxAge/time.Second)))
	}
	return resp, nil
}

func verifyTOTPError(err error) (auditResult, auditReason string, connectErr *connect.Error) {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		return audit.ResultDenied, "not authenticated", connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	case errors.Is(err, auth.ErrInvalidCredentials):
		return audit.ResultDenied, "invalid code", connect.NewError(connect.CodeUnauthenticated, auth.ErrInvalidCredentials)
	default:
		return audit.ResultError, "internal error", connect.NewError(connect.CodeInternal, errors.New("verification failed"))
	}
}

// Logout ends the session and clears the cookie.
func (h *AuthHandler) Logout(ctx context.Context, _ *connect.Request[apiv1.LogoutRequest]) (*connect.Response[apiv1.LogoutResponse], error) {
	p, _ := auth.PrincipalFrom(ctx)
	entry := audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil}, Actor: p.Username, IP: web.ClientIP(ctx),
		Action: "auth.logout", TargetKind: "user", TargetID: p.UserID.String(),
	}
	if err := h.svc.Logout(ctx, auth.TokenFrom(ctx)); err != nil {
		h.log.Error("logout failed", "err", err)
		entry.Result, entry.Error = audit.ResultError, "internal error"
		_ = h.audit.Write(ctx, entry)
		return nil, connect.NewError(connect.CodeInternal, errors.New("logout failed"))
	}
	// Ending a session only reduces access; an audit failure is logged but does
	// not keep the session alive.
	_ = h.audit.Write(ctx, entry)
	resp := connect.NewResponse(&apiv1.LogoutResponse{})
	resp.Header().Add("Set-Cookie", auth.SessionCookieHeader("", -1))
	return resp, nil
}

// Me returns the authenticated user.
func (h *AuthHandler) Me(ctx context.Context, _ *connect.Request[apiv1.MeRequest]) (*connect.Response[apiv1.MeResponse], error) {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	user, err := h.currentUser(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.MeResponse{User: user}), nil
}

func (h *AuthHandler) currentUser(ctx context.Context, id uuid.UUID) (*apiv1.User, error) {
	u, err := h.q.GetUser(ctx, id)
	if err != nil {
		h.log.Error("load user", "user_id", id, "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("cannot load user"))
	}
	user, err := userToProto(u)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return user, nil
}
