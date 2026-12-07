package terminal

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// ErrServerNotFound is returned by ServerLookup for unknown servers.
var ErrServerNotFound = errors.New("server not found")

// ServerLookup returns the name of a registered server.
type ServerLookup interface {
	ServerName(ctx context.Context, id uuid.UUID) (string, error)
}

// AgentStatus reports the live state of agents (*gateway.Gateway).
type AgentStatus interface {
	IsConnected(agentID uuid.UUID) bool
	Capabilities(agentID uuid.UUID) (*agentv1.Capabilities, bool)
}

// PGServerLookup implements ServerLookup with the servers table.
type PGServerLookup struct{ q *sqlc.Queries }

// NewPGServerLookup returns a lookup on db.
func NewPGServerLookup(db sqlc.DBTX) *PGServerLookup { return &PGServerLookup{q: sqlc.New(db)} }

// ServerName implements ServerLookup.
func (l *PGServerLookup) ServerName(ctx context.Context, id uuid.UUID) (string, error) {
	s, err := l.q.GetServer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrServerNotFound
	}
	return s.Name, err
}

// ServiceOptions configures the Connect handler.
type ServiceOptions struct {
	Config  Config
	Tickets *TicketStore
	Store   Store
	Sealer  *crypto.Sealer
	Servers ServerLookup
	Agents  AgentStatus
	Audit   Auditor
	Log     *slog.Logger
	// FreshMFAWindow is how recent the last second factor verification must
	// be (auth.fresh_mfa_window).
	FreshMFAWindow time.Duration
	Now            func() time.Time
	// SessionToken returns the raw session token of a request; default
	// auth.TokenFrom (set by the auth interceptor).
	SessionToken func(ctx context.Context) string
}

// Service implements apiv1connect.TerminalServiceHandler.
type Service struct {
	o       ServiceOptions
	minRole auth.Role
}

var _ apiv1connect.TerminalServiceHandler = (*Service)(nil)

// Paging limits of ListSessions.
const (
	defaultPageSize = 50
	maxPageSize     = 200
)

// NewService returns the handler.
func NewService(o ServiceOptions) (*Service, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if o.Tickets == nil || o.Store == nil || o.Sealer == nil || o.Servers == nil || o.Agents == nil || o.Audit == nil {
		return nil, errors.New("terminal: incomplete service options")
	}
	if o.FreshMFAWindow <= 0 {
		return nil, errors.New("terminal: FreshMFAWindow is required")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.SessionToken == nil {
		o.SessionToken = auth.TokenFrom
	}
	role, _ := o.Config.Role()
	return &Service{o: o, minRole: role}, nil
}

func (s *Service) freshMFA(p auth.Principal) bool {
	return p.FreshMFA(s.o.Now(), s.o.FreshMFAWindow)
}

func actorEntry(ctx context.Context, p auth.Principal, action string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username,
		IP:          web.ClientIP(ctx),
		Action:      action,
	}
}

// deny audits a refused request and returns err.
func (s *Service) deny(ctx context.Context, e audit.Entry, result string, err *connect.Error) error {
	e.Result, e.Error = result, err.Message()
	if aerr := s.o.Audit.Write(ctx, e); aerr != nil {
		s.o.Log.Error("terminal audit failed", "action", e.Action, "err", aerr)
	}
	return err
}

