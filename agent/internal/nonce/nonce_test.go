package nonce

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestCacheUse(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	type step struct {
		nonce   string
		expires time.Time
		at      time.Time
		wantErr error
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"fresh nonce accepted", []step{{"a", now.Add(time.Minute), now, nil}}},
		{"replay rejected", []step{
			{"a", now.Add(time.Minute), now, nil},
			{"a", now.Add(time.Minute), now.Add(10 * time.Second), ErrReplay},
		}},
		{"different nonces accepted", []step{
			{"a", now.Add(time.Minute), now, nil},
			{"b", now.Add(time.Minute), now, nil},
		}},
		{"reuse after expiry is not a replay (time window rejects it instead)", []step{
			{"a", now.Add(time.Minute), now, nil},
			{"a", now.Add(3 * time.Minute), now.Add(2 * time.Minute), nil},
		}},
		{"already expired nonce is not stored but raises the floor", []step{
			{"a", now.Add(-time.Second), now, nil},
			{"a", now.Add(-time.Second), now.Add(-time.Minute), ErrReplay},
			{"a", now.Add(time.Minute), now, nil},
		}},
		{"pruned nonce rejected when the time base moves backwards", []step{
			{"a", now.Add(time.Minute), now, nil},
			// Prunes "a" (expired at now+2m) and remembers its expiry.
			{"b", now.Add(5 * time.Minute), now.Add(2 * time.Minute), nil},
			// A corrected clock set back by days must not reopen the window.
			{"a", now.Add(time.Minute), now.Add(-72 * time.Hour), ErrReplay},
			{"c", now.Add(time.Minute), now.Add(-72 * time.Hour), ErrReplay},
		}},
		{"fresh nonce after the floor accepted", []step{
			{"a", now.Add(time.Minute), now, nil},
			{"b", now.Add(5 * time.Minute), now.Add(2 * time.Minute), nil},
			{"c", now.Add(3 * time.Minute), now.Add(2 * time.Minute), nil},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Open("")
			if err != nil {
				t.Fatal(err)
			}
			for i, s := range tt.steps {
				if err := c.Use([]byte(s.nonce), s.expires, s.at); !errors.Is(err, s.wantErr) {
					t.Fatalf("step %d: err = %v, want %v", i, err, s.wantErr)
				}
			}
		})
	}
}

func TestCachePersistence(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), DefaultFile)

	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Use([]byte("long"), now.Add(10*time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := c.Use([]byte("short"), now.Add(30*time.Second), now); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}

	tests := []struct {
		name    string
		at      time.Time
		nonce   string
		wantErr error
		wantLen int
	}{
		{"replay after restart", now.Add(5 * time.Second), "long", ErrReplay, 2},
		{"short entry survives restart", now.Add(5 * time.Second), "short", ErrReplay, 2},
		// The local clock at startup may be ahead of the corrected time base:
		// entries are kept until a Use with the corrected time prunes them.
		{"no pruning with a different time base on load", now.Add(-time.Minute), "short", ErrReplay, 2},
		{"expired entry pruned on use, floor rejects its reuse", now.Add(time.Minute), "short", ErrReplay, 1},
		{"floor survives restart", now.Add(time.Hour), "long", ErrReplay, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Copy the file so subtests do not influence each other.
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(t.TempDir(), DefaultFile)
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := Open(p)
			if err != nil {
				t.Fatal(err)
			}
			if r.Len() != 2 {
				t.Fatalf("len after load = %d, want 2", r.Len())
			}
			// The original expiry: a pruned nonce stays rejected even when
			// it is presented again with its own (signed) expiry.
			exp := now.Add(10 * time.Minute)
			if tt.nonce == "short" {
				exp = now.Add(30 * time.Second)
			}
			if err := r.Use([]byte(tt.nonce), exp, tt.at); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if r.Len() != tt.wantLen {
				t.Fatalf("len = %d, want %d", r.Len(), tt.wantLen)
			}
			// The floor is persisted: a restarted cache still rejects.
			if tt.wantLen < 2 {
				r2, err := Open(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := r2.Use([]byte(tt.nonce), exp, now.Add(-72*time.Hour)); !errors.Is(err, ErrReplay) {
					t.Fatalf("after restart with clock set back: err = %v, want ErrReplay", err)
				}
			}
		})
	}
}

