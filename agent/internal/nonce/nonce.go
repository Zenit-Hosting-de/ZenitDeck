// Package nonce implements the persistent replay cache for signed actions.
//
// Every accepted action nonce is remembered until its expiry (the action's
// expires_at plus the allowed clock skew). Changes are appended to a synced
// journal file (0600) in the state directory so that a restart of the agent
// does not reopen the replay window without rewriting the full cache on every
// action. The journal is atomically compacted (temp file + fsync + rename) when
// it grows past 2 * max(len(active), 64) records, and legacy single-object JSON
// files (version 1) are loaded cleanly and migrated on the next write.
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
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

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

const (
	legacyVersion          = 1
	journalVersion         = 2
	minCompactionThreshold = 64
	// maxCacheFileBytes bounds the size read from disk so a corrupt file cannot OOM the agent.
	maxCacheFileBytes = 128 << 20
)

// Cache is a persistent set of nonces with expiry. It is safe for concurrent use.
type Cache struct {
	path       string
	maxEntries int

	mu                 sync.Mutex
	entries            map[string]time.Time // hex(nonce) -> expiry
	floor              time.Time            // latest expiry of a pruned or unrecorded nonce
	lastPersistedFloor int64                // highest floor (unix seconds) durably written
	logEntries         int                  // number of journal records currently on disk
	needsCompact       bool                 // true when file must be atomically rewritten before appending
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

type journalHeader struct {
	Version     int   `json:"version"`
	PrunedUntil int64 `json:"pruned_until,omitempty"`
}

type journalRecord struct {
	Nonce       string `json:"n,omitempty"`
	Expires     *int64 `json:"e,omitempty"` // unix seconds
	PrunedUntil int64  `json:"f,omitempty"` // unix seconds
}

// Open loads the cache from path (a missing file yields an empty cache). An
// empty path creates an in-memory cache (only for tests). Nothing is pruned
// against the current clock on load: the local clock at startup may differ from
// the corrected time base the entries were stored with, so pruning waits for
// the first Use.
func Open(path string) (*Cache, error) {
	c := &Cache{path: path, maxEntries: DefaultMaxEntries, entries: map[string]time.Time{}}
	if path == "" {
		return c, nil
	}
	data, err := readCacheFile(path)
	if errors.Is(err, os.ErrNotExist) {
		c.needsCompact = true
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read nonce cache: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("parse nonce cache %s: empty file", path)
	}

	if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
		firstLine := bytes.TrimSpace(data[:nl])
		if hdr, ok, err := tryParseJournalHeader(firstLine); err != nil {
			return nil, fmt.Errorf("parse nonce cache %s: %w", path, err)
		} else if ok {
			if err := c.loadJournal(hdr, data[nl+1:]); err != nil {
				return nil, fmt.Errorf("parse nonce cache %s: %w", path, err)
			}
			return c, nil
		}
	}

	if err := c.loadLegacy(data); err != nil {
		// A corrupt cache must not silently reopen the replay window.
		return nil, fmt.Errorf("parse nonce cache %s: %w", path, err)
	}
	return c, nil
}

func readCacheFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0) // #nosec G304 -- caller supplies configured state path
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Size() > maxCacheFileBytes {
		return nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", path, maxCacheFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCacheFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCacheFileBytes {
		return nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", path, maxCacheFileBytes)
	}
	return data, nil
}

func tryParseJournalHeader(line []byte) (journalHeader, bool, error) {
	var hdr journalHeader
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&hdr); err != nil {
		return journalHeader{}, false, nil
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return journalHeader{}, false, nil
	}
	if hdr.Version != journalVersion {
		return journalHeader{}, false, nil
	}
	if hdr.PrunedUntil < 0 {
		return journalHeader{}, false, errors.New("negative pruned_until in journal header")
	}
	return hdr, true, nil
}

func (c *Cache) loadJournal(hdr journalHeader, rest []byte) error {
	if hdr.PrunedUntil > 0 {
		c.advanceFloorLocked(hdr.PrunedUntil)
	}
	for len(rest) > 0 {
		idx := bytes.IndexByte(rest, '\n')
		if idx < 0 {
			// Incomplete trailing line (crash before newline was written).
			// Committed writes always include '\n' before fsync returns, so
			// ignore the tail fragment and rewrite atomically on next write.
			c.needsCompact = true
			break
		}
		line := rest[:idx]
		rest = rest[idx+1:]
		if err := c.applyJournalLineLocked(line); err != nil {
			return err
		}
		c.logEntries++
	}
	return nil
}

func (c *Cache) applyJournalLineLocked(line []byte) error {
	var rec journalRecord
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data in journal record")
	}
	if rec.PrunedUntil < 0 {
		return errors.New("negative floor in journal record")
	}
	if rec.Nonce == "" {
		if rec.Expires != nil || rec.PrunedUntil == 0 {
			return errors.New("invalid journal record")
		}
		c.advanceFloorLocked(rec.PrunedUntil)
		return nil
	}
	if rec.Expires == nil {
		return errors.New("journal entry missing expiry")
	}
	if err := validateNonceHex(rec.Nonce, "journal"); err != nil {
		return err
	}
	if rec.PrunedUntil > 0 {
		c.advanceFloorLocked(rec.PrunedUntil)
	}
	exp := time.Unix(*rec.Expires, 0)
	if !exp.After(c.floor) {
		return nil
	}
	if prev, ok := c.entries[rec.Nonce]; !ok || exp.After(prev) {
		c.entries[rec.Nonce] = exp
	}
	return nil
}

