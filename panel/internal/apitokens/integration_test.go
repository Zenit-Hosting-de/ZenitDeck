package apitokens

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("postgres container not available: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

func TestIntegration(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	s, err := New(q, Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	newUser := func(name, role string) uuid.UUID {
		u, err := q.CreateUser(ctx, sqlc.CreateUserParams{ID: uuid.New(), Username: name, PasswordHash: "x", Role: role})
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	alice := newUser("alice", "operator")
	owner := auth.Principal{UserID: alice, Username: "alice", Role: auth.RoleOperator}
	c, err := s.Create(ctx, CreateParams{Owner: owner, Name: "ci", Role: auth.RoleReadonly})
	if err != nil {
		t.Fatal(err)
	}
	p, info, err := s.AuthenticateAPIToken(ctx, c.Secret, "192.0.2.7")
	if err != nil || p.Role != auth.RoleReadonly || p.Username != "alice" || info.ID != c.Token.ID {
		t.Fatalf("authenticate: %+v %+v %v", p, info, err)
	}
	rows, err := s.List(ctx, alice, false)
	if err != nil || len(rows) != 1 || rows[0].LastUsedIp != "192.0.2.7" || rows[0].LastUsedAt == nil || rows[0].Username != "alice" {
		t.Fatalf("list: %+v %v", rows, err)
	}
	if all, _ := s.List(ctx, uuid.Nil, false); len(all) != 1 {
		t.Fatalf("list all: %d", len(all))
	}

	steps := []struct {
		name  string
		sql   string
		valid bool
	}{
		{"locked", "UPDATE users SET locked_until = now() + interval '1 hour' WHERE id = $1", false},
		{"unlocked", "UPDATE users SET locked_until = NULL WHERE id = $1", true},
		{"disabled", "UPDATE users SET disabled = true WHERE id = $1", false},
		{"enabled", "UPDATE users SET disabled = false WHERE id = $1", true},
	}
	for _, st := range steps {
		if _, err := pool.Exec(ctx, st.sql, alice); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.AuthenticateAPIToken(ctx, c.Secret, "")
		if (err == nil) != st.valid {
			t.Fatalf("%s: err = %v", st.name, err)
		}
	}

	if _, err := s.Revoke(ctx, c.Token.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Revoke(ctx, c.Token.ID, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	if _, _, err := s.AuthenticateAPIToken(ctx, c.Secret, ""); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("revoked token: %v", err)
	}
	if ended, _ := s.List(ctx, alice, true); len(ended) != 1 || ended[0].RevokedBy != "alice" {
		t.Fatalf("include ended: %+v", ended)
	}
	s.now = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
	if n, err := s.Cleanup(ctx); err != nil || n != 1 {
		t.Fatalf("cleanup: %d %v", n, err)
	}
	s.now = time.Now

	// Deleting the user deletes its tokens.
	c2, err := s.Create(ctx, CreateParams{Owner: owner, Name: "ci2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM users WHERE id = $1", alice); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AuthenticateAPIToken(ctx, c2.Secret, ""); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("token of deleted user: %v", err)
	}
}