func TestCacheCorruptAndFull(t *testing.T) {
	now := time.Now()
	p := filepath.Join(t.TempDir(), DefaultFile)
	if err := os.WriteFile(p, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p); err == nil {
		t.Fatal("corrupt cache must fail closed")
	}

	c, _ := Open("")
	c.SetMaxEntries(1)
	if err := c.Use([]byte("a"), now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := c.Use([]byte("b"), now.Add(time.Minute), now); !errors.Is(err, ErrFull) {
		t.Fatalf("err = %v, want ErrFull", err)
	}
	if err := c.Use(nil, now.Add(time.Minute), now); err == nil {
		t.Fatal("empty nonce must fail")
	}
}

func TestPersistFailureDoesNotRecord(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	c, err := Open(filepath.Join(dir, "missing-dir", DefaultFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Use([]byte("a"), now.Add(time.Minute), now); err == nil {
		t.Fatal("expected persistence error")
	}
	if c.Len() != 0 {
		t.Fatal("nonce must not be recorded when persisting fails")
	}
}

func fileInode(t *testing.T, path string) uint64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected stat sys type %T", st.Sys())
	}
	return sys.Ino
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(data, []byte{'\n'})
}

func TestJournalAppendAndCompaction(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), DefaultFile)
	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}

	// First write creates the journal file atomically.
	if err := c.Use([]byte("n-000"), now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	firstIno := fileInode(t, path)
	if got := countLines(t, path); got != 2 {
		t.Fatalf("lines after first write = %d, want 2 (header + 1 entry)", got)
	}

	// Rotate through entries so active count stays 1; writes 2..128 must append
	// in place without rewriting the file (same inode).
	threshold := 2 * minCompactionThreshold
	for i := 1; i < threshold; i++ {
		at := now.Add(time.Duration(i*2) * time.Minute)
		nonce := fmt.Sprintf("n-%03d", i)
		if err := c.Use([]byte(nonce), at.Add(time.Minute), at); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if gotIno := fileInode(t, path); gotIno != firstIno {
			t.Fatalf("step %d triggered unexpected compaction (inode %d != %d)", i, gotIno, firstIno)
		}
	}
	if got := countLines(t, path); got != 1+threshold {
		t.Fatalf("lines before compaction = %d, want %d", got, 1+threshold)
	}

	// Entry 128 crosses threshold (logEntries == 128 >= 2*max(1, 64)) and
	// triggers atomic compaction (new inode, shrunk back to header + 1 entry).
	compactAt := now.Add(time.Duration(threshold*2) * time.Minute)
	lastNonce := fmt.Sprintf("n-%03d", threshold)
	if err := c.Use([]byte(lastNonce), compactAt.Add(time.Minute), compactAt); err != nil {
		t.Fatal(err)
	}
	compactedIno := fileInode(t, path)
	if compactedIno == firstIno {
		t.Fatal("expected atomic compaction (new inode)")
	}
	if got := countLines(t, path); got != 2 {
		t.Fatalf("lines after compaction = %d, want 2", got)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode after compaction = %v, want 0600", st.Mode().Perm())
	}

	// Reload verifies both the last live nonce and the raised floor survived.
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if r.Len() != 1 {
		t.Fatalf("len after reload = %d, want 1", r.Len())
	}
	if err := r.Use([]byte(lastNonce), compactAt.Add(time.Minute), compactAt); !errors.Is(err, ErrReplay) {
		t.Fatalf("last live nonce replay = %v, want ErrReplay", err)
	}
	if err := r.Use([]byte("n-000"), now.Add(time.Minute), now); !errors.Is(err, ErrReplay) {
		t.Fatalf("pruned nonce after compaction = %v, want ErrReplay", err)
	}
}

