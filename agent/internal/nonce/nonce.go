// Package nonce implements the persistent replay cache for signed actions.
//
// Every accepted action nonce is remembered until its expiry (the action's
// expires_at plus the allowed clock skew). The cache is persisted to a JSON
// file in the state directory after every change so that a restart of the
// agent does not reopen the replay window.
//
// Expired entries are pruned on every insert, using the same (panel corrected)
// time base the caller uses for the action time window. The latest expiry
// ever pruned is remembered as a floor: a nonce whose expiry is not after the
// floor is rejected as a possible replay, whatever the current time says.
// This keeps the replay protection intact when the time base moves backwards
// (a corrected clock, a restart with a different local clock), because a
// pruned nonce can no longer be told apart from an unused one.
package nonce

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
)

// DefaultFile is the cache file name inside the state directory.
const DefaultFile = "nonces.json"

// ErrReplay is returned when a nonce was already used.
var ErrReplay = errors.New("nonce already used (replay)")

// ErrFull is returned when the cache reached its capacity.
var ErrFull = errors.New("nonce cache full")

// DefaultMaxEntries bounds the cache size. With action lifetimes of about a
// minute this allows far more actions per minute than the panel ever sends.
const DefaultMaxEntries = 100_000

// Cache is a persistent set of nonces with expiry. It is safe for concurrent use.
type Cache struct {
	path       string
	maxEntries int

	mu      sync.Mutex
	entries map[string]time.Time // hex(nonce) -> expiry
	floor   time.Time            // latest expiry of a pruned or unrecorded nonce
}

type fileFormat struct {
	Version int     `json:"version"`
	Entries []entry `json:"entries"`
	// PrunedUntil is the floor (unix seconds, rounded up).
	PrunedUntil int64 `json:"pruned_until,omitempty"`
}

type entry struct {
	Nonce   string `json:"nonce"`
	Expires int64  `json:"expires"` // unix seconds
}

// Open loads the cache from path (a missing file yields an empty cache). An
// empty path creates an in-memory cache (only for tests). Nothing is pruned
// on load: the local clock at startup may differ from the corrected time base
// the entries were stored with, so pruning waits for the first Use.
func Open(path string) (*Cache, error) {
	c := &Cache{path: path, maxEntries: DefaultMaxEntries, entries: map[string]time.Time{}}
	if path == "" {
		return c, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read nonce cache: %w", err)
	}
	var f fileFormat
	if err := json.Unmarshal(data, &f); err != nil {
		// A corrupt cache must not silently reopen the replay window.
		return nil, fmt.Errorf("parse nonce cache %s: %w", path, err)
	}
	for _, e := range f.Entries {
		c.entries[e.Nonce] = time.Unix(e.Expires, 0)
	}
	if f.PrunedUntil > 0 {
		c.floor = time.Unix(f.PrunedUntil, 0)
	}
	return c, nil
}

// SetMaxEntries changes the capacity (for tests and tuning).
func (c *Cache) SetMaxEntries(n int) {
	c.mu.Lock()
	c.maxEntries = n
	c.mu.Unlock()
}

// Len returns the number of live entries.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Use records nonce with the given expiry. It returns ErrReplay if the nonce
// is already present, or if its expiry is not after the floor of pruned
// entries (it may have been used and pruned before). The new state is
// persisted before Use returns; if persisting fails the nonce is not recorded
// and an error is returned, so callers must reject the action (fail closed).
func (c *Cache) Use(nonce []byte, expires, now time.Time) error {
	if len(nonce) == 0 {
		return errors.New("empty nonce")
	}
	key := hex.EncodeToString(nonce)
	c.mu.Lock()
	defer c.mu.Unlock()

	c.pruneLocked(now)
	if _, seen := c.entries[key]; seen {
		return ErrReplay
	}
	if !expires.After(c.floor) {
		return ErrReplay
	}
	if len(c.entries) >= c.maxEntries {
		return ErrFull
	}
	if !expires.After(now) {
		// Already expired: instead of storing the nonce, raise the floor so
		// it can never be accepted again.
		old := c.floor
		c.floor = expires
		if err := c.persistLocked(); err != nil {
			c.floor = old
			return fmt.Errorf("persist nonce cache: %w", err)
		}
		return nil
	}
	c.entries[key] = expires
	if err := c.persistLocked(); err != nil {
		delete(c.entries, key)
		return fmt.Errorf("persist nonce cache: %w", err)
	}
	return nil
}

func (c *Cache) pruneLocked(now time.Time) {
	for k, exp := range c.entries {
		if !exp.After(now) {
			delete(c.entries, k)
			if exp.After(c.floor) {
				c.floor = exp
			}
		}
	}
}

func (c *Cache) persistLocked() error {
	if c.path == "" {
		return nil
	}
	f := fileFormat{Version: 1, Entries: make([]entry, 0, len(c.entries))}
	for k, exp := range c.entries {
		f.Entries = append(f.Entries, entry{Nonce: k, Expires: ceilUnix(exp)})
	}
	if !c.floor.IsZero() {
		f.PrunedUntil = ceilUnix(c.floor)
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(c.path, data, 0o600)
}

// ceilUnix rounds up so a persisted time is never earlier than in memory.
func ceilUnix(t time.Time) int64 {
	secs := t.Unix()
	if t.Nanosecond() > 0 {
		secs++
	}
	return secs
}
