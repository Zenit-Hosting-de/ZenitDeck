// Package apitokensapi implements the Connect handler of APITokenService
// (proto/zenitdeck/api/v1/tokens.proto) on top of panel/internal/apitokens.
//
// Authorization (Policy, merged into the panel's policy table): every
// procedure needs a fully authenticated read-only principal (session or API
// token); the handler restricts it further:
//
//	ListTokens      own tokens; all_users: admin
//	CreateToken     for the caller only, role at most the caller's role;
//	                role=admin or dangerous=true: browser session (not an API
//	                token) with a fresh second factor (auth.fresh_mfa_window)
//	RevokeToken     own tokens; tokens of other users: admin
//
// CreateToken and RevokeToken are written to the audit log with their result
// (api_token.create, api_token.revoke); the secret is never logged.
package apitokensapi

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/apitokens"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Audit actions.
const (
	ActionCreate = "api_token.create"
	ActionRevoke = "api_token.revoke"
)

// Policy returns the access policy of APITokenService.
func Policy() map[string]auth.Access {
	ro := auth.Access{MinRole: auth.RoleReadonly}
	return map[string]auth.Access{
		apiv1connect.APITokenServiceListTokensProcedure:  ro,
		apiv1connect.APITokenServiceCreateTokenProcedure: ro,
		apiv1connect.APITokenServiceRevokeTokenProcedure: ro,
	}
}

// Tokens is the part of *apitokens.Service the handler needs.
type Tokens interface {
	Create(ctx context.Context, p apitokens.CreateParams) (apitokens.Created, error)
	Get(ctx context.Context, id uuid.UUID) (sqlc.GetAPITokenRow, error)
	List(ctx context.Context, user uuid.UUID, includeEnded bool) ([]sqlc.ListAPITokensRow, error)
	Revoke(ctx context.Context, id uuid.UUID, revokedBy string) (sqlc.ApiToken, error)
}

var _ Tokens = (*apitokens.Service)(nil)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Deps are the dependencies of the handler.
type Deps struct {
	Tokens Tokens
	Audit  Auditor
	Log    *slog.Logger
	// FreshMFAWindow is auth.fresh_mfa_window.
	FreshMFAWindow time.Duration
	// Now defaults to time.Now.
	Now func() time.Time
}

// Handler implements apiv1connect.APITokenServiceHandler.
type Handler struct {
	d Deps
}

var _ apiv1connect.APITokenServiceHandler = (*Handler)(nil)

// New creates the handler.
func New(d Deps) (*Handler, error) {
	if d.Tokens == nil || d.Audit == nil {
		return nil, errors.New("apitokensapi: tokens and audit required")
	}
	if d.FreshMFAWindow <= 0 {
		return nil, errors.New("apitokensapi: fresh MFA window required")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Handler{d: d}, nil
}

var (
	errDangerousToken   = errors.New("dangerous api tokens can only be created in a browser session")
	errAdminToken       = errors.New("admin api tokens can only be created in a browser session")
	errAdminOnly        = errors.New("admin role required")
	errTokenNotFound    = errors.New("api token not found")
	errInternal         = errors.New("internal error")
	errInvalidID        = errors.New("invalid id")
	errInvalidRole      = errors.New("invalid role")
	errInvalidExpiresAt = errors.New("invalid expires_at")
)

func entry(ctx context.Context, action string) audit.Entry {
	p, _ := auth.PrincipalFrom(ctx)
	e := audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: "api_token",
		Result: audit.ResultOK, Details: map[string]any{},
	}
	if t, ok := auth.APITokenFrom(ctx); ok {
		e.Details["via_api_token"] = t.ID.String()
	}
	return e
}