func TestJournalCompactionScalesWithActiveEntries(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), DefaultFile)
	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}

	// Insert 100 active nonces (never expiring during loop).
	// Threshold must grow with len(active), so compaction does not fire at 128.
	if err := c.Use([]byte("a-000"), now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	ino := fileInode(t, path)
	for i := 1; i < 100; i++ {
		if err := c.Use([]byte(fmt.Sprintf("a-%03d", i)), now.Add(time.Hour), now); err != nil {
			t.Fatal(err)
		}
	}
	// Now add 99 more active nonces (total 199 active): still no compaction because 198 < 2*199.
	for i := 100; i < 199; i++ {
		if err := c.Use([]byte(fmt.Sprintf("a-%03d", i)), now.Add(time.Hour), now); err != nil {
			t.Fatal(err)
		}
	}
	if fileInode(t, path) != ino {
		t.Fatal("unexpected compaction while all entries remain active")
	}
	// Advance past expiry for the first 199 entries; logEntries == 199 >= 2*max(1, 64) triggers compaction.
	after := now.Add(2 * time.Hour)
	if err := c.Use([]byte("fresh"), after.Add(time.Hour), after); err != nil {
		t.Fatal(err)
	}
	if fileInode(t, path) == ino {
		t.Fatal("expected compaction after active entries expired")
	}
	if got := countLines(t, path); got != 2 {
		t.Fatalf("lines after compaction = %d, want 2", got)
	}
}

func TestJournalFloorOnlyAppendAndReload(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), DefaultFile)
	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Use([]byte("live"), now.Add(10*time.Minute), now); err != nil {
		t.Fatal(err)
	}
	ino := fileInode(t, path)
	// Already expired nonce raises floor via floor-only journal append.
	if err := c.Use([]byte("old"), now.Add(-time.Second), now); err != nil {
		t.Fatal(err)
	}
	if fileInode(t, path) != ino {
		t.Fatal("expected append without compaction for floor update")
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if r.Len() != 1 {
		t.Fatalf("len = %d, want 1", r.Len())
	}
	if err := r.Use([]byte("old"), now.Add(-time.Second), now.Add(-time.Hour)); !errors.Is(err, ErrReplay) {
		t.Fatalf("err = %v, want ErrReplay", err)
	}
	if err := r.Use([]byte("live"), now.Add(10*time.Minute), now); !errors.Is(err, ErrReplay) {
		t.Fatalf("err = %v, want ErrReplay", err)
	}
}

func TestJournalTruncatedTailRecovery(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, tail := range []string{`{"n":"6363","e":17961`, "\x00\x00\x00\x00", `{"n":"6363","e":1796126460}`} {
		t.Run(fmt.Sprintf("tail=%q", tail), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), DefaultFile)
			c, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Use([]byte("aa"), now.Add(5*time.Minute), now); err != nil {
				t.Fatal(err)
			}
			if err := c.Use([]byte("bb"), now.Add(5*time.Minute), now); err != nil {
				t.Fatal(err)
			}

			// Simulate a crash leaving an incomplete trailing fragment without '\n'.
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(tail); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()

			r, err := Open(path)
			if err != nil {
				t.Fatalf("expected recovery from truncated tail, got %v", err)
			}
			if r.Len() != 2 {
				t.Fatalf("len = %d, want 2", r.Len())
			}
			if err := r.Use([]byte("aa"), now.Add(5*time.Minute), now); !errors.Is(err, ErrReplay) {
				t.Fatalf("aa replay = %v, want ErrReplay", err)
			}
			// Next write must compact atomically and eliminate the fragment.
			if err := r.Use([]byte("cc"), now.Add(5*time.Minute), now); err != nil {
				t.Fatal(err)
			}
			r2, err := Open(path)
			if err != nil {
				t.Fatalf("reload after repair failed: %v", err)
			}
			if r2.Len() != 3 {
				t.Fatalf("len after repair = %d, want 3", r2.Len())
			}
			if r2.needsCompact {
				t.Fatal("journal should be clean after compaction repair")
			}
		})
	}
}

