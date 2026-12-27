// Package accountsapi implements the Connect handlers of AccountService
// (local users, groups, sudo and authorized_keys on a server) and
// SSHKeyLibraryService (key library, assignments, sync) on top of
// panel/internal/accounts (Phase 1 step 8).
//
// Authorization (Policy, merged into the panel's policy table):
//
//	ListServerUsers, ListServerGroups, ListAuthorizedKeys,
//	ListKeys, ListAssignments                                    readonly
//	SetAuthorizedKeys, CreateKey, UpdateKey, DeleteKey,
//	AssignKey, UnassignKey, Sync                                 admin + fresh second factor
//	                                                             (dangerous API tokens only)
//	CreateServerUser, ModifyServerUser, SetServerSudo            admin (+ fresh second factor,
//	                                                             accounts.fresh_mfa_for_user_changes)
//	DeleteServerUser                                             admin + confirm_name + fresh second factor
//
// Every state-changing call is written to the audit log with its result
// (library calls atomically with the change, see accounts.Library).
package accountsapi

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of both services. The panel merges it
// into api.Policy() (default deny for missing procedures).
func Policy() map[string]auth.Access {
	ro := auth.Access{MinRole: auth.RoleReadonly}
	admin := auth.Access{MinRole: auth.RoleAdmin}
	return map[string]auth.Access{
		apiv1connect.AccountServiceListServerUsersProcedure:    ro,
		apiv1connect.AccountServiceListServerGroupsProcedure:   ro,
		apiv1connect.AccountServiceListAuthorizedKeysProcedure: ro,
		apiv1connect.AccountServiceSetAuthorizedKeysProcedure:  admin,
		apiv1connect.AccountServiceCreateServerUserProcedure:   admin,
		apiv1connect.AccountServiceModifyServerUserProcedure:   admin,
		apiv1connect.AccountServiceSetServerSudoProcedure:      admin,
		apiv1connect.AccountServiceDeleteServerUserProcedure:   admin,

		apiv1connect.SSHKeyLibraryServiceListKeysProcedure:        ro,
		apiv1connect.SSHKeyLibraryServiceListAssignmentsProcedure: ro,
		apiv1connect.SSHKeyLibraryServiceCreateKeyProcedure:       admin,
		apiv1connect.SSHKeyLibraryServiceUpdateKeyProcedure:       admin,
		apiv1connect.SSHKeyLibraryServiceDeleteKeyProcedure:       admin,
		apiv1connect.SSHKeyLibraryServiceAssignKeyProcedure:       admin,
		apiv1connect.SSHKeyLibraryServiceUnassignKeyProcedure:     admin,
		apiv1connect.SSHKeyLibraryServiceSyncProcedure:            admin,
	}
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

func freshMFA(p auth.Principal, now time.Time, window time.Duration) bool {
	return p.FreshMFA(now, window)
}

// freshMFACtx checks Principal.FreshMFA and additionally rejects non-dangerous
// API tokens even if a caller constructed a principal with a recent MFAAt.
func freshMFACtx(ctx context.Context, p auth.Principal, now time.Time, window time.Duration) bool {
	if tok, ok := auth.APITokenFrom(ctx); ok && !tok.Dangerous {
		return false
	}
	return freshMFA(p, now, window)
}

// authorizeAdminFreshMFA enforces RoleAdmin, a fresh second factor, and the
// dangerous flag for API-token-authenticated callers.
func authorizeAdminFreshMFA(ctx context.Context, now time.Time, window time.Duration) error {
	p, _ := auth.PrincipalFrom(ctx)
	if p.Role < auth.RoleAdmin {
		return connect.NewError(connect.CodePermissionDenied, errors.New("admin role required"))
	}
	if !freshMFACtx(ctx, p, now, window) {
		return auth.FreshMFAError()
	}
	return nil
}

func validIDOrEmpty(s string) string {
	if id, err := uuid.Parse(s); err == nil && id != uuid.Nil {
		return id.String()
	}
	return ""
}

func actor(ctx context.Context) accounts.Actor {
	p, _ := auth.PrincipalFrom(ctx)
	return accounts.Actor{UserID: p.UserID, Username: p.Username, IP: web.ClientIP(ctx)}
}

func actorEntry(ctx context.Context, action string) audit.Entry {
	p, _ := auth.PrincipalFrom(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, Result: audit.ResultOK,
		Details: map[string]any{},
	}
}

func invalidArg(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalidArg(errors.New("invalid " + what))
	}
	return id, nil
}

func parseOptionalID(s, what string) (uuid.NullUUID, error) {
	if s == "" {
		return uuid.NullUUID{}, nil
	}
	id, err := parseID(s, what)
	return uuid.NullUUID{UUID: id, Valid: err == nil}, err
}

// mapError maps package errors to Connect errors. Unknown errors are logged
// and returned as "internal error".
func mapError(log *slog.Logger, err error) error {
	if err == nil {
		return nil
	}
	var (
		cerr *connect.Error
		ie   *accounts.InvalidError
		re   *accounts.RejectedError
		ae   *accounts.ActionError
	)
	switch {
	case errors.As(err, &cerr):
		return cerr
	case errors.As(err, &ie):
		return connect.NewError(connect.CodeInvalidArgument, ie)
	case errors.Is(err, accounts.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, accounts.ErrAlreadyExists):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, accounts.ErrPrecondition):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, accounts.ErrNotConnected):
		return connect.NewError(connect.CodeUnavailable, accounts.ErrNotConnected)
	case errors.Is(err, accounts.ErrUsersDisabled):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.As(err, &re):
		switch {
		case strings.HasPrefix(re.Reason, "denied by local policy"):
			return connect.NewError(connect.CodeFailedPrecondition, re)
		case strings.HasPrefix(re.Reason, "invalid parameters"):
			return connect.NewError(connect.CodeInvalidArgument, re)
		case strings.HasPrefix(re.Reason, "unsupported action"):
			return connect.NewError(connect.CodeUnimplemented, errors.New("the agent does not support user management (update the agent)"))
		}
		return connect.NewError(connect.CodeFailedPrecondition, re)
	case errors.As(err, &ae):
		if ae.Canceled {
			return connect.NewError(connect.CodeCanceled, ae)
		}
		lower := strings.ToLower(ae.Msg)
		code := connect.CodeUnknown
		switch {
		case strings.Contains(lower, "does not exist"), strings.Contains(lower, "not found"), strings.Contains(lower, "no such"):
			code = connect.CodeNotFound
		case strings.Contains(lower, "already exists"), strings.Contains(lower, "in use"):
			code = connect.CodeAlreadyExists
		case strings.Contains(lower, "protected"), strings.Contains(lower, "logged in"):
			code = connect.CodeFailedPrecondition
		case strings.Contains(lower, "invalid"):
			code = connect.CodeInvalidArgument
		}
		return connect.NewError(code, ae)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("agent did not answer in time"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	if log != nil {
		log.Error("accounts api", "err", err)
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func errorMessage(err error) string {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return cerr.Message()
	}
	return err.Error()
}
