// Package journal reads the systemd journal by running journalctl with an
// argument array (never through a shell) and parsing its JSON output.
//
// The grep filter is a plain, case-insensitive substring match done in Go,
// so no user supplied regular expression ever reaches journalctl (no ReDoS).
package journal

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/systemd"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Runner starts a process. Tests replace it with a fake.
type Runner interface {
	// Start runs path with args. The returned reader yields stdout; wait
	// must be called after stdout was consumed (or ctx canceled) and returns
	// the exit error. Canceling ctx kills the process.
	Start(ctx context.Context, path string, args []string) (stdout io.Reader, wait func() error, err error)
}

// ExecRunner runs real processes via os/exec.
type ExecRunner struct{}

// maxStderr bounds the captured stderr used in error messages.
const maxStderr = 4 << 10

// Start implements Runner.
func (ExecRunner) Start(ctx context.Context, path string, args []string) (io.Reader, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- configured absolute journalctl path, arguments built by this package
	// Fixed, minimal environment: no pager, no colors, UTF-8 output.
	cmd.Env = []string{"LC_ALL=C.UTF-8", "SYSTEMD_PAGER=", "SYSTEMD_COLORS=0"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second

	var (
		mu          sync.Mutex
		waitStarted bool
		waitDone    bool
		killed      bool
	)
	// killGroupLocked kills the process group only before cmd.Wait can reap
	// the leader PID, avoiding post-Wait PID-reuse kills.
	killGroupLocked := func() error {
		if cmd.Process == nil || waitDone {
			return os.ErrProcessDone
		}
		if killed {
			return nil
		}
		if waitStarted {
			return cmd.Process.Kill()
		}
		killed = true
		if pid := cmd.Process.Pid; pid > 0 {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				if errors.Is(err, syscall.ESRCH) {
					return os.ErrProcessDone
				}
				return cmd.Process.Kill()
			}
			return nil
		}
		return cmd.Process.Kill()
	}
	cmd.Cancel = func() error {
		mu.Lock()
		defer mu.Unlock()
		return killGroupLocked()
	}

	stderr := &limitedBuffer{max: maxStderr}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = out.Close()
		return nil, nil, err
	}
	var (
		waitOnce sync.Once
		waitErr  error
	)
	wait := func() error {
		waitOnce.Do(func() {
			_ = out.Close()
			mu.Lock()
			if ctx.Err() != nil && !killed {
				_ = killGroupLocked()
			}
			waitStarted = true
			mu.Unlock()
			err := cmd.Wait()
			mu.Lock()
			waitDone = true
			mu.Unlock()
			if err != nil {
				if msg := bytes.TrimSpace(stderr.Bytes()); len(msg) > 0 {
					waitErr = fmt.Errorf("%w: %s", err, sanitize(string(msg), maxStderr))
				} else {
					waitErr = err
				}
			}
		})
		return waitErr
	}
	return out, wait, nil
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// Journal runs journal queries and follows.
type Journal struct {
	cfg    Config
	runner Runner
	now    func() time.Time
}

// New returns a Journal. A nil runner uses ExecRunner.
func New(cfg Config, runner Runner) (*Journal, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Journal{cfg: cfg, runner: runner, now: time.Now}, nil
}

// Config returns the effective configuration.
func (j *Journal) Config() Config { return j.cfg }

var cursorRe = regexp.MustCompile(`^[A-Za-z0-9=;_]+$`)

func validateCommon(unit string, maxPrio *uint32, grep string) error {
	if unit != "" {
		if err := systemd.ValidateUnitName(unit); err != nil {
			return err
		}
	}
	if maxPrio != nil && *maxPrio > 7 {
		return fmt.Errorf("max_priority %d out of range 0..7", *maxPrio)
	}
	if len(grep) > MaxGrepLen {
		return fmt.Errorf("grep longer than %d bytes", MaxGrepLen)
	}
	if !utf8.ValidString(grep) {
		return errors.New("grep is not valid UTF-8")
	}
	for _, r := range grep {
		if unicode.IsControl(r) {
			return errors.New("grep contains control characters")
		}
	}
	return nil
}

