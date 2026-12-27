// Package containersapi implements the Connect handlers of ContainerService
// and ComposeService (proto/zenitdeck/api/v1/containers.proto) on top of
// panel/internal/containers, and the WebSocket endpoints for container logs
// and exec (ws.go).
//
// Access (Policy): lists, inspect, stats, ComposePs and stack reads are
// read-only; container lifecycle, image pull/remove/prune, the image update
// check and stream tickets are operator (exec tickets additionally need
// containers.streams.exec_min_role, default admin, and a fresh second
// factor); stack changes, deploys and stops are admin. Stacks with
// privileged features need allow_privileged and a fresh second factor
// (privileged policy override). RemoveContainer, DeleteStack and StopStack
// with remove_volumes are dangerous actions (SECURITY.md 4.6): they need
// confirm_name and a fresh second factor (a session with a recent TOTP
// verification or an API token with the dangerous flag).
//
// Every state-changing call is audited with its result. Stack environment
// values never appear in responses or audit details (only the variable
// names); the compose file is audited as SHA-256 and size.
package containersapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of ContainerService and ComposeService
// (merge into api.Policy()).
func Policy() map[string]auth.Access {
	ro := auth.Access{MinRole: auth.RoleReadonly}
	op := auth.Access{MinRole: auth.RoleOperator}
	ad := auth.Access{MinRole: auth.RoleAdmin}
	return map[string]auth.Access{
		apiv1connect.ContainerServiceGetRuntimeProcedure:                  ro,
		apiv1connect.ContainerServiceListContainersProcedure:              ro,
		apiv1connect.ContainerServiceInspectContainerProcedure:            ro,
		apiv1connect.ContainerServiceListImagesProcedure:                  ro,
		apiv1connect.ContainerServiceListVolumesProcedure:                 ro,
		apiv1connect.ContainerServiceListNetworksProcedure:                ro,
		apiv1connect.ContainerServiceGetContainerStatsProcedure:           ro,
		apiv1connect.ContainerServiceStartContainerProcedure:              op,
		apiv1connect.ContainerServiceStopContainerProcedure:               op,
		apiv1connect.ContainerServiceRestartContainerProcedure:            op,
		apiv1connect.ContainerServiceRemoveContainerProcedure:             op,
		apiv1connect.ContainerServicePullImageProcedure:                   op,
		apiv1connect.ContainerServiceRemoveImageProcedure:                 op,
		apiv1connect.ContainerServicePruneImagesProcedure:                 op,
		apiv1connect.ContainerServiceCreateContainerStreamTicketProcedure: op,
		apiv1connect.ContainerServiceStartImageUpdateCheckProcedure:       op,

		apiv1connect.ComposeServiceListStacksProcedure:      ro,
		apiv1connect.ComposeServiceGetStackProcedure:        ro,
		apiv1connect.ComposeServiceListDeploymentsProcedure: ro,
		apiv1connect.ComposeServiceComposePsProcedure:       ro,
		apiv1connect.ComposeServiceCreateStackProcedure:     ad,
		apiv1connect.ComposeServiceUpdateStackProcedure:     ad,
		apiv1connect.ComposeServiceDeleteStackProcedure:     ad,
		apiv1connect.ComposeServiceDeployStackProcedure:     ad,
		apiv1connect.ComposeServiceStopStackProcedure:       ad,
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
	Service *containers.Service
	// Library and Runner are required by ComposeService (nil: its calls
	// return Unavailable).
	Library *containers.Library
	Runner  *containers.Runner
	// Jobs and JobsDB enqueue the image update check (nil: Unavailable).
	Jobs   containers.Enqueuer
	JobsDB sqlc.DBTX
	// Tickets issues stream tickets (nil: CreateContainerStreamTicket is
	// Unavailable).
	Tickets *TicketStore
	Servers ServerStore
	Audit   Auditor
	// SessionToken returns the session token of a Connect request (default
	// auth.TokenFrom); stream tickets are bound to it.
	SessionToken func(ctx context.Context) string
	// FreshMFAWindow is auth.fresh_mfa_window.
	FreshMFAWindow time.Duration
	Log            *slog.Logger
}

// Service implements ContainerServiceHandler and ComposeServiceHandler.
type Service struct {
	o   Options
	cfg containers.Config
	now func() time.Time
}

var (
	_ apiv1connect.ContainerServiceHandler = (*Service)(nil)
	_ apiv1connect.ComposeServiceHandler   = (*Service)(nil)
)

// New returns the handlers.
func New(o Options) (*Service, error) {
	if o.Service == nil || o.Servers == nil || o.Audit == nil {
		return nil, errors.New("containersapi: service, servers and auditor are required")
	}
	if o.FreshMFAWindow <= 0 {
		return nil, errors.New("containersapi: FreshMFAWindow must be positive")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.SessionToken == nil {
		o.SessionToken = auth.TokenFrom
	}
	return &Service{o: o, cfg: o.Service.Config(), now: time.Now}, nil
}

var errServerNotFound = connect.NewError(connect.CodeNotFound, errors.New("server not found"))

func (s *Service) server(ctx context.Context, id uuid.UUID) (sqlc.Server, error) {
	srv, err := s.o.Servers.GetServer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Server{}, errServerNotFound
	}
	if err != nil {
		return sqlc.Server{}, s.internal("get server", err)
	}
	return srv, nil
}

// serverCall parses and checks the server id and returns the agent call.
func (s *Service) serverCall(ctx context.Context, raw string, auditID string) (containers.Call, error) {
	id, err := parseID(raw, "server id")
	if err != nil {
		return containers.Call{}, err
	}
	if _, err := s.server(ctx, id); err != nil {
		return containers.Call{}, err
	}
	return containers.Call{ServerID: id, RequestedBy: principal(ctx).Username, AuditID: auditID}, nil
}

// toConnect maps package errors to Connect errors.
func (s *Service) toConnect(err error) error {
	var cerr *connect.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cerr):
		return err
	case errors.Is(err, containers.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, containers.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, containers.ErrConflict):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, containers.ErrPrivileged):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, containers.ErrNotConnected):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, containers.ErrRejected):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, containers.ErrUnsupported):
		return connect.NewError(connect.CodeUnimplemented, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the agent did not answer in time"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return s.internal("containers", err)
}

