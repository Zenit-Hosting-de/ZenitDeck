package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

type fakeTxRow struct {
	args []any
}

func (r fakeTxRow) Scan(dest ...any) error {
	*(dest[0].(*uuid.UUID)) = r.args[0].(uuid.UUID)
	*(dest[1].(*string)) = r.args[1].(string)
	*(dest[2].(*string)) = r.args[2].(string)
	*(dest[3].(*string)) = r.args[3].(string)
	*(dest[4].(*string)) = r.args[4].(string)
	*(dest[5].(*bool)) = false
	*(dest[6].(*int32)) = 0
	*(dest[7].(**time.Time)) = nil
	*(dest[8].(*time.Time)) = time.Now()
	*(dest[9].(**time.Time)) = nil
	return nil
}

type fakeTx struct {
	pgx.Tx
	execErr   error
	queries   int
	execs     int
	commits   int
	rollbacks int
}

func (tx *fakeTx) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	tx.queries++
	return fakeTxRow{args: args}
}

func (tx *fakeTx) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	tx.execs++
	return pgconn.CommandTag{}, tx.execErr
}

func (tx *fakeTx) Commit(context.Context) error {
	tx.commits++
	return nil
}

func (tx *fakeTx) Rollback(context.Context) error {
	tx.rollbacks++
	return nil
}

type fakeBeginner struct {
	tx     *fakeTx
	err    error
	begins int
}

func (b *fakeBeginner) Begin(context.Context) (pgx.Tx, error) {
	b.begins++
	if b.err != nil {
		return nil, b.err
	}
	return b.tx, nil
}

func TestCreateUserTransaction(t *testing.T) {
	raw, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.ParseKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	sealer := crypto.NewSealer(kek)
	const pw = "correct-horse-battery-staple"

	t.Run("commits user and totp in one tx", func(t *testing.T) {
		tx := &fakeTx{}
		db := &fakeBeginner{tx: tx}
		svc, err := NewService(sqlc.New(nil), sealer, Options{
			Argon2: Argon2Params{Memory: 1024, Time: 1, Threads: 1},
			DB:     db,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.CreateUser(context.Background(), "alice", "Alice", pw, RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if res.User.Username != "alice" || res.TOTPSecret == "" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if db.begins != 1 || tx.queries != 1 || tx.execs != 1 || tx.commits != 1 {
			t.Fatalf("begins=%d queries=%d execs=%d commits=%d, want all 1", db.begins, tx.queries, tx.execs, tx.commits)
		}
	})

	t.Run("rolls back when totp insert fails", func(t *testing.T) {
		wantErr := errors.New("totp insert failed")
		tx := &fakeTx{execErr: wantErr}
		db := &fakeBeginner{tx: tx}
		svc, err := NewService(sqlc.New(nil), sealer, Options{
			Argon2: Argon2Params{Memory: 1024, Time: 1, Threads: 1},
			DB:     db,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.CreateUser(context.Background(), "bob", "Bob", pw, RoleOperator)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if db.begins != 1 || tx.queries != 1 || tx.execs != 1 || tx.commits != 0 || tx.rollbacks != 1 {
			t.Fatalf("begins=%d queries=%d execs=%d commits=%d rollbacks=%d", db.begins, tx.queries, tx.execs, tx.commits, tx.rollbacks)
		}
	})

	t.Run("returns begin error without writing", func(t *testing.T) {
		wantErr := errors.New("begin failed")
		tx := &fakeTx{}
		db := &fakeBeginner{tx: tx, err: wantErr}
		svc, err := NewService(sqlc.New(nil), sealer, Options{
			Argon2: Argon2Params{Memory: 1024, Time: 1, Threads: 1},
			DB:     db,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.CreateUser(context.Background(), "carol", "Carol", pw, RoleReadonly)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if tx.queries != 0 || tx.execs != 0 || tx.commits != 0 {
			t.Fatalf("unexpected tx activity: %+v", tx)
		}
	})
}
