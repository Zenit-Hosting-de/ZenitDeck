// Package gameserversapi implements the Connect handlers of
// GameserverService (proto/zenitdeck/api/v1/gameservers.proto) on top of
// panel/internal/gameservers, and the live console WebSocket
// /ws/gameservers/console (ws.go).
//
// Access (Policy): ListTemplates, ListInstances and GetInstance are
// read-only; every other call is operator (console calls additionally
// gameservers.console.min_role). DeleteInstance is a dangerous action
// (SECURITY.md 4.6): it needs confirm_name and a fresh second factor (a
// session with a recent TOTP verification or an API token with the
// dangerous flag).
//
// Every state-changing call is audited with its result. Secret setting
// values never appear in responses or audit details (only setting keys).
package gameserversapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of GameserverService (merge into
// api.Policy()).
func Policy() map[string]auth.Access {
	ro := auth.Access{MinRole: auth.RoleReadonly}
	op := auth.Access{MinRole: auth.RoleOperator}
	return map[string]auth.Access{
		apiv1connect.GameserverServiceListTemplatesProcedure:       ro,
		apiv1connect.GameserverServiceListInstancesProcedure:       ro,
		apiv1connect.GameserverServiceGetInstanceProcedure:         ro,
		apiv1connect.GameserverServiceCreateInstanceProcedure:      op,
		apiv1connect.GameserverServiceUpdateInstanceProcedure:      op,
		apiv1connect.GameserverServiceDeleteInstanceProcedure:      op,
		apiv1connect.GameserverServiceStartInstanceProcedure:       op,
		apiv1connect.GameserverServiceStopInstanceProcedure:        op,
		apiv1connect.GameserverServiceRestartInstanceProcedure:     op,
		apiv1connect.GameserverServiceUpdateGameProcedure:          op,
		apiv1connect.GameserverServiceCheckGameUpdatesProcedure:    op,
		apiv1connect.GameserverServiceSendConsoleCommandProcedure:  op,
		apiv1connect.GameserverServiceCreateConsoleTicketProcedure: op,
	}
}

// ServerStore looks up servers (*sqlc.Queries).
type ServerStore interface {
	GetServer(ctx context.Context, id uuid.UUID) (sqlc.Server, error)
}

var _ ServerStore = (*sqlc.Queries)(nil)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Options configures the handlers.
type Options struct {
	Service *gameservers.Service
	Servers ServerStore
	Audit   Auditor
	// Tickets issues console tickets (nil: CreateConsoleTicket is
	// Unavailable).
	Tickets *TicketStore
	// SessionToken returns the session token of a Connect request (default
	// auth.TokenFrom); console tickets are bound to it.
	SessionToken func(ctx context.Context) string
	// FreshMFAWindow is auth.fresh_mfa_window (DeleteInstance).
	FreshMFAWindow time.Duration
	Log            *slog.Logger
}

// Service implements GameserverServiceHandler.
type Service struct {
	o   Options
	cfg gameservers.Config
	now func() time.Time
}

var _ apiv1connect.GameserverServiceHandler = (*Service)(nil)

// New returns the handlers.
func New(o Options) (*Service, error) {
	if o.Service == nil || o.Servers == nil || o.Audit == nil {
		return nil, errors.New("gameserversapi: service, servers and auditor are required")
	}
	if o.FreshMFAWindow <= 0 {
		return nil, errors.New("gameserversapi: FreshMFAWindow must be positive")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.SessionToken == nil {
		o.SessionToken = auth.TokenFrom
	}
	return &Service{o: o, cfg: o.Service.Config(), now: time.Now}, nil
}

func (s *Service) enabled() error {
	if !s.cfg.Enabled {
		return connect.NewError(connect.CodeUnavailable, errors.New("gameservers are disabled"))
	}
	return nil
}

// errServerNotFound returns a new error per call: a shared *connect.Error
// would be shared mutable state (its metadata map is filled lazily by
// interceptors and handlers).
func errServerNotFound() error {
	return connect.NewError(connect.CodeNotFound, errors.New("server not found"))
}

func (s *Service) server(ctx context.Context, id uuid.UUID) (sqlc.Server, error) {
	srv, err := s.o.Servers.GetServer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Server{}, errServerNotFound()
	}
	if err != nil {
		return sqlc.Server{}, s.internal("get server", err)
	}
	return srv, nil
}

// toConnect maps package errors to Connect errors.
func (s *Service) toConnect(err error) error {
	var cerr *connect.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cerr):
		return err
	case errors.Is(err, gameservers.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, gameservers.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, gameservers.ErrStale):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, gameservers.ErrConflict):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, gameservers.ErrState):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, gameservers.ErrLimit):
		return connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, gameservers.ErrNotConnected):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, gameservers.ErrRejected):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the agent did not answer in time"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return s.internal("gameservers", err)
}