// fail audits a failed request (result error) and returns the Connect error.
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

// privilegedGuard enforces the privileged policy override: privileged
// stacks need a fresh second factor (the caller already set
// allow_privileged, the library checks that flag).
func (s *Service) privilegedGuard(ctx context.Context, e audit.Entry) func(a containers.Analysis) error {
	return func(a containers.Analysis) error {
		e.Details["privileged"] = a.Privileged
		if !a.Privileged {
			return nil
		}
		e.Details["privileged_reasons"] = a.Reasons
		if !principal(ctx).FreshMFA(s.now(), s.o.FreshMFAWindow) {
			return connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("privileged stack: %w", auth.ErrFreshMFARequired))
		}
		return nil
	}
}

// requireFreshMFA enforces a recent second factor for dangerous actions.
func (s *Service) requireFreshMFA(ctx context.Context) error {
	if !principal(ctx).FreshMFA(s.now(), s.o.FreshMFAWindow) {
		return auth.FreshMFAError()
	}
	return nil
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalid(fmt.Errorf("invalid %s", what))
	}
	return id, nil
}

func parseIDs(in []string, what string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(in))
	for _, x := range in {
		id, err := parseID(x, what)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func actor(ctx context.Context) containers.Actor {
	p := principal(ctx)
	return containers.Actor{Name: p.Username, UserID: p.UserID}
}

func actorEntry(ctx context.Context, action, kind, id string) audit.Entry {
	p := principal(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// jobsUnavailable is returned when an optional dependency is not wired.
func unavailable(what string) error {
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s is not available", what))
}
