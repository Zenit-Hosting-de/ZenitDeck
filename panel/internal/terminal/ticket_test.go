package terminal

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTicketLifecycle(t *testing.T) {
	user := uuid.New()
	other := uuid.New()
	claims := TicketClaims{UserID: user, Username: "alice", ServerID: uuid.New(), ServerName: "web1", Cols: 80, Rows: 24,
		SessionHash: HashSession("session-token"), ClientIP: "192.0.2.10"}
	good := RedeemCheck{SessionToken: "session-token", ClientIP: "192.0.2.10", UserID: user}

	tests := []struct {
		name    string
		advance time.Duration
		check   RedeemCheck
		redeems int // number of redeem attempts; the last one is checked
		mangle  func(string) string
		wantErr error
	}{
		{name: "valid", check: good, redeems: 1},
		{name: "just before expiry", advance: 29 * time.Second, check: good, redeems: 1},
		{name: "expired", advance: 30 * time.Second, check: good, redeems: 1, wantErr: ErrTicketExpired},
		{name: "reused", check: good, redeems: 2, wantErr: ErrTicketInvalid},
		{name: "wrong ip", check: RedeemCheck{SessionToken: "session-token", ClientIP: "192.0.2.11", UserID: user}, redeems: 1, wantErr: ErrTicketMismatch},
		{name: "wrong user", check: RedeemCheck{SessionToken: "session-token", ClientIP: "192.0.2.10", UserID: other}, redeems: 1, wantErr: ErrTicketMismatch},
		{name: "wrong session", check: RedeemCheck{SessionToken: "other-session", ClientIP: "192.0.2.10", UserID: user}, redeems: 1, wantErr: ErrTicketMismatch},
		{name: "no session", check: RedeemCheck{ClientIP: "192.0.2.10", UserID: user}, redeems: 1, wantErr: ErrTicketMismatch},
		{name: "unknown ticket", check: good, redeems: 1, mangle: func(s string) string {
			if strings.HasSuffix(s, "A") {
				return s[:len(s)-1] + "B"
			}
			return s[:len(s)-1] + "A"
		}, wantErr: ErrTicketInvalid},
		{name: "malformed", check: good, redeems: 1, mangle: func(string) string { return "zdtt_short" }, wantErr: ErrTicketInvalid},
		{name: "empty", check: good, redeems: 1, mangle: func(string) string { return "" }, wantErr: ErrTicketInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			s := NewTicketStore(30*time.Second, 10, 5)
			s.now = func() time.Time { return now }
			ticket, exp, err := s.Issue(claims)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(ticket, TicketPrefix) || len(ticket) != len(TicketPrefix)+43 {
				t.Fatalf("ticket format: %q", ticket)
			}
			if !exp.Equal(now.Add(30 * time.Second)) {
				t.Fatalf("expiry = %v", exp)
			}
			if tt.mangle != nil {
				ticket = tt.mangle(ticket)
			}
			now = now.Add(tt.advance)
			var got TicketClaims
			for range tt.redeems {
				got, err = s.Redeem(ticket, tt.check)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && got != claims {
				t.Fatalf("claims = %+v", got)
			}
			// Tickets are single use whatever the outcome (only an unknown
			// ticket leaves the real one in place).
			if tt.mangle == nil && s.Len() != 0 {
				t.Fatalf("ticket still stored after redeem")
			}
		})
	}
}

func TestTicketFailedCheckConsumesTicket(t *testing.T) {
	s := NewTicketStore(30*time.Second, 10, 5)
	user := uuid.New()
	c := TicketClaims{UserID: user, SessionHash: HashSession("tok"), ClientIP: "192.0.2.1"}
	ticket, _, err := s.Issue(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Redeem(ticket, RedeemCheck{SessionToken: "tok", ClientIP: "192.0.2.99", UserID: user}); !errors.Is(err, ErrTicketMismatch) {
		t.Fatalf("err = %v", err)
	}
	// The legitimate client cannot use it any more either.
	if _, err := s.Redeem(ticket, RedeemCheck{SessionToken: "tok", ClientIP: "192.0.2.1", UserID: user}); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestTicketLimits(t *testing.T) {
	tests := []struct {
		name       string
		max, per   int
		issueUsers []int // user index per issue
		wantFailAt int   // index of the first failing issue, -1 none
	}{
		{name: "per user", max: 10, per: 2, issueUsers: []int{0, 0, 0}, wantFailAt: 2},
		{name: "global", max: 3, per: 3, issueUsers: []int{0, 1, 2, 3}, wantFailAt: 3},
		{name: "within limits", max: 4, per: 2, issueUsers: []int{0, 0, 1, 1}, wantFailAt: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewTicketStore(30*time.Second, tt.max, tt.per)
			users := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
			for i, u := range tt.issueUsers {
				_, _, err := s.Issue(TicketClaims{UserID: users[u]})
				if (i == tt.wantFailAt) != errors.Is(err, ErrTooManyTickets) {
					t.Fatalf("issue %d: err = %v", i, err)
				}
				if i == tt.wantFailAt {
					return
				}
			}
		})
	}
}

func TestTicketExpiredAreSwept(t *testing.T) {
	now := time.Now()
	s := NewTicketStore(30*time.Second, 1, 1)
	s.now = func() time.Time { return now }
	if _, _, err := s.Issue(TicketClaims{UserID: uuid.New()}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(31 * time.Second)
	if _, _, err := s.Issue(TicketClaims{UserID: uuid.New()}); err != nil {
		t.Fatalf("expired ticket not swept: %v", err)
	}
	if s.Len() != 1 {
		t.Fatalf("len = %d", s.Len())
	}
}

func TestTicketRevoke(t *testing.T) {
	s := NewTicketStore(30*time.Second, 5, 5)
	u := uuid.New()
	ticket, _, _ := s.Issue(TicketClaims{UserID: u, SessionHash: HashSession("t"), ClientIP: "ip"})
	s.Revoke(ticket)
	if _, err := s.Redeem(ticket, RedeemCheck{SessionToken: "t", ClientIP: "ip", UserID: u}); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("err = %v", err)
	}
}