// fail audits a failed request (result error / denied) and returns the
// Connect error.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	cerr := s.toConnect(err)
	msg := "internal error"
	var ce *connect.Error
	if errors.As(cerr, &ce) {
		msg = ce.Message()
	}
	e.Result, e.Error = audit.ResultError, msg
	if ce != nil && ce.Code() == connect.CodePermissionDenied {
		e.Result = audit.ResultDenied
	}
	s.write(ctx, e)
	return cerr
}

// ok audits a successful request.
func (s *Service) ok(ctx context.Context, e audit.Entry) {
	e.Result = audit.ResultOK
	s.write(ctx, e)
}

func cleanAuditEntry(e audit.Entry) audit.Entry {
	e.Actor = textutil.Clean(e.Actor, audit.MaxFieldLen)
	e.IP = textutil.Clean(e.IP, audit.MaxFieldLen)
	e.Action = textutil.Clean(e.Action, audit.MaxFieldLen)
	e.TargetKind = textutil.Clean(e.TargetKind, audit.MaxFieldLen)
	e.TargetID = textutil.Clean(e.TargetID, audit.MaxFieldLen)
	e.Error = textutil.Clean(e.Error, audit.MaxErrorLen)
	e.Details = textutil.CleanMap(e.Details, audit.MaxDetailValueLen)
	return e
}

func (s *Service) write(ctx context.Context, e audit.Entry) {
	if err := s.o.Audit.Write(ctx, cleanAuditEntry(e)); err != nil {
		s.o.Log.Error("audit failed", "action", e.Action, "err", err)
	}
}

func (s *Service) internal(what string, err error) error {
	s.o.Log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// requireFreshMFA enforces a recent second factor for dangerous actions.
func (s *Service) requireFreshMFA(ctx context.Context) error {
	if !principal(ctx).FreshMFA(s.now(), s.o.FreshMFAWindow) {
		return auth.FreshMFAError()
	}
	return nil
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseID(raw, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalid(fmt.Errorf("invalid %s", what))
	}
	return id, nil
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func actor(ctx context.Context) gameservers.Actor {
	p := principal(ctx)
	return gameservers.Actor{Name: p.Username, UserID: p.UserID}
}

func call(ctx context.Context, auditID string) gameservers.Call {
	return gameservers.Call{RequestedBy: principal(ctx).Username, AuditID: auditID}
}

func actorEntry(ctx context.Context, action, kind, id string) audit.Entry {
	p := principal(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}

func unavailable(what string) error {
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s is not available", what))
}

// consoleRole checks gameservers.console.min_role.
func (s *Service) consoleRole(ctx context.Context) error {
	minRole, err := s.cfg.ConsoleMinRole()
	if err != nil {
		return s.internal("console role", err)
	}
	if principal(ctx).Role < minRole {
		return connect.NewError(connect.CodePermissionDenied, errors.New("insufficient role for the gameserver console"))
	}
	return nil
}
