package helm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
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

type fakeUserRow struct {
	user sqlc.User
	err  error
}

func (r fakeUserRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*uuid.UUID) = r.user.ID
	*dest[1].(*string) = r.user.Username
	*dest[2].(*string) = r.user.DisplayName
	*dest[3].(*string) = r.user.PasswordHash
	*dest[4].(*string) = r.user.Role
	*dest[5].(*bool) = r.user.Disabled
	*dest[6].(*int32) = r.user.FailedLogins
	*dest[7].(**time.Time) = r.user.LockedUntil
	*dest[8].(*time.Time) = r.user.CreatedAt
	*dest[9].(**time.Time) = r.user.LastLoginAt
	return nil
}

type fakeUserDB struct {
	sqlc.DBTX
	byID    map[uuid.UUID]sqlc.User
	byName  map[string]sqlc.User
	lastSQL string
}

func (d *fakeUserDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	d.lastSQL = sql
	if strings.Contains(sql, "WHERE id = $1") {
		if u, ok := d.byID[args[0].(uuid.UUID)]; ok {
			return fakeUserRow{user: u}
		}
		return fakeUserRow{err: pgx.ErrNoRows}
	}
	if strings.Contains(sql, "WHERE username = $1") {
		if u, ok := d.byName[args[0].(string)]; ok {
			return fakeUserRow{user: u}
		}
		return fakeUserRow{err: pgx.ErrNoRows}
	}
	return fakeUserRow{err: errors.New("unexpected query: " + sql)}
}

func TestDBUserResolverLockedUntil(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(5 * time.Minute)
	past := now.Add(-5 * time.Minute)
	uid := uuid.New()
	db := &fakeUserDB{
		byID: map[uuid.UUID]sqlc.User{
			uid: {ID: uid, Username: "alice", Role: "admin", LockedUntil: &future},
		},
		byName: map[string]sqlc.User{
			"locked":   {ID: uuid.New(), Username: "locked", Role: "operator", LockedUntil: &future},
			"unlocked": {ID: uuid.New(), Username: "unlocked", Role: "operator", LockedUntil: &past},
			"disabled": {ID: uuid.New(), Username: "disabled", Role: "admin", Disabled: true},
		},
	}
	res := dbUserResolver{db: db, now: func() time.Time { return now }}

	if _, err := res.ResolveActor(context.Background(), uuid.NullUUID{UUID: uid, Valid: true}, "alice"); !errors.Is(err, ErrActorDisabled) {
		t.Fatalf("locked user by ID: err = %v, want ErrActorDisabled", err)
	}
	if !strings.Contains(db.lastSQL, "locked_until") {
		t.Fatalf("expected GetUser query selecting locked_until, got %q", db.lastSQL)
	}
	if _, err := res.ResolveActor(context.Background(), uuid.NullUUID{}, "locked"); !errors.Is(err, ErrActorDisabled) {
		t.Fatalf("locked user by username: err = %v, want ErrActorDisabled", err)
	}
	if _, err := res.ResolveActor(context.Background(), uuid.NullUUID{}, "disabled"); !errors.Is(err, ErrActorDisabled) {
		t.Fatalf("disabled user: err = %v, want ErrActorDisabled", err)
	}
	u, err := res.ResolveActor(context.Background(), uuid.NullUUID{}, "unlocked")
	if err != nil || u.Name != "unlocked" || u.Role != "operator" {
		t.Fatalf("expired lock user: got (%+v, %v), want unlocked/operator", u, err)
	}
}
