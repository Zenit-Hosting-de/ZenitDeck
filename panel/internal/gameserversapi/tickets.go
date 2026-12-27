package gameserversapi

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
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// ConsolePath is the WebSocket path of the live console.
const ConsolePath = "/ws/gameservers/console"

// ticketPrefix marks gameserver console tickets.
const ticketPrefix = "zdgt_"

// Ticket errors.
var (
	ErrTicketInvalid  = errors.New("invalid or used ticket")
	ErrTicketExpired  = errors.New("ticket expired")
	ErrTicketMismatch = errors.New("ticket does not belong to this session")
	ErrTooManyTickets = errors.New("too many outstanding console tickets")
)

// ConsoleClaims is what a console ticket authorizes.
type ConsoleClaims struct {
	UserID       uuid.UUID
	Username     string
	Role         auth.Role
	ServerID     uuid.UUID
	InstanceID   uuid.UUID
	InstanceName string
	TailLines    uint32
	SessionHash  [sha256.Size]byte
	ClientIP     string
}

// RedeemCheck is what the WebSocket request presents.
type RedeemCheck struct {
	SessionToken string
	ClientIP     string
	UserID       uuid.UUID
	Path         string
}

type ticketEntry struct {
	claims  ConsoleClaims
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

// NewTicketStore returns a store configured from gameservers.console.
func NewTicketStore(c gameservers.ConsoleConfig) *TicketStore {
	return &TicketStore{ttl: c.TicketTTL.Duration, max: c.MaxTickets, maxUser: c.MaxTicketsPerUser, now: time.Now,
		tickets: map[[sha256.Size]byte]ticketEntry{}}
}

// HashSession returns the hash a ticket is bound to.
func HashSession(token string) [sha256.Size]byte { return sha256.Sum256([]byte(token)) }

// Issue creates a ticket.
func (s *TicketStore) Issue(c ConsoleClaims) (string, time.Time, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	ticket := ticketPrefix + base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	exp := now.Add(s.ttl)
	s.mu.Lock()
	defer s.mu.Unlock()
	perUser := 0
	for k, e := range s.tickets {
		if !now.Before(e.expires) {
			delete(s.tickets, k)
			continue
		}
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
func (s *TicketStore) Redeem(ticket string, chk RedeemCheck) (ConsoleClaims, error) {
	if !strings.HasPrefix(ticket, ticketPrefix) || len(ticket) != len(ticketPrefix)+43 {
		return ConsoleClaims{}, ErrTicketInvalid
	}
	key := sha256.Sum256([]byte(ticket))
	now := s.now()
	s.mu.Lock()
	e, ok := s.tickets[key]
	delete(s.tickets, key)
	s.mu.Unlock()
	switch {
	case !ok:
		return ConsoleClaims{}, ErrTicketInvalid
	case !now.Before(e.expires):
		return ConsoleClaims{}, ErrTicketExpired
	}
	sh := HashSession(chk.SessionToken)
	if chk.SessionToken == "" || subtle.ConstantTimeCompare(sh[:], e.claims.SessionHash[:]) != 1 ||
		chk.ClientIP != e.claims.ClientIP || chk.UserID != e.claims.UserID || chk.Path != ConsolePath {
		return ConsoleClaims{}, ErrTicketMismatch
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

// CreateConsoleTicket implements GameserverServiceHandler.
func (s *Service) CreateConsoleTicket(ctx context.Context, req *connect.Request[apiv1.CreateGameserverConsoleTicketRequest]) (*connect.Response[apiv1.CreateGameserverConsoleTicketResponse], error) {
	m := req.Msg
	p := principal(ctx)
	e := actorEntry(ctx, "gameserver.console_ticket.create", "gameserver", m.GetId())
	if err := s.enabled(); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if s.o.Tickets == nil {
		return nil, s.fail(ctx, e, unavailable("the gameserver console"))
	}
	if err := s.consoleRole(ctx); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	id, err := parseID(m.GetId(), "instance id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	cc := s.cfg.Console
	tail := m.GetTailLines()
	if tail == 0 {
		tail = cc.TailDefault
	}
	if tail > cc.TailMax {
		return nil, s.fail(ctx, e, invalid(fmt.Errorf("tail_lines must be at most %d", cc.TailMax)))
	}
	inst, err := s.o.Service.Get(ctx, id)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["name"], e.Details["server_id"] = inst.Name, inst.ServerID.String()
	if !inst.Operable() {
		return nil, s.fail(ctx, e, fmt.Errorf("%w: the instance is %s", gameservers.ErrState, inst.State))
	}
	if !s.o.Service.IsConnected(inst.ServerID) {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeUnavailable, errors.New("server is not connected")))
	}
	token := s.o.SessionToken(ctx)
	if token == "" {
		// API tokens have no session to bind a ticket to.
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated))
	}
	cl := ConsoleClaims{UserID: p.UserID, Username: p.Username, Role: p.Role, ServerID: inst.ServerID, InstanceID: inst.ID,
		InstanceName: inst.Name, TailLines: tail, SessionHash: HashSession(token), ClientIP: web.ClientIP(ctx)}
	ticket, exp, err := s.o.Tickets.Issue(cl)
	if errors.Is(err, ErrTooManyTickets) {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeResourceExhausted, err))
	}
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Result = audit.ResultOK
	e.Details["expires_at"] = exp.UTC().Format(time.RFC3339)
	if err := s.o.Audit.Write(ctx, cleanAuditEntry(e)); err != nil {
		s.o.Tickets.Revoke(ticket) // no console without audit record
		return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewResponse(&apiv1.CreateGameserverConsoleTicketResponse{Ticket: ticket, ExpiresAt: timestamppb.New(exp), Path: ConsolePath}), nil
}
