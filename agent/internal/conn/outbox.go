package conn

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	k8sprovactions "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/k8sprov"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/protosafe"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// OutboxDir is the directory below the state directory that holds results
// of actions that finished while the panel was unreachable.
const OutboxDir = "outbox"

// quarantineDir holds outbox files that could not be decoded.
const quarantineDir = "quarantine"

// ErrResultTooLarge is returned by Put for a result larger than the whole
// outbox.
var ErrResultTooLarge = errors.New("action result larger than the outbox")

// ErrSecretResult is returned by Put when a result contains a secret and must
// not be persisted in plain text.
var ErrSecretResult = errors.New("action result contains a secret and cannot be persisted")

// Outbox persists action results that could not be delivered because the
// control stream was down (ARCHITECTURE.md 3.6). Each result is one file
// "<sequence>-<action id>.pb" (protobuf, mode 0600) written atomically; the
// files are sent in sequence order right after the next Welcome and removed
// once handed to the transport. When the outbox exceeds its entry or byte
// limit the oldest results are dropped and reported in a results_dropped
// event. Files that cannot be decoded are moved to outbox/quarantine (bounded
// like the outbox) instead of blocking delivery.
type Outbox struct {
	dir        string
	maxEntries int
	maxBytes   int64
	log        *slog.Logger

	mu      sync.Mutex
	seq     uint64
	dropped uint64
}

// OutboxEntry is a stored result.
type OutboxEntry struct {
	Name   string
	Result *agentv1.ActionResult
}

// OpenOutbox opens (and creates) the outbox directory dir.
func OpenOutbox(dir string, maxEntries int, maxBytes int64, log *slog.Logger) (*Outbox, error) {
	if maxEntries < 1 || maxBytes < 1 {
		return nil, fmt.Errorf("outbox: invalid limits (%d entries, %d bytes)", maxEntries, maxBytes)
	}
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("outbox: %w", err)
	}
	o := &Outbox{dir: dir, maxEntries: maxEntries, maxBytes: maxBytes, log: log}
	files, err := o.files()
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.seq > o.seq {
			o.seq = f.seq
		}
	}
	return o, nil
}

type outboxFile struct {
	name string
	seq  uint64
	size int64
}

// files lists the result files in sequence order. Dotfiles (temporary files
// of WriteFileAtomic) and directories are skipped.
func (o *Outbox) files() ([]outboxFile, error) {
	des, err := os.ReadDir(o.dir)
	if err != nil {
		return nil, fmt.Errorf("outbox: %w", err)
	}
	var out []outboxFile
	for _, de := range des {
		name := de.Name()
		if de.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".pb") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		seq, _ := strconv.ParseUint(strings.SplitN(name, "-", 2)[0], 10, 64)
		out = append(out, outboxFile{name: name, seq: seq, size: info.Size()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].seq != out[j].seq {
			return out[i].seq < out[j].seq
		}
		return out[i].name < out[j].name
	})
	return out, nil
}