// CreateTerminalTicket issues a one-time WebSocket ticket.
func (s *Service) CreateTerminalTicket(ctx context.Context, req *connect.Request[apiv1.CreateTerminalTicketRequest]) (*connect.Response[apiv1.CreateTerminalTicketResponse], error) {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	m := req.Msg
	e := actorEntry(ctx, p, "terminal.ticket.create")
	e.TargetKind, e.TargetID = "server", truncateStr(m.GetServerId(), 64)
	e.Details = map[string]any{"login_user": truncateStr(m.GetLoginUser(), 64), "cols": m.GetCols(), "rows": m.GetRows()}

	switch {
	case !s.o.Config.Enabled:
		return nil, s.deny(ctx, e, audit.ResultDenied, connect.NewError(connect.CodeFailedPrecondition, errors.New("the web terminal is disabled")))
	case p.Role < s.minRole:
		return nil, s.deny(ctx, e, audit.ResultDenied, connect.NewError(connect.CodePermissionDenied, errors.New("insufficient role")))
	case !s.freshMFA(p):
		return nil, s.deny(ctx, e, audit.ResultDenied, connect.NewError(connect.CodePermissionDenied, errors.New("fresh second factor required: verify your TOTP code again")))
	}
	serverID, err := uuid.Parse(m.GetServerId())
	if err != nil {
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid server id")))
	}
	cols, rows, err := NormalizeSize(m.GetCols(), m.GetRows())
	if err != nil {
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeInvalidArgument, err))
	}
	if err := ValidateLoginUser(m.GetLoginUser()); err != nil {
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeInvalidArgument, err))
	}
	name, err := s.o.Servers.ServerName(ctx, serverID)
	if errors.Is(err, ErrServerNotFound) {
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeNotFound, ErrServerNotFound))
	}
	if err != nil {
		s.o.Log.Error("terminal: server lookup", "err", err)
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeInternal, errors.New("internal error")))
	}
	e.Details["server_name"] = name
	if !s.o.Agents.IsConnected(serverID) {
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeUnavailable, errors.New("server is not connected")))
	}
	if caps, ok := s.o.Agents.Capabilities(serverID); !ok || !caps.GetTerminal() {
		return nil, s.deny(ctx, e, audit.ResultDenied, connect.NewError(connect.CodeFailedPrecondition, errors.New("the terminal is disabled by the server's local policy")))
	}
	token := s.o.SessionToken(ctx)
	if token == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	ticket, exp, err := s.o.Tickets.Issue(TicketClaims{
		UserID: p.UserID, Username: p.Username, ServerID: serverID, ServerName: name,
		Cols: cols, Rows: rows, LoginUser: m.GetLoginUser(),
		SessionHash: HashSession(token), ClientIP: web.ClientIP(ctx),
	})
	if errors.Is(err, ErrTooManyTickets) {
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeResourceExhausted, err))
	}
	if err != nil {
		s.o.Log.Error("terminal: issue ticket", "err", err)
		return nil, s.deny(ctx, e, audit.ResultError, connect.NewError(connect.CodeInternal, errors.New("internal error")))
	}
	e.Result = audit.ResultOK
	e.Details["expires_at"] = exp.UTC().Format(time.RFC3339)
	if err := s.o.Audit.Write(ctx, e); err != nil {
		s.o.Tickets.Revoke(ticket) // no terminal without audit record
		return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewResponse(&apiv1.CreateTerminalTicketResponse{
		Ticket: ticket, ExpiresAt: timestamppb.New(exp), WebsocketPath: WebSocketPath,
	}), nil
}