func TestJournalCorruptAndSymlinkRejected(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		data string
	}{
		{"empty file", ""},
		{"null json", "null"},
		{"unsupported legacy version", `{"version":99,"entries":[]}`},
		{"negative legacy floor", `{"version":1,"entries":[],"pruned_until":-1}`},
		{"v2 header with legacy entries field", "{\"version\":2,\"entries\":[]}\n"},
		{"v2 header negative floor", "{\"version\":2,\"pruned_until\":-5}\n"},
		{"complete corrupt line", "{\"version\":2}\n{broken\n"},
		{"mid-file corrupt line", "{\"version\":2}\n{\"n\":\"61\",\"e\":100}\n{bad}\n{\"n\":\"62\",\"e\":100}\n"},
		{"blank line in journal", "{\"version\":2}\n\n{\"n\":\"61\",\"e\":100}\n"},
		{"invalid hex nonce", "{\"version\":2}\n{\"n\":\"zz\",\"e\":100}\n"},
		{"uppercase hex nonce", "{\"version\":2}\n{\"n\":\"AA\",\"e\":100}\n"},
		{"missing expiry", "{\"version\":2}\n{\"n\":\"aa\"}\n"},
		{"empty record", "{\"version\":2}\n{}\n"},
		{"unknown field in record", "{\"version\":2}\n{\"n\":\"aa\",\"e\":100,\"x\":1}\n"},
		{"trailing token on record", "{\"version\":2}\n{\"n\":\"aa\",\"e\":100} {}\n"},
		{"nul line with newline", "{\"version\":2}\n\x00\x00\n"},
		{"truncated header line", `{"version":2`},
		{"mixed legacy and journal", "{\"version\":1,\"entries\":[]}\n{\"n\":\"aa\",\"e\":100}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), DefaultFile)
			if err := os.WriteFile(p, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(p); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	t.Run("symlink rejected on open and append", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.json")
		c, err := Open(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Use([]byte("seed"), now.Add(time.Minute), now); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(link); err == nil {
			t.Fatal("expected symlink rejection on Open")
		}
		// Swap an active cache file with a symlink and ensure Use fails closed.
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
		realFile := filepath.Join(dir, "real.json")
		if err := os.WriteFile(realFile, []byte("{\"version\":2}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realFile, target); err != nil {
			t.Fatal(err)
		}
		if err := c.Use([]byte("after-swap"), now.Add(time.Minute), now); err == nil {
			t.Fatal("expected symlink rejection on append")
		}
	})

	t.Run("deleted cache file fails closed on append", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), DefaultFile)
		c, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Use([]byte("seed"), now.Add(time.Minute), now); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := c.Use([]byte("second"), now.Add(time.Minute), now); err == nil {
			t.Fatal("expected error when cache file disappears before append")
		}
		if c.Len() != 1 {
			t.Fatalf("len = %d, want 1 after failed append", c.Len())
		}
	})
}

func TestLegacyJSONMigration(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	exp1 := now.Add(5 * time.Minute).Unix()
	floor := now.Add(-time.Minute).Unix()

	legacy := fileFormat{
		Version:     1,
		Entries:     []entry{{Nonce: hex.EncodeToString([]byte("legacy1")), Expires: exp1}},
		PrunedUntil: floor,
	}
	compactJSON, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	prettyJSON, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	v0JSON, err := json.Marshal(fileFormat{
		Version:     0,
		Entries:     legacy.Entries,
		PrunedUntil: floor,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"compact no newline", compactJSON},
		{"compact with newline", append(append([]byte{}, compactJSON...), '\n')},
		{"pretty printed", prettyJSON},
		{"version 0", v0JSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), DefaultFile)
			if err := os.WriteFile(path, tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := Open(path)
			if err != nil {
				t.Fatalf("Open legacy failed: %v", err)
			}
			if c.Len() != 1 {
				t.Fatalf("len = %d, want 1", c.Len())
			}
			if err := c.Use([]byte("legacy1"), time.Unix(exp1, 0), now); !errors.Is(err, ErrReplay) {
				t.Fatalf("legacy replay = %v, want ErrReplay", err)
			}
			if err := c.Use([]byte("old"), time.Unix(floor, 0), now.Add(-time.Hour)); !errors.Is(err, ErrReplay) {
				t.Fatalf("legacy floor replay = %v, want ErrReplay", err)
			}

			// First write migrates atomically to v2 journal with mode 0600.
			if err := c.Use([]byte("new1"), now.Add(6*time.Minute), now); err != nil {
				t.Fatal(err)
			}
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("migrated mode = %v, want 0600", st.Mode().Perm())
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(raw), `{"version":2,`) {
				t.Fatalf("expected migrated v2 header, got %q", string(raw))
			}

			r, err := Open(path)
			if err != nil {
				t.Fatalf("reopen after migration failed: %v", err)
			}
			if r.Len() != 2 {
				t.Fatalf("len after reopen = %d, want 2", r.Len())
			}
			if err := r.Use([]byte("legacy1"), time.Unix(exp1, 0), now); !errors.Is(err, ErrReplay) {
				t.Fatalf("legacy1 after reopen = %v, want ErrReplay", err)
			}
			if err := r.Use([]byte("new1"), now.Add(6*time.Minute), now); !errors.Is(err, ErrReplay) {
				t.Fatalf("new1 after reopen = %v, want ErrReplay", err)
			}
			if err := r.Use([]byte("old"), time.Unix(floor, 0), now.Add(-time.Hour)); !errors.Is(err, ErrReplay) {
				t.Fatalf("floor after reopen = %v, want ErrReplay", err)
			}
		})
	}
}

func TestLegacyHexNormalizationAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	exp1 := now.Add(5 * time.Minute).Unix()
	exp2 := now.Add(10 * time.Minute).Unix()

	t.Run("uppercase hex migrates cleanly to lowercase v2 journal", func(t *testing.T) {
		raw, err := json.Marshal(fileFormat{
			Version: 1,
			Entries: []entry{
				{Nonce: "AABBCC", Expires: exp1},
				{Nonce: "aabbcc", Expires: exp2},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), DefaultFile)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Open(path)
		if err != nil {
			t.Fatalf("Open uppercase legacy failed: %v", err)
		}
		if c.Len() != 1 {
			t.Fatalf("len = %d, want 1 after merging case variants", c.Len())
		}
		nonceBytes, _ := hex.DecodeString("aabbcc")
		if err := c.Use(nonceBytes, time.Unix(exp2, 0), now); !errors.Is(err, ErrReplay) {
			t.Fatalf("uppercase legacy replay = %v, want ErrReplay", err)
		}
		// Trigger migration to v2 journal.
		if err := c.Use([]byte("next"), now.Add(6*time.Minute), now); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "AABBCC") || !strings.Contains(string(data), `"aabbcc"`) {
			t.Fatalf("migrated journal did not normalize nonce to lowercase: %q", string(data))
		}
		r, err := Open(path)
		if err != nil {
			t.Fatalf("reopen after uppercase legacy migration failed: %v", err)
		}
		if err := r.Use(nonceBytes, time.Unix(exp2, 0), now); !errors.Is(err, ErrReplay) {
			t.Fatalf("replay after reopen = %v, want ErrReplay", err)
		}
	})

	for _, bad := range []struct {
		name  string
		nonce string
	}{
		{"non-hex", "zz11"},
		{"odd-length", "abc"},
		{"empty", ""},
	} {
		t.Run("invalid legacy rejected/"+bad.name, func(t *testing.T) {
			raw, err := json.Marshal(fileFormat{
				Version: 1,
				Entries: []entry{{Nonce: bad.nonce, Expires: exp1}},
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), DefaultFile)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(path); err == nil {
				t.Fatalf("expected invalid legacy nonce %q to be rejected", bad.nonce)
			}
		})
	}
}

func TestCacheConcurrentUse(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), DefaultFile)
	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}

	const numNonces = 160
	const workersPerNonce = 4
	var accepted atomic.Int64
	var wg sync.WaitGroup
	for i := range numNonces {
		nonce := []byte(fmt.Sprintf("concurrent-%03d", i))
		for range workersPerNonce {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := c.Use(nonce, now.Add(10*time.Minute), now)
				if err == nil {
					accepted.Add(1)
				} else if !errors.Is(err, ErrReplay) {
					t.Errorf("unexpected error: %v", err)
				}
			}()
		}
	}
	wg.Wait()

	if got := accepted.Load(); got != numNonces {
		t.Fatalf("accepted = %d, want %d", got, numNonces)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if r.Len() != numNonces {
		t.Fatalf("reloaded len = %d, want %d", r.Len(), numNonces)
	}
	for i := range numNonces {
		nonce := []byte(fmt.Sprintf("concurrent-%03d", i))
		if err := r.Use(nonce, now.Add(10*time.Minute), now); !errors.Is(err, ErrReplay) {
			t.Fatalf("nonce %d replay after reload = %v, want ErrReplay", i, err)
		}
	}
}
