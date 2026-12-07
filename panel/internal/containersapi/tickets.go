package containersapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// WebSocket paths of the container streams (mount both on the panel mux with
// the same WSHandler).
const (
	LogsPath = "/ws/containers/logs"
	ExecPath = "/ws/containers/exec"
)

// ticketPrefix marks container stream tickets.
const ticketPrefix = "zdct_"

// Ticket errors.
var (
	ErrTicketInvalid  = errors.New("invalid or used ticket")
	ErrTicketExpired  = errors.New("ticket expired")
	ErrTicketMismatch = errors.New("ticket does not belong to this session")
	ErrTooManyTickets = errors.New("too many outstanding stream tickets")
)

// StreamClaims is what a stream ticket authorizes.
type StreamClaims struct {
	Kind        apiv1.ContainerStreamKind
	UserID      uuid.UUID
	Username    string
	Role        auth.Role
	ServerID    uuid.UUID
	ServerName  string
	ContainerID string
	// Logs.
	TailLines  uint32
	Timestamps bool
	// Exec.
	Command    []string
	User       string
	Cols, Rows uint32

	SessionHash [sha256.Size]byte
	ClientIP    string
}

// Path returns the WebSocket path of the claims' kind.
func (c StreamClaims) Path() string {
	if c.Kind == apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC {
		return ExecPath
	}
	return LogsPath
}

// RedeemCheck is what the WebSocket request presents.
type RedeemCheck struct {
	SessionToken string
	ClientIP     string
	UserID       uuid.UUID
	Path         string
}

type ticketEntry struct {
	claims  StreamClaims
	expires time.Time
}

// TicketStore keeps outstanding single-use tickets in memory (SHA-256 of the
// ticket only).
type TicketStore struct {
	ttl     time.Duration
	max     int
	maxUser int
	now     func() time.Time

	mu      sync.Mutex
	tickets map[[sha256.Size]byte]ticketEntry
}

// NewTicketStore returns a store issuing tickets valid for ttl.
func NewTicketStore(ttl time.Duration, maxTickets, maxPerUser int) *TicketStore {
	return &TicketStore{ttl: ttl, max: maxTickets, maxUser: maxPerUser, now: time.Now, tickets: map[[sha256.Size]byte]ticketEntry{}}
}

// HashSession returns the hash a ticket is bound to.
func HashSession(token string) [sha256.Size]byte { return sha256.Sum256([]byte(token)) }

// Issue creates a ticket.
func (s *TicketStore) Issue(c StreamClaims) (string, time.Time, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	ticket := ticketPrefix + base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	exp := now.Add(s.ttl)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.tickets {
		if !now.Before(e.expires) {
			delete(s.tickets, k)
		}
	}
	perUser := 0
	for _, e := range s.tickets {
		if e.claims.UserID == c.UserID {
			perUser++
		}
	}
	if len(s.tickets) >= s.max || perUser >= s.maxUser {
		return "", time.Time{}, ErrTooManyTickets
	}
	s.tickets[sha256.Sum256([]byte(ticket))] = ticketEntry{claims: c, expires: exp}
	return ticket, exp, nil
}

// Redeem consumes a ticket (also when the checks fail) and returns its claims.
func (s *TicketStore) Redeem(ticket string, chk RedeemCheck) (StreamClaims, error) {
	if !strings.HasPrefix(ticket, ticketPrefix) || len(ticket) != len(ticketPrefix)+43 {
		return StreamClaims{}, ErrTicketInvalid
	}
	key := sha256.Sum256([]byte(ticket))
	now := s.now()
	s.mu.Lock()
	e, ok := s.tickets[key]
	delete(s.tickets, key)
	s.mu.Unlock()
	switch {
	case !ok:
		return StreamClaims{}, ErrTicketInvalid
	case !now.Before(e.expires):
		return StreamClaims{}, ErrTicketExpired
	}
	sh := HashSession(chk.SessionToken)
	if chk.SessionToken == "" || subtle.ConstantTimeCompare(sh[:], e.claims.SessionHash[:]) != 1 ||
		chk.ClientIP != e.claims.ClientIP || chk.UserID != e.claims.UserID || chk.Path != e.claims.Path() {
		return StreamClaims{}, ErrTicketMismatch
	}
	return e.claims, nil
}