// ListSessions lists terminal sessions, newest first. Non-admins only see
// their own sessions.
func (s *Service) ListSessions(ctx context.Context, req *connect.Request[apiv1.ListTerminalSessionsRequest]) (*connect.Response[apiv1.ListTerminalSessionsResponse], error) {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	m := req.Msg
	var f SessionFilter
	var err error
	if m.GetServerId() != "" {
		if f.ServerID, err = uuid.Parse(m.GetServerId()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid server id"))
		}
	}
	if m.GetUserId() != "" {
		if f.UserID, err = uuid.Parse(m.GetUserId()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid user id"))
		}
	}
	if p.Role < auth.RoleAdmin {
		if f.UserID != uuid.Nil && f.UserID != p.UserID {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only admins can list sessions of other users"))
		}
		f.UserID = p.UserID
	}
	if m.GetPageToken() != "" {
		if f.BeforeID, err = decodePageToken(m.GetPageToken()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page token"))
		}
	}
	size := int(m.GetPageSize())
	switch {
	case size == 0:
		size = defaultPageSize
	case size > maxPageSize:
		size = maxPageSize
	}
	f.Limit = size + 1
	list, err := s.o.Store.ListSessions(ctx, f)
	if err != nil {
		s.o.Log.Error("terminal: list sessions", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	resp := &apiv1.ListTerminalSessionsResponse{}
	if len(list) > size {
		list = list[:size]
		resp.NextPageToken = encodePageToken(list[size-1].ID)
	}
	for _, x := range list {
		resp.Sessions = append(resp.Sessions, sessionToProto(x))
	}
	return connect.NewResponse(resp), nil
}

// GetRecording streams the asciicast recording of a session (admin only,
// audited).
func (s *Service) GetRecording(ctx context.Context, req *connect.Request[apiv1.GetTerminalRecordingRequest], out *connect.ServerStream[apiv1.TerminalRecordingChunk]) error {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	e := actorEntry(ctx, p, "terminal.recording.read")
	e.TargetKind, e.TargetID = "terminal_session", truncateStr(req.Msg.GetSessionId(), 64)
	switch {
	case p.Role < auth.RoleAdmin:
		return s.deny(ctx, e, audit.ResultDenied, connect.NewError(connect.CodePermissionDenied, errors.New("only admins can read terminal recordings")))
	case s.o.Config.RecordingFreshMFA && !s.freshMFA(p):
		return s.deny(ctx, e, audit.ResultDenied, connect.NewError(connect.CodePermissionDenied, errors.New("fresh second factor required: verify your TOTP code again")))
	}
	id, err := uuid.Parse(req.Msg.GetSessionId())
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session id"))
	}
	sess, err := s.o.Store.GetSession(ctx, id)
	if errors.Is(err, ErrSessionNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	if err != nil {
		s.o.Log.Error("terminal: get session", "err", err)
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	e.Details = map[string]any{"server_id": sess.ServerID.String(), "server_name": sess.ServerName, "session_user": sess.Username}
	e.Result = audit.ResultOK
	// Fail closed: no recording without audit record.
	if err := s.o.Audit.Write(ctx, e); err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	err = ReadRecording(ctx, s.o.Store, s.o.Sealer, id, 256<<10, func(b []byte) error {
		return out.Send(&apiv1.TerminalRecordingChunk{Data: b})
	})
	if err != nil {
		if ctx.Err() != nil {
			return connect.NewError(connect.CodeCanceled, ctx.Err())
		}
		s.o.Log.Error("terminal: read recording", "session", id, "err", err)
		return connect.NewError(connect.CodeDataLoss, fmt.Errorf("recording could not be read"))
	}
	return nil
}

func sessionToProto(x Session) *apiv1.TerminalSession {
	ps := &apiv1.TerminalSession{
		Id: x.ID.String(), ServerId: x.ServerID.String(), ServerName: x.ServerName, Username: x.Username,
		LoginUser: x.LoginUser, ClientIp: x.ClientIP, StartedAt: timestamppb.New(x.StartedAt),
		ExitCode: x.ExitCode, EndReason: x.EndReason,
		InputBytes: uint64(max(x.InputBytes, 0)), OutputBytes: uint64(max(x.OutputBytes, 0)),
		RecordingBytes: uint64(max(x.RecordingBytes, 0)), RecordingTruncated: x.RecordingTruncated,
		Cols: x.Cols, Rows: x.Rows,
	}
	if x.UserID != uuid.Nil {
		ps.UserId = x.UserID.String()
	}
	if x.EndedAt != nil {
		ps.EndedAt = timestamppb.New(*x.EndedAt)
	}
	return ps
}

func encodePageToken(id uuid.UUID) string { return base64.RawURLEncoding.EncodeToString(id[:]) }

func decodePageToken(t string) (uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(t)
	if err != nil {
		return uuid.Nil, err
	}
	return uuid.FromBytes(b)
}