// finish writes the audit entry with the result of err and returns err.
func (h *Handler) finish(ctx context.Context, e audit.Entry, err error) error {
	if err != nil {
		e.Result = audit.ResultError
		switch connect.CodeOf(err) {
		case connect.CodePermissionDenied, connect.CodeNotFound, connect.CodeUnauthenticated:
			e.Result = audit.ResultDenied
		case connect.CodeInvalidArgument:
			e.Result = audit.ResultError
		}
		e.Error = err.Error()
	}
	if aerr := h.d.Audit.Write(ctx, e); aerr != nil {
		h.d.Log.Error("api token: audit write failed", "action", e.Action, "err", aerr)
		if err == nil {
			// The change is done but could not be audited: report it.
			return connect.NewError(connect.CodeInternal, errInternal)
		}
	}
	return err
}

func (h *Handler) internal(err error) error {
	h.d.Log.Error("api token handler", "err", err)
	return connect.NewError(connect.CodeInternal, errInternal)
}

// ListTokens implements APITokenService.ListTokens.
func (h *Handler) ListTokens(ctx context.Context, req *connect.Request[apiv1.ListAPITokensRequest]) (*connect.Response[apiv1.ListAPITokensResponse], error) {
	p, _ := auth.PrincipalFrom(ctx)
	user := p.UserID
	if req.Msg.AllUsers {
		if p.Role < auth.RoleAdmin {
			return nil, connect.NewError(connect.CodePermissionDenied, errAdminOnly)
		}
		user = uuid.Nil
	}
	rows, err := h.d.Tokens.List(ctx, user, req.Msg.IncludeEnded)
	if err != nil {
		return nil, h.internal(err)
	}
	out := make([]*apiv1.APIToken, 0, len(rows))
	for _, r := range rows {
		out = append(out, toProto(sqlc.ApiToken{ID: r.ID, UserID: r.UserID, Name: r.Name, Prefix: r.Prefix, Role: r.Role,
			Dangerous: r.Dangerous, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt, RevokedAt: r.RevokedAt, RevokedBy: r.RevokedBy,
			LastUsedAt: r.LastUsedAt, LastUsedIp: r.LastUsedIp}, r.Username))
	}
	return connect.NewResponse(&apiv1.ListAPITokensResponse{Tokens: out}), nil
}

// CreateToken implements APITokenService.CreateToken.
func (h *Handler) CreateToken(ctx context.Context, req *connect.Request[apiv1.CreateAPITokenRequest]) (*connect.Response[apiv1.CreateAPITokenResponse], error) {
	p, _ := auth.PrincipalFrom(ctx)
	m := req.Msg
	e := entry(ctx, ActionCreate)
	e.Details["name"] = m.Name
	e.Details["dangerous"] = m.Dangerous
	e.Details["role"] = m.Role.String()

	role, err := fromProtoRole(m.Role)
	if err != nil {
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeInvalidArgument, err))
	}
	var exp time.Time
	if m.ExpiresAt != nil {
		if err := m.ExpiresAt.CheckValid(); err != nil {
			return nil, h.finish(ctx, e, connect.NewError(connect.CodeInvalidArgument, errInvalidExpiresAt))
		}
		exp = m.ExpiresAt.AsTime()
	}
	effectiveRole := role
	if effectiveRole == auth.RoleNone {
		effectiveRole = p.Role
	}
	// Admin and dangerous tokens can only be created in a browser session with
	// a fresh second factor; API tokens must not perpetuate admin or dangerous
	// access. Only enforce the admin check when the requested role does not
	// exceed the caller's role so non-admins receive InvalidArgument from
	// Tokens.Create instead of a misleading MFA step-up prompt.
	if m.Dangerous || (effectiveRole >= auth.RoleAdmin && effectiveRole <= p.Role) {
		if _, viaToken := auth.APITokenFrom(ctx); viaToken {
			if m.Dangerous {
				return nil, h.finish(ctx, e, connect.NewError(connect.CodePermissionDenied, errDangerousToken))
			}
			return nil, h.finish(ctx, e, connect.NewError(connect.CodePermissionDenied, errAdminToken))
		}
		if !p.FreshMFA(h.d.Now(), h.d.FreshMFAWindow) {
			return nil, h.finish(ctx, e, auth.FreshMFAError())
		}
	}
	c, err := h.d.Tokens.Create(ctx, apitokens.CreateParams{Owner: p, Name: m.Name, Role: role, ExpiresAt: exp, Dangerous: m.Dangerous})
	var ie *apitokens.InvalidError
	switch {
	case errors.As(err, &ie):
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeInvalidArgument, ie))
	case err != nil:
		h.d.Log.Error("api token create", "err", err)
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeInternal, errInternal))
	}
	e.TargetID = c.Token.ID.String()
	e.Details["role"] = c.Token.Role
	e.Details["expires_at"] = c.Token.ExpiresAt.UTC().Format(time.RFC3339)
	e.Details["prefix"] = c.Token.Prefix
	if err := h.finish(ctx, e, nil); err != nil {
		// Not audited: do not hand out a token nobody can trace.
		if _, rerr := h.d.Tokens.Revoke(ctx, c.Token.ID, "system"); rerr != nil {
			h.d.Log.Error("api token: revoking unaudited token failed", "token", c.Token.ID, "err", rerr)
		}
		return nil, err
	}
	return connect.NewResponse(&apiv1.CreateAPITokenResponse{Token: toProto(c.Token, p.Username), Secret: c.Secret}), nil
}

