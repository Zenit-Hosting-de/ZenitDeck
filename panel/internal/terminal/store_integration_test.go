package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
)

const timescaleImage = "timescale/timescaledb:2.17.2-pg16"

// testPool starts a database container; it skips when docker or the image
// is unavailable (e.g. Docker Hub rate limits).
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, timescaleImage,
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		if ctr != nil {
			_ = ctr.Terminate(ctx)
		}
		t.Skipf("database container not available: %v", err)
	}
	t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })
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
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

func TestPGStore(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	st := NewPGStore(pool)
	sealer := testSealer(t)

	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, display_name, password_hash, role) VALUES ($1, 'alice', 'Alice', 'x', 'admin')`, userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	serverID := uuid.New()
	start := time.Now().UTC().Truncate(time.Microsecond)
	var ids []uuid.UUID
	for i := range 3 {
		id, _ := uuid.NewV7()
		ids = append(ids, id)
		if err := st.CreateSession(ctx, Session{ID: id, UserID: userID, Username: "alice", ServerID: serverID,
			ServerName: fmt.Sprintf("web%d", i), LoginUser: "root", ClientIP: "192.0.2.1", Cols: 80, Rows: 24, StartedAt: start}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Recording round trip through Postgres.
	r, err := NewRecorder(RecorderOptions{SessionID: ids[0], Sealer: sealer, Store: st, Header: CastHeader{Width: 80, Height: 24}, ChunkBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("hello world\r\n"), 2000)
	r.Output(payload)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := ReadRecording(ctx, st, sealer, ids[0], 0, func(b []byte) error { buf.Write(b); return nil }); err != nil {
		t.Fatal(err)
	}
	_, evs := parseCast(t, buf.Bytes())
	if joinStream(evs, EventOutput) != string(payload) {
		t.Fatal("recording mismatch")
	}

	code := int32(130)
	recBytes, _ := r.Stats()
	if err := st.FinishSession(ctx, SessionEnd{ID: ids[0], EndedAt: start.Add(time.Minute), ExitCode: &code, EndReason: ReasonExit,
		InputBytes: 5, OutputBytes: int64(len(payload)), RecordingBytes: recBytes}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSession(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if got.ExitCode == nil || *got.ExitCode != 130 || got.EndedAt == nil || got.UserID != userID || got.RecordingBytes != recBytes || got.EndReason != ReasonExit {
		t.Fatalf("session = %+v", got)
	}

	tests := []struct {
		name string
		f    SessionFilter
		want []uuid.UUID
	}{
		{name: "all newest first", f: SessionFilter{Limit: 10}, want: []uuid.UUID{ids[2], ids[1], ids[0]}},
		{name: "page", f: SessionFilter{Limit: 1, BeforeID: ids[2]}, want: []uuid.UUID{ids[1]}},
		{name: "server filter", f: SessionFilter{Limit: 10, ServerID: uuid.New()}, want: nil},
		{name: "user filter", f: SessionFilter{Limit: 10, UserID: userID}, want: []uuid.UUID{ids[2], ids[1], ids[0]}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list, err := st.ListSessions(ctx, tt.f)
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != len(tt.want) {
				t.Fatalf("got %d sessions", len(list))
			}
			for i := range list {
				if list[i].ID != tt.want[i] {
					t.Fatalf("order: %v", list)
				}
			}
		})
	}

	// Stale sessions (panel crashed) are closed; ended ones are untouched.
	n, err := st.CloseStale(ctx, time.Now().Add(time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("close stale = %d %v", n, err)
	}
	// Deleting the user keeps the session (user_id set to NULL).
	if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetSession(ctx, ids[0]); err != nil || got.UserID != uuid.Nil || got.Username != "alice" {
		t.Fatalf("after user delete: %+v %v", got, err)
	}
	if _, err := st.GetSession(ctx, uuid.New()); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("err = %v", err)
	}
}
