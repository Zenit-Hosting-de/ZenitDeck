package audit

import (
	"context"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/testpg"
)

// startDB starts a migrated database for this test (testpg; skips without Docker).
func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return testpg.Pool(t, testpg.WithImage(testpg.PostgresImage), testpg.FailIfUnavailable())
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// exec runs SQL with the audit_log triggers disabled (the table owner can do
// that; the panel never does).
func execUnguarded(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, s := range []string{"ALTER TABLE audit_log DISABLE TRIGGER USER", sql, "ALTER TABLE audit_log ENABLE TRIGGER USER"} {
		a := args
		if s != sql {
			a = nil
		}
		if _, err := conn.Exec(ctx, s, a...); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// TestVerifyDetails writes entries whose details PostgreSQL re-serializes
// differently (jsonb sorts keys, changes whitespace and number formats,
// escapes nothing): the chain must still verify.
func TestVerifyDetails(t *testing.T) {
	pool := startDB(t)
	l := New(pool, quietLogger())
	ctx := context.Background()
	tests := []struct {
		name    string
		details map[string]any
	}{
		{"nested maps", map[string]any{"a": map[string]any{"b": map[string]any{"c": []any{1, "x", map[string]any{"d": true}}}}}},
		{"unordered keys", map[string]any{"zeta": 1, "alpha": 2, "Mid": 3, "a_long_key": 4, "b": 5}},
		{"html characters", map[string]any{"html": "<script>alert('x')</script> & \"q\"", "<k>": "&amp;"}},
		{"non-ASCII", map[string]any{"name": "Grüße 東京 🚀", "ä": "ö", "rtl": "مرحبا"}},
		{"large integers", map[string]any{"max_int64": int64(math.MaxInt64), "max_uint64": uint64(math.MaxUint64), "beyond_float": int64(1<<53 + 1), "neg": int64(math.MinInt64)}},
		{"floats", map[string]any{"pi": 3.141592653589793, "tiny": 1e-300, "big": 1.5e300, "zero": 0.0, "half": 0.5}},
		{"invalid UTF-8 and NUL", map[string]any{"v": "a\xffb\x00c", "bad\x00key": 1}},
		{"long string", map[string]any{"long": strings.Repeat("ä", 2000)}},
		{"empty", nil},
		{"string slice", map[string]any{"labels": []string{"b", "a"}, "map": map[string]string{"y": "1", "x": "2"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := l.Write(ctx, Entry{Actor: "tester\x00", Action: "test.details", Details: tt.details, Error: "e\xff"}); err != nil {
				t.Fatal(err)
			}
			broken, err := l.Verify(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if broken != 0 {
				t.Fatalf("chain broken at %d", broken)
			}
		})
	}
}

// TestVerifyTampering changes stored rows behind the triggers' back and
// checks that Verify reports the first affected entry.
func TestVerifyTampering(t *testing.T) {
	pool := startDB(t)
	l := New(pool, quietLogger())
	ctx := context.Background()
	tests := []struct {
		name   string
		tamper string
		// broken is the position (1-based) of the entry Verify must report.
		broken int
	}{
		{"changed details", `UPDATE audit_log SET details = '{"n": 99}' WHERE id = $1`, 3},
		{"changed actor", `UPDATE audit_log SET actor = 'mallory' WHERE id = $1`, 3},
		{"changed result", `UPDATE audit_log SET result = 'ok' WHERE id = $1`, 3},
		// The successor of a deleted row no longer links to its predecessor.
		{"deleted middle row", `DELETE FROM audit_log WHERE id = $1`, 4},
		{"swapped hashes", `UPDATE audit_log AS a SET hash = b.hash FROM audit_log AS b
			WHERE (a.id = $1 AND b.id = $1 + 1) OR (a.id = $1 + 1 AND b.id = $1)`, 3},
		{"recomputed hash without link", `UPDATE audit_log SET prev_hash = hash WHERE id = $1`, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			execUnguarded(t, pool, "DELETE FROM audit_log")
			var ids []int64
			for i := 0; i < 5; i++ {
				if err := l.Write(ctx, Entry{Actor: "alice", Action: "test.tamper", Result: ResultDenied, Details: map[string]any{"n": i}}); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := pool.Query(ctx, "SELECT id FROM audit_log ORDER BY id")
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			rows.Close()
			if broken, err := l.Verify(ctx); err != nil || broken != 0 {
				t.Fatalf("untouched chain: broken=%d err=%v", broken, err)
			}
			execUnguarded(t, pool, tt.tamper, ids[2])
			broken, err := l.Verify(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if want := ids[tt.broken-1]; broken != want {
				t.Fatalf("Verify reported %d, want %d", broken, want)
			}
		})
	}
}

// TestAuditLogGuards checks that UPDATE, DELETE and TRUNCATE of audit_log
// fail while the triggers are active.
func TestAuditLogGuards(t *testing.T) {
	pool := startDB(t)
	l := New(pool, quietLogger())
	ctx := context.Background()
	if err := l.Write(ctx, Entry{Actor: "alice", Action: "test.guard"}); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		sql  string
	}{
		{"update", "UPDATE audit_log SET actor = 'x'"},
		{"delete", "DELETE FROM audit_log"},
		{"truncate", "TRUNCATE audit_log"},
		{"truncate cascade", "TRUNCATE audit_log CASCADE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, tt.sql)
			if err == nil || !strings.Contains(err.Error(), "append-only") {
				t.Fatalf("%s: err = %v, want append-only error", tt.sql, err)
			}
			var n int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM audit_log").Scan(&n); err != nil || n != 1 {
				t.Fatalf("rows %d err %v", n, err)
			}
		})
	}
}

type countingCounter struct{ n atomic.Int64 }

func (c *countingCounter) Inc() { c.n.Add(1) }

// TestWriteFailuresCounted checks that failed writes increment the counter
// set with CountFailures and successful ones do not.
func TestWriteFailuresCounted(t *testing.T) {
	pool := startDB(t)
	l := New(pool, quietLogger())
	c := &countingCounter{}
	l.CountFailures(c)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
		want int64
	}{
		{"success", context.Background(), 0},
		{"canceled context", canceled, 1},
		{"success after failure", context.Background(), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_ = l.Write(tt.ctx, Entry{Actor: "a", Action: "test.fail"})
			if got := c.n.Load(); got != tt.want {
				t.Fatalf("failures = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestVerifyBatches exercises the keyset SQL query across empty tables, exact
// batch multiples, broken entries in later batches, broken PrevHash at a batch
// boundary, and canceled contexts.
func TestVerifyBatches(t *testing.T) {
	pool := startDB(t)
	l := New(pool, quietLogger())
	ctx := context.Background()

	if broken, err := verifyChain(ctx, 2, l.fetchAuditChainBatch); err != nil || broken != 0 {
		t.Fatalf("empty table: broken=%d err=%v", broken, err)
	}

	var ids []int64
	for i := 0; i < 6; i++ {
		if err := l.Write(ctx, Entry{Actor: "alice", Action: "test.batch", Details: map[string]any{"n": i}}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := pool.Query(ctx, "SELECT id FROM audit_log ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	// Exact multiple of batchSize (6 entries, batch size 2 -> 3 full batches + empty terminator).
	if broken, err := verifyChain(ctx, 2, l.fetchAuditChainBatch); err != nil || broken != 0 {
		t.Fatalf("valid multi-batch chain: broken=%d err=%v", broken, err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if broken, err := l.Verify(canceled); err == nil || broken != 0 {
		t.Fatalf("canceled context: broken=%d err=%v", broken, err)
	}

	// Tamper with an entry inside batch 2 (ids[3], 4th row).
	execUnguarded(t, pool, "UPDATE audit_log SET actor = 'mallory' WHERE id = $1", ids[3])
	if broken, err := verifyChain(ctx, 2, l.fetchAuditChainBatch); err != nil || broken != ids[3] {
		t.Fatalf("tampered batch 2 entry: broken=%d want=%d err=%v", broken, ids[3], err)
	}

	// Tamper with PrevHash at the boundary between batch 1 and batch 2 (ids[2], 3rd row).
	execUnguarded(t, pool, "UPDATE audit_log SET prev_hash = hash WHERE id = $1", ids[2])
	if broken, err := verifyChain(ctx, 2, l.fetchAuditChainBatch); err != nil || broken != ids[2] {
		t.Fatalf("broken boundary prev_hash: broken=%d want=%d err=%v", broken, ids[2], err)
	}
}
