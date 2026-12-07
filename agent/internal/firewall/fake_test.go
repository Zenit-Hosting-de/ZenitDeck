package firewall

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

// fakeRunner answers commands by "name arg1 arg2 ..." (name = base name of
// the program). Unknown commands fail the test unless a prefix handler
// matches.
type fakeRunner struct {
	mu       sync.Mutex
	t        *testing.T
	resp     map[string][]pkgmgr.Result
	fn       func(key string, c pkgmgr.Command) (pkgmgr.Result, bool)
	calls    []string
	isolated []bool
}

func newFakeRunner(t *testing.T) *fakeRunner {
	return &fakeRunner{t: t, resp: map[string][]pkgmgr.Result{}}
}

func (f *fakeRunner) on(key string, res ...pkgmgr.Result) *fakeRunner {
	f.resp[key] = append(f.resp[key], res...)
	return f
}

func ok(out string) pkgmgr.Result { return pkgmgr.Result{Stdout: out} }

func exit(code int, stderr string) pkgmgr.Result {
	return pkgmgr.Result{ExitCode: code, Stderr: stderr}
}

func (f *fakeRunner) Run(_ context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
	f.calls = append(f.calls, key)
	f.isolated = append(f.isolated, c.Isolate)
	if f.fn != nil {
		if res, ok := f.fn(key, c); ok {
			return res, nil
		}
	}
	rs, found := f.resp[key]
	if !found || len(rs) == 0 {
		f.t.Errorf("unexpected command %q", key)
		return pkgmgr.Result{ExitCode: 127}, nil
	}
	res := rs[0]
	if len(rs) > 1 {
		f.resp[key] = rs[1:]
	}
	return res, nil
}

func (f *fakeRunner) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// testHost creates a root directory with the given programs (empty
// executables in /usr/sbin) and returns a host using r.
func testHost(t *testing.T, r pkgmgr.Runner, progs ...string) host {
	t.Helper()
	root := t.TempDir()
	for _, p := range progs {
		writeFile(t, root, "/usr/sbin/"+p, "", 0o755)
	}
	cfg := DefaultConfig()
	return newHost(&pkgmgr.System{Root: root, Runner: r}, cfg, filepath.Join(root, "var/lib/zenitdeck/firewall"))
}

func writeFile(t *testing.T, root, p, data string, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fakeClock fires timers when Advance passes their deadline.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// Advance moves the clock and runs due timers (outside the clock lock, in
// deadline order).
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *fakeTimer
		for _, t := range c.timers {
			if !t.stopped && !t.fired && !t.at.After(now) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next != nil {
			next.fired = true
		}
		c.mu.Unlock()
		if next == nil {
			return
		}
		next.f()
	}
}

func (c *fakeClock) active() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped && !t.fired {
			n++
		}
	}
	return n
}

var _ = fmt.Sprintf