// RevokeToken implements APITokenService.RevokeToken.
func (h *Handler) RevokeToken(ctx context.Context, req *connect.Request[apiv1.RevokeAPITokenRequest]) (*connect.Response[apiv1.RevokeAPITokenResponse], error) {
	p, _ := auth.PrincipalFrom(ctx)
	e := entry(ctx, ActionRevoke)
	e.TargetID = req.Msg.Id
	id, err := uuid.Parse(req.Msg.Id)
	if err != nil || id == uuid.Nil {
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeInvalidArgument, errInvalidID))
	}
	cur, err := h.d.Tokens.Get(ctx, id)
	switch {
	case errors.Is(err, apitokens.ErrNotFound):
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeNotFound, errTokenNotFound))
	case err != nil:
		h.d.Log.Error("api token get", "err", err)
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeInternal, errInternal))
	}
	if cur.UserID != p.UserID && p.Role < auth.RoleAdmin {
		// Foreign tokens are indistinguishable from missing ones.
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeNotFound, errTokenNotFound))
	}
	e.Details["owner"] = cur.Username
	e.Details["name"] = cur.Name
	t, err := h.d.Tokens.Revoke(ctx, id, p.Username)
	switch {
	case errors.Is(err, apitokens.ErrNotFound):
		// Already revoked.
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeFailedPrecondition, errors.New("api token already revoked")))
	case err != nil:
		h.d.Log.Error("api token revoke", "err", err)
		return nil, h.finish(ctx, e, connect.NewError(connect.CodeInternal, errInternal))
	}
	if err := h.finish(ctx, e, nil); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RevokeAPITokenResponse{Token: toProto(t, cur.Username)}), nil
}

func fromProtoRole(r apiv1.Role) (auth.Role, error) {
	switch r {
	case apiv1.Role_ROLE_UNSPECIFIED:
		return auth.RoleNone, nil
	case apiv1.Role_ROLE_READONLY:
		return auth.RoleReadonly, nil
	case apiv1.Role_ROLE_OPERATOR:
		return auth.RoleOperator, nil
	case apiv1.Role_ROLE_ADMIN:
		return auth.RoleAdmin, nil
	}
	return auth.RoleNone, errInvalidRole
}

func ts(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func toProto(t sqlc.ApiToken, username string) *apiv1.APIToken {
	role, _ := auth.ParseRole(t.Role)
	return &apiv1.APIToken{
		Id: t.ID.String(), UserId: t.UserID.String(), Username: username, Name: t.Name,
		Role: role.Proto(), Dangerous: t.Dangerous, Prefix: t.Prefix,
		CreatedAt: timestamppb.New(t.CreatedAt), ExpiresAt: timestamppb.New(t.ExpiresAt),
		RevokedAt: ts(t.RevokedAt), LastUsedAt: ts(t.LastUsedAt), LastUsedIp: t.LastUsedIp, RevokedBy: t.RevokedBy,
	}
}
