package provisioningapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// TestDestructiveFreshMFAWindow checks that destructive confirms use
// auth.Principal.FreshMFA against Options.FreshMFAWindow (inclusive edge) and
// refuse with the step-up error the web UI recognizes.
func TestDestructiveFreshMFAWindow(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	const window = 5 * time.Minute // newTestService
	tests := []struct {
		name  string
		mfa   bool
		mfaAt time.Time
		fresh bool
	}{
		{"just verified", true, now, true},
		{"at window edge", true, now.Add(-window), true},
		{"just past window", true, now.Add(-window - time.Second), false},
		{"never verified", true, time.Time{}, false},
		{"mfa flag unset", false, now, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, b, al := newTestService(t)
			s.now = func() time.Time { return now }
			run := b.newRun(kubedist.OperationRemove, true)
			ctx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice",
				Role: auth.RoleAdmin, MFA: tc.mfa, MFAAt: tc.mfaAt})
			_, err := s.RemoveNodes(ctx, connect.NewRequest(&apiv1.ProvRemoveNodesRequest{RunId: run.ID.String(),
				Confirm: true, ConfirmName: "prod"}))
			if tc.fresh {
				if err != nil || len(b.confirmed) != 1 {
					t.Fatalf("fresh second factor refused: %v (confirmed %v)", err, b.confirmed)
				}
				return
			}
			var cerr *connect.Error
			if !errors.As(err, &cerr) || cerr.Code() != connect.CodePermissionDenied || cerr.Message() != auth.FreshMFAMessage {
				t.Fatalf("err %v, want PermissionDenied %q", err, auth.FreshMFAMessage)
			}
			if len(b.confirmed) != 0 {
				t.Fatalf("confirmed %v", b.confirmed)
			}
			if e := al.last(t); e.Result != audit.ResultDenied || e.Error != auth.FreshMFAMessage {
				t.Fatalf("audit %+v", e)
			}
		})
	}
}
