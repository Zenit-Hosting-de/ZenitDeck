package gameserversapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func TestPolicyCoversAllProcedures(t *testing.T) {
	pol := Policy()
	sd := apiv1.File_zenitdeck_api_v1_gameservers_proto.Services().ByName("GameserverService")
	if sd == nil {
		t.Fatal("service descriptor missing")
	}
	ms := sd.Methods()
	if ms.Len() != len(pol) {
		t.Fatalf("policy has %d entries, service %d methods", len(pol), ms.Len())
	}
	readOnly := map[string]bool{"ListTemplates": true, "ListInstances": true, "GetInstance": true}
	for i := 0; i < ms.Len(); i++ {
		name := string(ms.Get(i).Name())
		proc := "/" + string(sd.FullName()) + "/" + name
		a, ok := pol[proc]
		if !ok {
			t.Fatalf("no policy for %s", proc)
		}
		want := auth.RoleOperator
		if readOnly[name] {
			want = auth.RoleReadonly
		}
		if a.MinRole != want {
			t.Errorf("%s: role %v", name, a.MinRole)
		}
	}
}

func newStore(ttl time.Duration, maxT, maxU int) *TicketStore {
	return NewTicketStore(gameservers.ConsoleConfig{TicketTTL: jobs.Duration{Duration: ttl}, MaxTickets: maxT, MaxTicketsPerUser: maxU})
}

func TestTickets(t *testing.T) {
	user := uuid.New()
	claims := ConsoleClaims{UserID: user, Username: "alice", InstanceName: "mc1", SessionHash: HashSession("sess"), ClientIP: "10.0.0.1"}
	ok := RedeemCheck{SessionToken: "sess", ClientIP: "10.0.0.1", UserID: user, Path: ConsolePath}
	tests := []struct {
		name    string
		mutate  func(*RedeemCheck, *string)
		advance time.Duration
		want    error
	}{
		{"valid", func(*RedeemCheck, *string) {}, 0, nil},
		{"wrong session", func(c *RedeemCheck, _ *string) { c.SessionToken = "other" }, 0, ErrTicketMismatch},
		{"empty session", func(c *RedeemCheck, _ *string) { c.SessionToken = "" }, 0, ErrTicketMismatch},
		{"wrong ip", func(c *RedeemCheck, _ *string) { c.ClientIP = "10.0.0.2" }, 0, ErrTicketMismatch},
		{"wrong user", func(c *RedeemCheck, _ *string) { c.UserID = uuid.New() }, 0, ErrTicketMismatch},
		{"wrong path", func(c *RedeemCheck, _ *string) { c.Path = "/ws/terminal" }, 0, ErrTicketMismatch},
		{"expired", func(*RedeemCheck, *string) {}, time.Minute, ErrTicketExpired},
		{"garbage", func(_ *RedeemCheck, tk *string) { *tk = "zdgt_short" }, 0, ErrTicketInvalid},
		{"foreign prefix", func(_ *RedeemCheck, tk *string) { *tk = "zdct_" + (*tk)[5:] }, 0, ErrTicketInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(30*time.Second, 10, 5)
			now := time.Now()
			s.now = func() time.Time { return now }
			tk, _, err := s.Issue(claims)
			if err != nil {
				t.Fatal(err)
			}
			chk := ok
			tc.mutate(&chk, &tk)
			now = now.Add(tc.advance)
			got, err := s.Redeem(tk, chk)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
			if err == nil && got.InstanceName != "mc1" {
				t.Fatalf("claims %+v", got)
			}
			// single use
			if _, err := s.Redeem(tk, chk); !errors.Is(err, ErrTicketInvalid) {
				t.Fatalf("second redeem: %v", err)
			}
		})
	}
}

func TestTicketLimits(t *testing.T) {
	s := newStore(time.Minute, 3, 2)
	u1, u2 := uuid.New(), uuid.New()
	for i, tc := range []struct {
		user uuid.UUID
		want error
	}{{u1, nil}, {u1, nil}, {u1, ErrTooManyTickets}, {u2, nil}, {u2, ErrTooManyTickets}} {
		if _, _, err := s.Issue(ConsoleClaims{UserID: tc.user}); !errors.Is(err, tc.want) {
			t.Fatalf("%d: %v, want %v", i, err, tc.want)
		}
	}
}

