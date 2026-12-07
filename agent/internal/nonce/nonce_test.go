package nonce

import (
	"errors"
	"os"
	"path/filepath"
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
		{"already expired nonce is not stored", []step{
			{"a", now.Add(-time.Second), now, nil},
			{"a", now.Add(time.Minute), now, nil},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Open("", now)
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

	c, err := Open(path, now)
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
		name     string
		reopenAt time.Time
		nonce    string
		wantErr  error
		wantLen  int
	}{
		{"replay after restart", now.Add(5 * time.Second), "long", ErrReplay, 2},
		{"short entry survives restart", now.Add(5 * time.Second), "short", ErrReplay, 2},
		{"expired entry pruned on load", now.Add(time.Minute), "short", nil, 1},
		{"all pruned later", now.Add(time.Hour), "long", nil, 0},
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
			r, err := Open(p, tt.reopenAt)
			if err != nil {
				t.Fatal(err)
			}
			if r.Len() != tt.wantLen {
				t.Fatalf("len = %d, want %d", r.Len(), tt.wantLen)
			}
			if err := r.Use([]byte(tt.nonce), tt.reopenAt.Add(time.Minute), tt.reopenAt); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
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
	if _, err := Open(p, now); err == nil {
		t.Fatal("corrupt cache must fail closed")
	}

	c, _ := Open("", now)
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
	c, err := Open(filepath.Join(dir, "missing-dir", DefaultFile), now)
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