// ValidateQuery checks a JournalQuery against the limits of cfg.
func (j *Journal) ValidateQuery(q *agentv1.JournalQuery) error {
	if q == nil {
		return errors.New("missing journal query")
	}
	if err := validateCommon(q.GetUnit(), q.MaxPriority, q.GetGrep()); err != nil {
		return err
	}
	if q.GetLimit() > uint32(j.cfg.MaxLimit) {
		return fmt.Errorf("limit %d exceeds %d", q.GetLimit(), j.cfg.MaxLimit)
	}
	if c := q.GetCursor(); c != "" && (len(c) > MaxCursorLen || !cursorRe.MatchString(c)) {
		return errors.New("invalid cursor")
	}
	if q.Since != nil {
		if err := q.Since.CheckValid(); err != nil {
			return fmt.Errorf("since: %w", err)
		}
	}
	if q.Until != nil {
		if err := q.Until.CheckValid(); err != nil {
			return fmt.Errorf("until: %w", err)
		}
	}
	if q.Since != nil && q.Until != nil && q.Until.AsTime().Before(q.Since.AsTime()) {
		return errors.New("until is before since")
	}
	return nil
}

// ValidateFollow checks a JournalFollow against the limits of cfg.
func (j *Journal) ValidateFollow(f *agentv1.JournalFollow) error {
	if f == nil {
		return errors.New("missing journal follow")
	}
	if err := validateCommon(f.GetUnit(), f.MaxPriority, f.GetGrep()); err != nil {
		return err
	}
	if f.GetBacklog() > uint32(j.cfg.MaxBacklog) {
		return fmt.Errorf("backlog %d exceeds %d", f.GetBacklog(), j.cfg.MaxBacklog)
	}
	return nil
}

func baseArgs() []string {
	return []string{"--output=json", "--all", "--no-pager", "--quiet"}
}

func filterArgs(unit string, maxPrio *uint32) []string {
	var args []string
	if unit != "" {
		args = append(args, "--unit="+unit)
	}
	if maxPrio != nil {
		args = append(args, "--priority="+strconv.FormatUint(uint64(*maxPrio), 10))
	}
	return args
}

// QueryArgs builds the journalctl arguments for q (q must be validated).
// Without cursor the newest entries are read (--lines); with a cursor the
// entries after it are read oldest first and reading stops at the limit.
func (j *Journal) QueryArgs(q *agentv1.JournalQuery) []string {
	args := append(baseArgs(), filterArgs(q.GetUnit(), q.MaxPriority)...)
	if q.Since != nil {
		// "@<unix seconds>" is unambiguous (no time zone or locale parsing).
		args = append(args, "--since=@"+strconv.FormatInt(q.Since.AsTime().Unix(), 10))
	}
	if q.Until != nil {
		t := q.Until.AsTime()
		sec := t.Unix()
		if t.Nanosecond() > 0 {
			sec++ // round up so that the until second is included
		}
		args = append(args, "--until=@"+strconv.FormatInt(sec, 10))
	}
	if q.GetBootCurrent() {
		args = append(args, "--boot")
	}
	if q.GetCursor() != "" {
		args = append(args, "--after-cursor="+q.GetCursor())
	} else {
		n := j.limit(q)
		if q.GetGrep() != "" {
			n = j.cfg.GrepScanLimit
		}
		args = append(args, "--lines="+strconv.Itoa(n))
	}
	return args
}

func (j *Journal) limit(q *agentv1.JournalQuery) int {
	if q.GetLimit() == 0 {
		return j.cfg.DefaultLimit
	}
	return int(q.GetLimit())
}

// lineReader yields JSON lines, skipping lines longer than max.
type lineReader struct {
	r   *bufio.Reader
	max int
}

func newLineReader(r io.Reader) *lineReader { return newLineReaderWithMax(r, maxLineBytes) }

func newLineReaderWithMax(r io.Reader, limit int) *lineReader {
	if limit <= 0 {
		limit = maxLineBytes
	}
	bufSize := 64 << 10
	if limit < bufSize {
		bufSize = limit
	}
	if bufSize < 16 {
		bufSize = 16
	}
	return &lineReader{r: bufio.NewReaderSize(r, bufSize), max: limit}
}

