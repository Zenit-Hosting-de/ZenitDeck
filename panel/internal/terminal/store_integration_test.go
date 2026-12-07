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

func TestPGStoreDeleteEndedSessions(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	st := NewPGStore(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	retention := 30 * 24 * time.Hour

	type seed struct {
		name    string
		started time.Time
		ended   *time.Time
		gone    bool
	}
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	seeds := []seed{
		{name: "old ended 1", started: now.Add(-60 * 24 * time.Hour), ended: ago(59 * 24 * time.Hour), gone: true},
		{name: "old ended 2", started: now.Add(-50 * 24 * time.Hour), ended: ago(49 * 24 * time.Hour), gone: true},
		{name: "old ended 3", started: now.Add(-40 * 24 * time.Hour), ended: ago(39 * 24 * time.Hour), gone: true},
		{name: "recent ended", started: now.Add(-2 * time.Hour), ended: ago(time.Hour)},
		{name: "old but still open", started: now.Add(-90 * 24 * time.Hour)},
	}
	ids := make([]uuid.UUID, len(seeds))
	for i, s := range seeds {
		id, _ := uuid.NewV7()
		ids[i] = id
		if err := st.CreateSession(ctx, Session{ID: id, Username: "alice", ServerID: uuid.New(), ServerName: "web",
			LoginUser: "root", ClientIP: "192.0.2.1", Cols: 80, Rows: 24, StartedAt: s.started}); err != nil {
			t.Fatal(err)
		}
		if err := st.WriteChunk(ctx, id, 0, []byte("sealed")); err != nil {
			t.Fatal(err)
		}
		if s.ended != nil {
			if err := st.FinishSession(ctx, SessionEnd{ID: id, EndedAt: *s.ended, EndReason: ReasonExit}); err != nil {
				t.Fatal(err)
			}
		}
	}

	cfg := DefaultConfig()
	cfg.RecordingRetention = Duration{Duration: retention}
	cfg.CleanupBatchSize = 2 // forces two batches for three expired sessions
	a := &memAudit{}
	n, err := CleanupRecordings(ctx, RetentionOptions{Config: cfg, Store: st, Audit: a, Now: func() time.Time { return now }})
	if err != nil || n != 3 {
		t.Fatalf("cleanup = %d %v", n, err)
	}
	for i, s := range seeds {
		_, err := st.GetSession(ctx, ids[i])
		if gone := errors.Is(err, ErrSessionNotFound); gone != s.gone {
			t.Fatalf("%s: gone = %v (err %v)", s.name, gone, err)
		}
		chunks, err := st.ReadChunks(ctx, ids[i], -1, 10)
		if err != nil {
			t.Fatal(err)
		}
		if (len(chunks) == 0) != s.gone {
			t.Fatalf("%s: %d chunks left", s.name, len(chunks))
		}
	}
	if len(a.find("terminal.recordings.cleanup")) != 1 {
		t.Fatalf("audit = %+v", a.entries)
	}
	// A second run finds nothing and writes no audit entry.
	if n, err := CleanupRecordings(ctx, RetentionOptions{Config: cfg, Store: st, Audit: a, Now: func() time.Time { return now }}); err != nil || n != 0 {
		t.Fatalf("second cleanup = %d %v", n, err)
	}
	if len(a.find("terminal.recordings.cleanup")) != 1 {
		t.Fatal("idle cleanup wrote an audit entry")
	}
}