func TestParseInput(t *testing.T) {
	tests := []struct {
		name string
		typ  websocket.MessageType
		data string
		want string
		err  bool
	}{
		{"command", websocket.MessageText, `{"type":"input","data":"say hello"}`, "say hello", false},
		{"binary", websocket.MessageBinary, `say hello`, "", true},
		{"wrong type", websocket.MessageText, `{"type":"resize","data":"x"}`, "", true},
		{"not json", websocket.MessageText, `say`, "", true},
		{"empty", websocket.MessageText, `{"type":"input","data":"  "}`, "", true},
		{"newline injection", websocket.MessageText, `{"type":"input","data":"say a\nstop"}`, "", true},
		{"control char", websocket.MessageText, `{"type":"input","data":"say \u0007"}`, "", true},
		{"too long", websocket.MessageText, `{"type":"input","data":"` + strings.Repeat("a", 65) + `"}`, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseInput(tc.typ, []byte(tc.data), 64)
			if (err != nil) != tc.err || got != tc.want {
				t.Fatalf("%q %v", got, err)
			}
		})
	}
}

func TestAuditCommand(t *testing.T) {
	tests := []struct {
		in      string
		wantLen int
	}{
		{"list", 4},
		{strings.Repeat("x", 500), 200},
		{strings.Repeat("ä", 150), 200}, // 300 bytes, cut on a rune boundary
	}
	for _, tc := range tests {
		m := auditCommand(tc.in)
		txt := m["text"].(string)
		if len(txt) != tc.wantLen || m["bytes"].(int) != len(tc.in) || len(m["sha256"].(string)) != 64 {
			t.Errorf("%d: %v", len(tc.in), m)
		}
	}
}

// txAudit is memAudit (ws_test.go) plus WriteTx (the Auditor interface).
type txAudit struct{ memAudit }

func (m *txAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error { return m.Write(ctx, e) }

type noServers struct{}

func (noServers) GetServer(context.Context, uuid.UUID) (sqlc.Server, error) {
	return sqlc.Server{}, pgx.ErrNoRows
}

// TestDeleteInstanceNeedsFreshMFA: deleting an instance is a dangerous action
// (SECURITY.md 4.6). Without a fresh second factor the call is denied and
// audited before the instance is touched (the success path with a fresh
// session or a dangerous token is covered by TestIntegrationGameservers).
func TestDeleteInstanceNeedsFreshMFA(t *testing.T) {
	user := uuid.New()
	tests := []struct {
		name string
		ctx  context.Context
	}{
		{"stale session", auth.WithPrincipal(context.Background(), auth.Principal{UserID: user, Username: "alice", Role: auth.RoleAdmin, MFA: true, MFAAt: time.Now().Add(-time.Hour)})},
		{"session without mfa time", auth.WithPrincipal(context.Background(), auth.Principal{UserID: user, Username: "alice", Role: auth.RoleAdmin, MFA: true})},
		{"plain api token", auth.WithAPIToken(auth.WithPrincipal(context.Background(), auth.Principal{UserID: user, Username: "alice", Role: auth.RoleAdmin, MFA: true}),
			auth.APITokenInfo{ID: uuid.New()})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			al := &txAudit{}
			s := &Service{o: Options{Audit: al, FreshMFAWindow: 5 * time.Minute, Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
				cfg: gameservers.Config{Enabled: true}, now: time.Now}
			_, err := s.DeleteInstance(tc.ctx, connect.NewRequest(&apiv1.DeleteGameserverInstanceRequest{Id: uuid.NewString(), ConfirmName: "mc1", RemoveData: true}))
			if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "fresh second factor required") {
				t.Fatalf("err = %v", err)
			}
			if got := strings.Join(al.actions(), ","); got != "gameserver.delete/denied" {
				t.Fatalf("audit %s", got)
			}
		})
	}
}

func TestNewRequiresFreshMFAWindow(t *testing.T) {
	if _, err := New(Options{Service: &gameservers.Service{}, Servers: noServers{}, Audit: &txAudit{}}); err == nil || !strings.Contains(err.Error(), "FreshMFAWindow") {
		t.Fatalf("err = %v", err)
	}
}