func (l *lineReader) next() ([]byte, error) {
	for {
		var line []byte
		tooLong := false
		for {
			chunk, isPrefix, err := l.r.ReadLine()
			if err != nil {
				return nil, err
			}
			if !tooLong {
				if len(chunk) > l.max-len(line) {
					tooLong, line = true, nil
				} else {
					line = append(line, chunk...)
				}
			}
			if !isPrefix {
				break
			}
		}
		if !tooLong && len(bytes.TrimSpace(line)) > 0 {
			return line, nil
		}
	}
}

func stdoutCloser(stdout io.Reader) func() {
	c, ok := stdout.(io.Closer)
	if !ok {
		return func() {}
	}
	var once sync.Once
	return func() { once.Do(func() { _ = c.Close() }) }
}

// Query runs a bounded journal query.
func (j *Journal) Query(ctx context.Context, q *agentv1.JournalQuery) (*agentv1.JournalEntries, error) {
	if err := j.ValidateQuery(q); err != nil {
		return nil, err
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, j.cfg.queryTimeout())
	defer cancel()
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			if parent.Err() != nil {
				return nil, fmt.Errorf("journal query timed out: %w", err)
			}
			return nil, fmt.Errorf("journal query timed out after %s: %w", j.cfg.queryTimeout(), err)
		}
		return nil, err
	}
	stdout, wait, err := j.runner.Start(ctx, j.cfg.JournalctlPath, j.QueryArgs(q))
	if err != nil {
		return nil, fmt.Errorf("start journalctl: %w", err)
	}
	closeStdout := stdoutCloser(stdout)
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			closeStdout()
		case <-watchStop:
		}
	}()
	var stopOnce sync.Once
	stopWatch := func() {
		stopOnce.Do(func() {
			close(watchStop)
			<-watchDone
		})
	}
	defer stopWatch()

	limit := j.limit(q)
	m := newMatcher(q.GetGrep())
	forward := q.GetCursor() != ""
	res := &agentv1.JournalEntries{}
	lr := newLineReader(stdout)
	scanned := 0
	head := 0
	lastCursor := ""
	stoppedEarly := false
	var readErr error
	for {
		if err := ctx.Err(); err != nil {
			readErr = err
			break
		}
		line, err := lr.next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
		e, err := ParseEntry(line)
		if err != nil {
			continue
		}
		scanned++
		if forward && (len(res.Entries) >= limit || scanned > j.cfg.GrepScanLimit) {
			// More data exists beyond the limit: stop reading.
			res.Truncated = true
			stoppedEarly = true
			break
		}
		lastCursor = e.GetCursor()
		if !m.match(e) {
			continue
		}
		if res.Entries == nil {
			res.Entries = make([]*agentv1.JournalEntry, 0, limit)
		}
		if forward {
			res.Entries = append(res.Entries, e)
		} else if len(res.Entries) < limit {
			res.Entries = append(res.Entries, e)
		} else {
			res.Entries[head] = e
			head = (head + 1) % limit
			res.Truncated = true
		}
	}
	ctxErr := ctx.Err()
	if stoppedEarly || readErr != nil || ctxErr != nil {
		closeStdout()
		if ctxErr == nil {
			cancel() // kill journalctl; its exit error is expected
		}
	}
	stopWatch()
	waitErr := wait()
	if ctxErr == nil && readErr == nil && !stoppedEarly {
		ctxErr = ctx.Err()
	}
	if ctxErr != nil && !stoppedEarly {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			if parent.Err() != nil {
				return nil, fmt.Errorf("journal query timed out: %w", ctxErr)
			}
			return nil, fmt.Errorf("journal query timed out after %s: %w", j.cfg.queryTimeout(), ctxErr)
		}
		return nil, ctxErr
	}
	if !stoppedEarly {
		if readErr != nil {
			return nil, fmt.Errorf("read journalctl output: %w", readErr)
		}
		if waitErr != nil {
			return nil, fmt.Errorf("journalctl: %w", waitErr)
		}
	}
	if !forward && head > 0 {
		ordered := make([]*agentv1.JournalEntry, len(res.Entries))
		n := copy(ordered, res.Entries[head:])
		copy(ordered[n:], res.Entries[:head])
		res.Entries = ordered
	}
	if !forward {
		n := limit
		if q.GetGrep() != "" {
			n = j.cfg.GrepScanLimit
		}
		if scanned >= n {
			res.Truncated = true // older entries exist
		}
	}
	switch {
	case forward && len(res.Entries) > 0:
		res.NextCursor = res.Entries[len(res.Entries)-1].GetCursor()
	case lastCursor != "":
		res.NextCursor = lastCursor
	default:
		res.NextCursor = q.GetCursor()
	}
	return res, nil
}