// Revoke drops a ticket.
func (s *TicketStore) Revoke(ticket string) {
	key := sha256.Sum256([]byte(ticket))
	s.mu.Lock()
	delete(s.tickets, key)
	s.mu.Unlock()
}

// CreateContainerStreamTicket implements ContainerServiceHandler.
func (s *Service) CreateContainerStreamTicket(ctx context.Context, req *connect.Request[apiv1.CreateContainerStreamTicketRequest]) (*connect.Response[apiv1.CreateContainerStreamTicketResponse], error) {
	m := req.Msg
	p := principal(ctx)
	e := actorEntry(ctx, "container.stream_ticket.create", "server", m.GetServerId())
	e.Details["kind"], e.Details["container"] = m.GetKind().String(), m.GetContainerId()
	if s.o.Tickets == nil {
		return nil, s.fail(ctx, e, unavailable("container streams"))
	}
	cl := StreamClaims{Kind: m.GetKind(), UserID: p.UserID, Username: p.Username, Role: p.Role, ContainerID: m.GetContainerId(), ClientIP: web.ClientIP(ctx)}
	sc := s.cfg.Streams
	switch m.GetKind() {
	case apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS:
		cl.TailLines, cl.Timestamps = m.GetTailLines(), m.GetTimestamps()
		if cl.TailLines == 0 {
			cl.TailLines = sc.LogTailDefault
		}
		if cl.TailLines > sc.LogTailMax {
			return nil, s.fail(ctx, e, invalid(fmt.Errorf("tail_lines must be at most %d", sc.LogTailMax)))
		}
	case apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC:
		minRole, _ := s.cfg.ExecMinRole()
		if p.Role < minRole {
			return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("insufficient role for exec")))
		}
		if sc.ExecRequireFreshMFA && !p.FreshMFA(s.now(), s.o.FreshMFAWindow) {
			return nil, s.fail(ctx, e, connect.NewError(connect.CodePermissionDenied, errors.New("fresh second factor required: verify your TOTP code again")))
		}
		cl.Command, cl.User = m.GetCommand(), m.GetUser()
		if len(cl.Command) == 0 {
			cl.Command = []string{"/bin/sh"}
		}
		if err := containers.ValidateExecCommand(cl.Command); err != nil {
			return nil, s.fail(ctx, e, err)
		}
		if err := containers.ValidateExecUser(cl.User); err != nil {
			return nil, s.fail(ctx, e, err)
		}
		cl.Cols, cl.Rows = m.GetCols(), m.GetRows()
		if cl.Cols == 0 {
			cl.Cols = 80
		}
		if cl.Rows == 0 {
			cl.Rows = 24
		}
		if cl.Cols > 1000 || cl.Rows > 1000 {
			return nil, s.fail(ctx, e, invalid(errors.New("cols and rows must be at most 1000")))
		}
		e.Details["command"], e.Details["user"] = cl.Command, cl.User
	default:
		return nil, s.fail(ctx, e, invalid(errors.New("kind must be LOGS or EXEC")))
	}
	if err := containers.ValidateContainerRef(cl.ContainerID); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	srv, err := s.server(ctx, id)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	cl.ServerID, cl.ServerName = id, srv.Name
	if !s.o.Service.IsConnected(id) {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeUnavailable, errors.New("server is not connected")))
	}
	token := s.o.SessionToken(ctx)
	if token == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	cl.SessionHash = HashSession(token)
	ticket, exp, err := s.o.Tickets.Issue(cl)
	if errors.Is(err, ErrTooManyTickets) {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeResourceExhausted, err))
	}
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Result = audit.ResultOK
	e.Details["expires_at"] = exp.UTC().Format(time.RFC3339)
	if err := s.o.Audit.Write(ctx, e); err != nil {
		s.o.Tickets.Revoke(ticket) // no stream without audit record
		return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewResponse(&apiv1.CreateContainerStreamTicketResponse{Ticket: ticket, ExpiresAt: timestamppb.New(exp), Path: cl.Path()}), nil
}
