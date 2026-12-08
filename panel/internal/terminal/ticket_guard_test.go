package terminal

import (
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Concurrent redeems of one ticket: exactly one succeeds, the rest see an
// invalid (already used) ticket.
func TestTicketSingleUseConcurrent(t *testing.T) {
	s := NewTicketStore(time.Minute, 10, 10)
	user := uuid.New()
	tk, _, err := s.Issue(TicketClaims{UserID: user, SessionHash: HashSession("sess"), ClientIP: "192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	chk := RedeemCheck{SessionToken: "sess", ClientIP: "192.0.2.1", UserID: user}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Redeem(tk, chk)
			switch {
			case err == nil:
				mu.Lock()
				ok++
				mu.Unlock()
			case !errors.Is(err, ErrTicketInvalid):
				t.Errorf("redeem: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || s.Len() != 0 {
		t.Fatalf("%d successful redeems (%d left), want 1", ok, s.Len())
	}
}

// Tickets of another store type (other prefix, wrong length) are rejected
// without a lookup, and a ticket is stored by its SHA-256 only.
func TestTicketFormatGuard(t *testing.T) {
	s := NewTicketStore(time.Minute, 10, 10)
	user := uuid.New()
	tk, _, err := s.Issue(TicketClaims{UserID: user, SessionHash: HashSession("sess")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tk, TicketPrefix) || len(tk) != len(TicketPrefix)+43 {
		t.Fatalf("ticket %q", tk)
	}
	s.mu.Lock()
	_, hashed := s.tickets[sha256.Sum256([]byte(tk))]
	s.mu.Unlock()
	if !hashed {
		t.Fatal("ticket not stored by its hash")
	}
	chk := RedeemCheck{SessionToken: "sess", UserID: user}
	body := tk[len(TicketPrefix):]
	for _, bad := range []string{"", TicketPrefix, "zdgt_" + body, strings.ToUpper(TicketPrefix) + body, tk + "x", tk[:len(tk)-1]} {
		if bad == tk {
			continue
		}
		if _, err := s.Redeem(bad, chk); !errors.Is(err, ErrTicketInvalid) {
			t.Errorf("Redeem(%q) = %v, want ErrTicketInvalid", bad, err)
		}
	}
	// The malformed attempts did not consume the real ticket.
	if _, err := s.Redeem(tk, chk); err != nil {
		t.Fatalf("valid ticket after malformed attempts: %v", err)
	}
}

// An expired ticket is consumed by the redeem attempt (no retry after a
// clock correction) and swept from the per-user count.
func TestTicketExpiredIsConsumed(t *testing.T) {
	s := NewTicketStore(10*time.Second, 10, 1)
	now := time.Now()
	s.now = func() time.Time { return now }
	user := uuid.New()
	tk, _, err := s.Issue(TicketClaims{UserID: user, SessionHash: HashSession("sess")})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	chk := RedeemCheck{SessionToken: "sess", UserID: user}
	if _, err := s.Redeem(tk, chk); !errors.Is(err, ErrTicketExpired) {
		t.Fatalf("err = %v", err)
	}
	now = now.Add(-5 * time.Second)
	if _, err := s.Redeem(tk, chk); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("expired ticket redeemable after a clock step back: %v", err)
	}
	if _, _, err := s.Issue(TicketClaims{UserID: user}); err != nil {
		t.Fatalf("per-user slot not released: %v", err)
	}
}
