package firewallapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// TestApplyFreshMFA checks that a forced apply with lockout warnings uses
// auth.Principal.FreshMFA against Options.FreshMFAWindow: a stale, missing or
// never verified second factor is refused with the step-up error the web UI
// recognizes, a factor verified within the window passes the gate.
func TestApplyFreshMFA(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	const window = 10 * time.Minute // newUnitService
	base := auth.Principal{Username: "alice", Role: auth.RoleOperator, MFA: true}
	at := func(p auth.Principal, mfaAt time.Time) auth.Principal { p.MFAAt = mfaAt; return p }
	noMFA := at(base, now)
	noMFA.MFA = false
	tests := []struct {
		name  string
		p     auth.Principal
		fresh bool
	}{
		{"just verified", at(base, now), true},
		{"at window edge", at(base, now.Add(-window)), true},
		{"just past window", at(base, now.Add(-window-time.Second)), false},
		{"stale", at(base, now.Add(-time.Hour)), false},
		{"never verified", at(base, time.Time{}), false},
		{"mfa flag unset", noMFA, false},
	}
	errReached := errors.New("reached transaction")
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, al, ag, server := newUnitService(t)
			svc.now = func() time.Time { return now }
			reached := false
			svc.inTx = func(context.Context, func(pgx.Tx) error) error { reached = true; return errReached }
			ctx := auth.WithPrincipal(context.Background(), tc.p)
			_, err := svc.ApplyFirewall(ctx, connect.NewRequest(&apiv1.ApplyFirewallRequest{
				ServerId: server.String(), Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP),
				Force: true, ConfirmName: "web-1",
			}))
			if tc.fresh {
				if !reached {
					t.Fatalf("fresh second factor refused: %v", err)
				}
				return
			}
			if reached {
				t.Fatal("stale second factor reached the transaction")
			}
			var cerr *connect.Error
			if !errors.As(err, &cerr) || cerr.Code() != connect.CodePermissionDenied || cerr.Message() != auth.FreshMFAMessage {
				t.Fatalf("err %v, want PermissionDenied %q", err, auth.FreshMFAMessage)
			}
			if e := al.last(); e.Result != audit.ResultDenied || e.Error != auth.FreshMFAMessage {
				t.Fatalf("audit %+v", e)
			}
			if ag.applies != 0 {
				t.Fatal("agent received an apply")
			}
		})
	}
}
