package helm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

type fakeUserResolver struct {
	user User
	err  error

	gotID       uuid.NullUUID
	gotUsername string
	calls       int
}

func (f *fakeUserResolver) ResolveActor(_ context.Context, userID uuid.NullUUID, username string) (User, error) {
	f.calls++
	f.gotID = userID
	f.gotUsername = username
	return f.user, f.err
}

type recordingAudit struct {
	entries []audit.Entry
}

func (a *recordingAudit) Write(_ context.Context, e audit.Entry) error {
	a.entries = append(a.entries, e)
	return nil
}

func TestResolveActor(t *testing.T) {
	uid := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	tests := []struct {
		name     string
		resolver *fakeUserResolver
		want     User
		wantErr  error
	}{
		{
			name:     "deleted user",
			resolver: &fakeUserResolver{err: ErrActorDisabled},
			wantErr:  ErrActorDisabled,
		},
		{
			name:     "downgraded to readonly",
			resolver: &fakeUserResolver{user: User{Name: "alice", Role: "readonly"}},
			wantErr:  ErrActorRoleRevoked,
		},
		{
			name:     "unknown role",
			resolver: &fakeUserResolver{user: User{Name: "alice", Role: "bogus"}},
			wantErr:  ErrActorRoleRevoked,
		},
		{
			name:     "admin downgraded to operator uses fresh role",
			resolver: &fakeUserResolver{user: User{Name: "alice", Role: "operator"}},
			want:     User{Name: "alice", Role: "operator"},
		},
		{
			name:     "admin stays admin",
			resolver: &fakeUserResolver{user: User{Name: "alice-new", Role: "admin"}},
			want:     User{Name: "alice-new", Role: "admin"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{users: tt.resolver, cfg: DefaultConfig()}
			got, err := s.resolveActor(context.Background(), uid, "alice")
			if tt.resolver.gotID != uid || tt.resolver.gotUsername != "alice" {
				t.Fatalf("resolver called with (%v, %q), want (%v, %q)", tt.resolver.gotID, tt.resolver.gotUsername, uid, "alice")
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRunOperationAbortsForStaleActor(t *testing.T) {
	tests := []struct {
		name     string
		resolver *fakeUserResolver
		wantErr  error
	}{
		{"deleted", &fakeUserResolver{err: ErrActorDisabled}, ErrActorDisabled},
		{"disabled", &fakeUserResolver{err: ErrActorDisabled}, ErrActorDisabled},
		{"downgraded to readonly", &fakeUserResolver{user: User{Name: "alice", Role: "readonly"}}, ErrActorRoleRevoked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newFakeConfigs()
			aud := &recordingAudit{}
			s := &Service{
				cfg:      DefaultConfig(),
				users:    tt.resolver,
				audit:    aud,
				log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
				Releases: &Releases{Configs: fc, Config: DefaultConfig()},
			}
			payload, err := json.Marshal(OpPayload{
				Op:          OpUninstall,
				Target:      Target{ClusterID: testCluster, Namespace: "apps", Release: "web"},
				User:        User{Name: "alice", Role: "admin"},
				KeepHistory: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			uid := uuid.New()
			j := &jobs.Job{
				ID:          uuid.New(),
				Kind:        KindUninstall,
				Payload:     payload,
				CreatedBy:   "alice",
				CreatedByID: uuid.NullUUID{UUID: uid, Valid: true},
			}
			if _, err := s.runOperation(context.Background(), j); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.resolver.calls != 1 || tt.resolver.gotID.UUID != uid {
				t.Fatalf("resolver not invoked with job actor: calls=%d id=%v", tt.resolver.calls, tt.resolver.gotID)
			}
			if len(fc.users) != 0 {
				t.Fatalf("release action ran with stale actor: %+v", fc.users)
			}
			if len(aud.entries) != 1 || aud.entries[0].Result != audit.ResultError || aud.entries[0].Action != ActionUninstallFinished {
				t.Fatalf("unexpected audit entries: %+v", aud.entries)
			}
		})
	}
}