// fileName builds the file name of a result; the action id is reduced to a
// safe character set (it is only informational, the content is authoritative).
func fileName(seq uint64, actionID string) string {
	var b strings.Builder
	for _, r := range actionID {
		if b.Len() >= 64 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return fmt.Sprintf("%020d-%s.pb", seq, b.String())
}

// Put stores a result. Secret-bearing results are refused with ErrSecretResult.
// If the outbox then exceeds its limits, the oldest results are removed and
// counted as dropped.
func (o *Outbox) Put(res *agentv1.ActionResult) error {
	if k8sprovactions.ContainsSecret(res) {
		return ErrSecretResult
	}
	protosafe.FixUTF8(res)
	data, err := proto.Marshal(res)
	if err != nil {
		return fmt.Errorf("outbox: encode result: %w", err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if int64(len(data)) > o.maxBytes {
		o.dropped++
		return fmt.Errorf("%w (%d bytes, limit %d)", ErrResultTooLarge, len(data), o.maxBytes)
	}
	o.seq++
	name := fileName(o.seq, res.GetActionId())
	if err := fsutil.WriteFileAtomic(filepath.Join(o.dir, name), data, 0o600); err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	return o.enforceLocked(name)
}

// enforceLocked removes the oldest files (never keep) until the outbox is
// within its limits.
func (o *Outbox) enforceLocked(keep string) error {
	files, err := o.files()
	if err != nil {
		return err
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	for i := 0; i < len(files) && (len(files)-i > o.maxEntries || total > o.maxBytes); i++ {
		f := files[i]
		if f.name == keep {
			continue
		}
		if err := os.Remove(filepath.Join(o.dir, f.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("outbox: %w", err)
		}
		total -= f.size
		o.dropped++
		o.log.Warn("outbox full, dropping oldest action result", "file", f.name,
			"max_entries", o.maxEntries, "max_bytes", o.maxBytes)
	}
	return nil
}

// Entries returns the stored results in the order they were stored. Files
// that cannot be read or decoded are moved to the quarantine directory.
func (o *Outbox) Entries() ([]OutboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	files, err := o.files()
	if err != nil {
		return nil, err
	}
	out := make([]OutboxEntry, 0, len(files))
	for _, f := range files {
		path := filepath.Join(o.dir, f.name)
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		res := &agentv1.ActionResult{}
		if err == nil {
			err = proto.Unmarshal(data, res)
		}
		if err == nil && res.GetActionId() == "" {
			err = errors.New("result without action id")
		}
		if err != nil {
			o.quarantineLocked(f.name, err)
			continue
		}
		out = append(out, OutboxEntry{Name: f.name, Result: res})
	}
	return out, nil
}

// quarantineLocked moves a broken file out of the way, keeping at most
// maxEntries quarantined files (the oldest are deleted).
func (o *Outbox) quarantineLocked(name string, cause error) {
	qdir := filepath.Join(o.dir, quarantineDir)
	o.log.Error("moving undecodable action result to quarantine", "file", name, "dir", qdir, "err", cause)
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		o.log.Error("create outbox quarantine", "err", err)
		_ = os.Remove(filepath.Join(o.dir, name))
		return
	}
	if err := os.Rename(filepath.Join(o.dir, name), filepath.Join(qdir, name)); err != nil {
		o.log.Error("quarantine outbox file", "file", name, "err", err)
		_ = os.Remove(filepath.Join(o.dir, name))
		return
	}
	des, err := os.ReadDir(qdir)
	if err != nil {
		return
	}
	// ReadDir sorts by name, which is the sequence order.
	for i := 0; i < len(des)-o.maxEntries; i++ {
		_ = os.Remove(filepath.Join(qdir, des[i].Name()))
	}
}

// Remove deletes a delivered result.
func (o *Outbox) Remove(name string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := os.Remove(filepath.Join(o.dir, filepath.Base(name))); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("outbox: %w", err)
	}
	return nil
}

// TakeDropped returns the number of results dropped since the last call and
// resets the counter.
func (o *Outbox) TakeDropped() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := o.dropped
	o.dropped = 0
	return n
}

// restoreDropped adds n back to the drop counter after a report could not
// be sent.
func (o *Outbox) restoreDropped(n uint64) {
	o.mu.Lock()
	o.dropped += n
	o.mu.Unlock()
}

// OutboxStats describes the content of an outbox directory.
type OutboxStats struct {
	Entries     int   `json:"entries"`
	Bytes       int64 `json:"bytes"`
	Quarantined int   `json:"quarantined"`
}

// InspectOutbox counts the stored results and quarantined files of the outbox
// directory dir without creating or changing anything. A missing directory is
// an empty outbox.
func InspectOutbox(dir string) (OutboxStats, error) {
	var st OutboxStats
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	files, err := (&Outbox{dir: dir}).files()
	if err != nil {
		return st, err
	}
	for _, f := range files {
		st.Entries++
		st.Bytes += f.size
	}
	des, err := os.ReadDir(filepath.Join(dir, quarantineDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return st, fmt.Errorf("outbox: %w", err)
	}
	for _, de := range des {
		if !de.IsDir() && !strings.HasPrefix(de.Name(), ".") {
			st.Quarantined++
		}
	}
	return st, nil
}