// FollowArgs builds the journalctl arguments for f (f must be validated).
func (j *Journal) FollowArgs(f *agentv1.JournalFollow) []string {
	args := append(baseArgs(), filterArgs(f.GetUnit(), f.MaxPriority)...)
	return append(args, "--follow", "--lines="+strconv.FormatUint(uint64(f.GetBacklog()), 10))
}

// EmitFunc receives a batch of followed entries. Returning an error stops Follow.
type EmitFunc func(*agentv1.JournalEntries) error

// Follow streams new journal entries to emit until ctx is canceled, emit
// fails or journalctl exits. Entries beyond follow_max_lines_per_second are
// dropped; the number of dropped entries is reported in the next batch
// (JournalEntries.dropped, truncated=true). Batches hold at most
// follow_batch_max_entries entries and are sent at least every
// follow_batch_interval_ms while data is pending. A canceled ctx returns
// ctx.Err().
func (j *Journal) Follow(ctx context.Context, f *agentv1.JournalFollow, emit EmitFunc) error {
	if err := j.ValidateFollow(f); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout, wait, err := j.runner.Start(ctx, j.cfg.JournalctlPath, j.FollowArgs(f))
	if err != nil {
		return fmt.Errorf("start journalctl: %w", err)
	}
	closeStdout := stdoutCloser(stdout)

	entries := make(chan *agentv1.JournalEntry, j.cfg.FollowBatchMaxEntries*2)
	var dropped atomic.Uint64
	var readErr error
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(entries)
		m := newMatcher(f.GetGrep())
		lr := newLineReader(stdout)
		var window time.Time
		count := 0
		for {
			if ctx.Err() != nil {
				return
			}
			line, err := lr.next()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					readErr = err
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
			e, err := ParseEntry(line)
			if err != nil || !m.match(e) {
				continue
			}
			now := j.now()
			if now.Sub(window) >= time.Second {
				window, count = now, 0
			}
			count++
			if count > j.cfg.FollowMaxLinesPerSecond {
				dropped.Add(1)
				continue
			}
			select {
			case entries <- e:
			case <-ctx.Done():
				return
			}
		}
	}()

	ticker := time.NewTicker(j.cfg.batchInterval())
	defer ticker.Stop()
	var batch []*agentv1.JournalEntry
	flush := func() error {
		d := dropped.Swap(0)
		if len(batch) == 0 && d == 0 {
			return nil
		}
		out := &agentv1.JournalEntries{Entries: batch, Dropped: d, Truncated: d > 0}
		if len(batch) > 0 {
			out.NextCursor = batch[len(batch)-1].GetCursor()
		}
		batch = nil
		return emit(out)
	}
	finish := func(err error) error {
		cancel()
		closeStdout()
		for range entries {
		}
		<-readerDone
		waitErr := wait()
		if err != nil {
			return err
		}
		return waitErr
	}
	for {
		if err := ctx.Err(); err != nil {
			return finish(err)
		}
		select {
		case e, ok := <-entries:
			if !ok {
				<-readerDone
				if ctx.Err() != nil {
					closeStdout()
					_ = wait()
					return ctx.Err()
				}
				if err := flush(); err != nil {
					return finish(err)
				}
				if err := ctx.Err(); err != nil {
					return finish(err)
				}
				if readErr != nil {
					return finish(fmt.Errorf("read journalctl output: %w", readErr))
				}
				if err := wait(); err != nil {
					return fmt.Errorf("journalctl exited: %w", err)
				}
				return errors.New("journalctl exited")
			}
			batch = append(batch, e)
			if len(batch) >= j.cfg.FollowBatchMaxEntries {
				if err := ctx.Err(); err != nil {
					return finish(err)
				}
				if err := flush(); err != nil {
					return finish(err)
				}
			}
		case <-ticker.C:
			if err := ctx.Err(); err != nil {
				return finish(err)
			}
			if err := flush(); err != nil {
				return finish(err)
			}
		case <-ctx.Done():
			return finish(ctx.Err())
		}
	}
}
