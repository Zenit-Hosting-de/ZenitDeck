package testpg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

var shared = NewShared()

func TestMain(m *testing.M) {
	code := m.Run()
	shared.Close()
	os.Exit(code)
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "dial" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestIsTransient(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("Error response from daemon: toomanyrequests: You have reached your pull rate limit"), true},
		{errors.New("driver failed programming external connectivity: Bind for 0.0.0.0:5432 failed: port is already allocated"), true},
		{fmt.Errorf("wait: %w", context.DeadlineExceeded), true},
		{fmt.Errorf("pull: %w", timeoutErr{}), true},
		{errors.New("read tcp: connection reset by peer"), true},
		{errors.New("manifest for timescale/timescaledb:nope not found: manifest unknown"), false},
		{errors.New("invalid reference format"), false},
	} {
		if got := isTransient(tc.err); got != tc.want {
			t.Errorf("isTransient(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestOptions(t *testing.T) {
	c := newConfig(nil)
	if c.image != TimescaleImage || c.failOnStartErr || c.allowOutOfOrder || c.noMigrations || c.attempts < 2 {
		t.Fatalf("defaults: %+v", c)
	}
	c = newConfig([]Option{WithImage(PostgresImage), FailIfUnavailable(), AllowOutOfOrder(), WithoutMigrations()})
	if c.image != PostgresImage || !c.failOnStartErr || !c.allowOutOfOrder || !c.noMigrations {
		t.Fatalf("options not applied: %+v", c)
	}
}

func TestStartMigrated(t *testing.T) {
	db := Start(t)
	ctx := context.Background()
	if db.DSN == "" || db.Migrations == nil {
		t.Fatalf("incomplete DB: %+v", db)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_extension WHERE extname = 'timescaledb'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("timescaledb extension: n=%d err=%v", n, err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM goose_db_version`).Scan(&n); err != nil || n < 2 {
		t.Fatalf("migrations not applied: n=%d err=%v", n, err)
	}
}

func TestSharedReturnsSameDB(t *testing.T) {
	a := shared.Start(t)
	b := shared.Start(t)
	if a != b {
		t.Fatal("shared database started twice")
	}
	if err := a.Pool.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestWithoutMigrations(t *testing.T) {
	db := Start(t, WithImage(PostgresImage), WithoutMigrations())
	var exists bool
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM pg_tables WHERE tablename = 'goose_db_version')`).Scan(&exists); err != nil || exists {
		t.Fatalf("expected empty database: exists=%v err=%v", exists, err)
	}
}

func TestRunContainerRetries(t *testing.T) {
	orig := runPostgres
	t.Cleanup(func() { runPostgres = orig })

	for _, tc := range []struct {
		name      string
		errs      []error
		wantCalls int
		wantErr   bool
	}{
		{"transient then ok", []error{errors.New("toomanyrequests"), nil}, 2, false},
		{"permanent stops", []error{errors.New("manifest unknown"), nil}, 1, true},
		{"transient exhausts attempts", []error{
			errors.New("i/o timeout"), errors.New("i/o timeout"), errors.New("i/o timeout"), nil,
		}, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			runPostgres = func(context.Context, string) (*postgres.PostgresContainer, error) {
				err := tc.errs[calls]
				calls++
				if err != nil {
					return nil, err
				}
				return &postgres.PostgresContainer{}, nil
			}
			cfg := newConfig(nil)
			cfg.backoff = time.Millisecond
			ctr, err := runContainer(context.Background(), cfg)
			if calls != tc.wantCalls {
				t.Errorf("calls = %d, want %d", calls, tc.wantCalls)
			}
			if (err != nil) != tc.wantErr || (err == nil) != (ctr != nil) {
				t.Errorf("ctr=%v err=%v, wantErr=%v", ctr, err, tc.wantErr)
			}
		})
	}
}
