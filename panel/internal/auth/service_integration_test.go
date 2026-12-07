package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pquerna/otp/totp"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

const testPassword = "correct-horse-battery-staple"

// startDB starts PostgreSQL with all migrations applied or skips without Docker.
func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("zenitdeck"),
		postgres.WithUsername("zenitdeck"),
		postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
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
		t.Fatalf("migrations up: %v", err)
	}
	return pool
}

func newTestService(t *testing.T, pool *pgxpool.Pool, maxFailed int) *Service {
	t.Helper()
	raw, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.ParseKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(sqlc.New(pool), crypto.NewSealer(kek), Options{
		IdleTimeout: time.Hour, MaxAge: time.Hour, PendingMFATimeout: 5 * time.Minute,
		MaxFailedLogins: maxFailed, LockoutBase: time.Minute,
		Argon2: Argon2Params{Memory: 1024, Time: 1, Threads: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// wrongCode returns a well-formed code that is not accepted at now.
func wrongCode(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	valid := map[string]bool{}
	for _, d := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		c, err := totp.GenerateCode(secret, now.Add(d))
		if err != nil {
			t.Fatal(err)
		}
		valid[c] = true
	}
	for _, c := range []string{"000000", "111111", "222222", "333333"} {
		if !valid[c] {
			return c
		}
	}
	t.Fatal("no wrong code found")
	return ""
}

func TestServiceLockout(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()

	t.Run("concurrent failures never clear the lock", func(t *testing.T) {
		const maxFailed = 3
		svc := newTestService(t, pool, maxFailed)
		u, err := svc.CreateUser(ctx, "race", "", testPassword, RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		const workers = 12
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, _ = svc.Login(ctx, "race", "wrong-password-guess", "203.0.113.1", "test")
			}()
		}
		wg.Wait()
		got, err := svc.q.GetUser(ctx, u.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		// All failures that read a stale row counted the attempt; the lock
		// set by any of them stays.
		if got.FailedLogins < maxFailed || got.LockedUntil == nil || !got.LockedUntil.After(time.Now()) {
			t.Fatalf("account not locked after %d concurrent failures: failed=%d locked_until=%v", workers, got.FailedLogins, got.LockedUntil)
		}
		if _, _, err := svc.Login(ctx, "race", testPassword, "203.0.113.1", "test"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("login with correct password on locked account: %v", err)
		}
	})

	tests := []struct {
		name      string
		maxFailed int
		failures  int
		wantLock  bool
	}{
		{"below the limit the code is still checked", 5, 4, false},
		{"at the limit pending sessions are dropped", 5, 5, true},
		{"lockout disabled", 0, 8, false},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService(t, pool, tc.maxFailed)
			name := "totp" + string(rune('a'+i))
			u, err := svc.CreateUser(ctx, name, "", testPassword, RoleAdmin)
			if err != nil {
				t.Fatal(err)
			}
			// Two pending sessions, e.g. from two IPs: one is used to guess,
			// the other would finish the login once a code matches.
			guess, _, err := svc.Login(ctx, name, testPassword, "203.0.113.2", "test")
			if err != nil {
				t.Fatal(err)
			}
			other, _, err := svc.Login(ctx, name, testPassword, "203.0.113.3", "test")
			if err != nil {
				t.Fatal(err)
			}
			bad := wrongCode(t, u.TOTPSecret, time.Now())
			for range tc.failures {
				if _, err := svc.VerifyTOTP(ctx, guess, bad); err == nil {
					t.Fatal("wrong code accepted")
				}
			}
			code, err := totp.GenerateCode(u.TOTPSecret, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			_, err = svc.VerifyTOTP(ctx, other, code)
			if tc.wantLock && err == nil {
				t.Fatal("locked account completed the second factor")
			}
			if !tc.wantLock && err != nil {
				t.Fatalf("valid code rejected: %v", err)
			}
		})
	}

	t.Run("locked account rejects valid code on existing pending session", func(t *testing.T) {
		svc := newTestService(t, pool, 5)
		u, err := svc.CreateUser(ctx, "locked", "", testPassword, RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := svc.Login(ctx, "locked", testPassword, "203.0.113.4", "test")
		if err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(time.Hour)
		if _, err := pool.Exec(ctx, `UPDATE users SET locked_until = $2 WHERE id = $1`, u.User.ID, until); err != nil {
			t.Fatal(err)
		}
		code, err := totp.GenerateCode(u.TOTPSecret, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyTOTP(ctx, token, code); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("VerifyTOTP on locked account = %v, want ErrInvalidCredentials", err)
		}
	})
}