func (c *Cache) advanceFloorLocked(unixSec int64) {
	f := time.Unix(unixSec, 0)
	if f.After(c.floor) {
		c.floor = f
	}
	if unixSec > c.lastPersistedFloor {
		c.lastPersistedFloor = unixSec
	}
	for k, exp := range c.entries {
		if !exp.After(c.floor) {
			delete(c.entries, k)
		}
	}
}

func (c *Cache) loadLegacy(data []byte) error {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return errors.New("expected JSON object")
	}
	var f fileFormat
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	if f.Version != 0 && f.Version != legacyVersion {
		return fmt.Errorf("unsupported nonce cache version %d", f.Version)
	}
	if f.PrunedUntil < 0 {
		return errors.New("negative pruned_until")
	}
	for _, e := range f.Entries {
		if e.Nonce == "" {
			return errors.New("legacy nonce is empty")
		}
		key := strings.ToLower(e.Nonce)
		if err := validateNonceHex(key, "legacy"); err != nil {
			return err
		}
		exp := time.Unix(e.Expires, 0)
		if prev, ok := c.entries[key]; !ok || exp.After(prev) {
			c.entries[key] = exp
		}
	}
	if f.PrunedUntil > 0 {
		c.floor = time.Unix(f.PrunedUntil, 0)
		c.lastPersistedFloor = f.PrunedUntil
	}
	// Migrate legacy single-object JSON atomically on the next write.
	c.needsCompact = true
	return nil
}

func validateNonceHex(s, kind string) error {
	if s != strings.ToLower(s) {
		return fmt.Errorf("%s nonce must be lowercase hex", kind)
	}
	if _, err := hex.DecodeString(s); err != nil {
		return fmt.Errorf("invalid %s nonce hex: %w", kind, err)
	}
	return nil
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
		if err := c.persistFloorLocked(); err != nil {
			c.floor = old
			return fmt.Errorf("persist nonce cache: %w", err)
		}
		return nil
	}
	c.entries[key] = expires
	if err := c.persistEntryLocked(key, expires); err != nil {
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

func (c *Cache) shouldCompactLocked() bool {
	if c.needsCompact {
		return true
	}
	threshold := 2 * max(len(c.entries), minCompactionThreshold)
	return c.logEntries >= threshold
}

func (c *Cache) pendingFloorLocked() int64 {
	if c.floor.IsZero() {
		return 0
	}
	if f := ceilUnix(c.floor); f > 0 && f > c.lastPersistedFloor {
		return f
	}
	return 0
}

func (c *Cache) persistFloorLocked() error {
	if c.path == "" {
		return nil
	}
	if c.shouldCompactLocked() {
		return c.compactLocked()
	}
	newFloor := c.pendingFloorLocked()
	if newFloor == 0 {
		return nil
	}
	if err := c.appendLocked(journalRecord{PrunedUntil: newFloor}); err != nil {
		return err
	}
	c.lastPersistedFloor = newFloor
	c.logEntries++
	return nil
}

func (c *Cache) persistEntryLocked(key string, exp time.Time) error {
	if c.path == "" {
		return nil
	}
	if c.shouldCompactLocked() {
		return c.compactLocked()
	}
	expSec := ceilUnix(exp)
	rec := journalRecord{Nonce: key, Expires: &expSec}
	newFloor := c.pendingFloorLocked()
	if newFloor > 0 {
		rec.PrunedUntil = newFloor
	}
	if err := c.appendLocked(rec); err != nil {
		return err
	}
	if newFloor > 0 {
		c.lastPersistedFloor = newFloor
	}
	c.logEntries++
	return nil
}

func (c *Cache) appendLocked(rec journalRecord) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	f, err := os.OpenFile(c.path, os.O_WRONLY|os.O_APPEND|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600) // #nosec G304 -- caller supplies configured state path
	if err != nil {
		return err
	}
	fi, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return statErr
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("nonce cache %s is not a regular file", c.path)
	}
	startSize := fi.Size()

	n, err := f.Write(line)
	if err != nil || n != len(line) {
		if err == nil {
			err = io.ErrShortWrite
		}
		// Roll back a partial write so subsequent appends cannot follow junk.
		// Force atomic compaction on the next write in case truncation fails.
		_ = f.Truncate(startSize)
		_ = f.Sync()
		_ = f.Close()
		c.needsCompact = true
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		c.needsCompact = true
		return err
	}
	if err := f.Close(); err != nil {
		c.needsCompact = true
		return err
	}
	return nil
}

func (c *Cache) compactLocked() error {
	if fi, err := os.Lstat(c.path); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("nonce cache %s is not a regular file", c.path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var buf bytes.Buffer
	buf.Grow(64 * (len(c.entries) + 1))
	enc := json.NewEncoder(&buf)

	hdr := journalHeader{Version: journalVersion}
	var newFloor int64
	if !c.floor.IsZero() {
		if f := ceilUnix(c.floor); f > 0 {
			hdr.PrunedUntil = f
			newFloor = f
		}
	}
	if err := enc.Encode(hdr); err != nil {
		return err
	}
	for k, exp := range c.entries {
		expSec := ceilUnix(exp)
		if err := enc.Encode(journalRecord{Nonce: k, Expires: &expSec}); err != nil {
			return err
		}
	}
	if err := fsutil.WriteFileAtomic(c.path, buf.Bytes(), 0o600); err != nil {
		return err
	}
	c.needsCompact = false
	c.logEntries = len(c.entries)
	if newFloor > c.lastPersistedFloor {
		c.lastPersistedFloor = newFloor
	}
	return nil
}

// ceilUnix rounds up so a persisted time is never earlier than in memory.
func ceilUnix(t time.Time) int64 {
	secs := t.Unix()
	if t.Nanosecond() > 0 {
		secs++
	}
	return secs
}
