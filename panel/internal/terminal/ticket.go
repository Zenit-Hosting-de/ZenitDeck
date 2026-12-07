package terminal

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// TicketPrefix marks terminal tickets (helps secret scanners and log review).
const TicketPrefix = "zdtt_"

// Ticket errors. They are deliberately not distinguished towards the client.
var (
	ErrTicketInvalid  = errors.New("terminal ticket invalid or already used")
	ErrTicketExpired  = errors.New("terminal ticket expired")
	ErrTicketMismatch = errors.New("terminal ticket does not match the request")
	ErrTooManyTickets = errors.New("too many outstanding terminal tickets")
)

// TicketClaims is what a ticket authorizes. It is fixed when the ticket is
// issued by CreateTerminalTicket.
type TicketClaims struct {
	UserID   uuid.UUID
	Username string
	ServerID uuid.UUID
	// ServerName is the name at issuance (stored with the session).
	ServerName string
	Cols, Rows uint32
	LoginUser  string
	// SessionHash is SHA-256 of the panel session token the ticket is bound to.
	SessionHash [sha256.Size]byte
	// ClientIP is the client address the ticket was issued to.
	ClientIP string
}

// RedeemCheck is what the WebSocket request presents when redeeming a ticket.
type RedeemCheck struct {
	SessionToken string
	ClientIP     string
	UserID       uuid.UUID
}

type ticketEntry struct {
	claims  TicketClaims
	expires time.Time
}

// TicketStore keeps outstanding tickets in memory (single panel instance).
// Only SHA-256 hashes of tickets are stored. Every ticket can be redeemed at
// most once: a lookup that finds the ticket removes it, whether the checks
// pass or not.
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
	return &TicketStore{ttl: ttl, max: maxTickets, maxUser: maxPerUser, now: time.Now,
		tickets: map[[sha256.Size]byte]ticketEntry{}}
}

// HashSession returns the hash a ticket is bound to.
func HashSession(token string) [sha256.Size]byte { return sha256.Sum256([]byte(token)) }

// Issue creates a ticket for claims and returns it with its expiry.
func (s *TicketStore) Issue(c TicketClaims) (string, time.Time, error) {
	raw := make([]byte, 32) // 256 bit
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	ticket := TicketPrefix + base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	exp := now.Add(s.ttl)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(now)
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

// Redeem consumes a ticket and returns its claims if it is valid for the
// presenting request: not expired, same session, same client IP, same user.
func (s *TicketStore) Redeem(ticket string, chk RedeemCheck) (TicketClaims, error) {
	if !strings.HasPrefix(ticket, TicketPrefix) || len(ticket) != len(TicketPrefix)+43 {
		return TicketClaims{}, ErrTicketInvalid
	}
	key := sha256.Sum256([]byte(ticket))
	now := s.now()

	s.mu.Lock()
	e, ok := s.tickets[key]
	delete(s.tickets, key) // single use, also when the checks below fail
	s.mu.Unlock()

	switch {
	case !ok:
		return TicketClaims{}, ErrTicketInvalid
	case !now.Before(e.expires):
		return TicketClaims{}, ErrTicketExpired
	}
	sh := HashSession(chk.SessionToken)
	if chk.SessionToken == "" || subtle.ConstantTimeCompare(sh[:], e.claims.SessionHash[:]) != 1 ||
		chk.ClientIP != e.claims.ClientIP || chk.UserID != e.claims.UserID {
		return TicketClaims{}, ErrTicketMismatch
	}
	return e.claims, nil
}

// Revoke drops a ticket that was issued but must not be used (e.g. because
// the audit record could not be written).
func (s *TicketStore) Revoke(ticket string) {
	key := sha256.Sum256([]byte(ticket))
	s.mu.Lock()
	delete(s.tickets, key)
	s.mu.Unlock()
}

// Len returns the number of outstanding tickets (for tests and metrics).
func (s *TicketStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tickets)
}

func (s *TicketStore) sweepLocked(now time.Time) {
	for k, e := range s.tickets {
		if !now.Before(e.expires) {
			delete(s.tickets, k)
		}
	}
}
