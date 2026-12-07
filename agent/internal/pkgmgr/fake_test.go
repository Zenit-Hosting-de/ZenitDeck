package pkgmgr

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner returns canned results keyed by "prog arg1 arg2 ...". Several
// results for the same key are returned in order; the last one repeats.
type fakeRunner struct {
	mu        sync.Mutex
	responses map[string][]fakeResp
	calls     []fakeCall
}

type fakeResp struct {
	res   Result
	err   error
	lines []string // streamed through OnLine
}

type fakeCall struct {
	Key     string
	Env     []string
	Isolate bool
}

func newFakeRunner() *fakeRunner { return &fakeRunner{responses: map[string][]fakeResp{}} }

func (f *fakeRunner) on(key string, r ...fakeResp) *fakeRunner {
	f.responses[key] = append(f.responses[key], r...)
	return f
}

func out(stdout string, exit int) fakeResp {
	return fakeResp{res: Result{Stdout: stdout, ExitCode: exit}}
}

func (f *fakeRunner) Run(ctx context.Context, c Command) (Result, error) {
	key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{Key: key, Env: c.Env, Isolate: c.Isolate})
	rs, ok := f.responses[key]
	var r fakeResp
	if ok && len(rs) > 0 {
		r = rs[0]
		if len(rs) > 1 {
			f.responses[key] = rs[1:]
		}
	} else {
		r = fakeResp{res: Result{ExitCode: 127, Stderr: "fake: no response for " + key}}
	}
	f.mu.Unlock()
	for _, l := range r.lines {
		if c.OnLine != nil {
			c.OnLine(l)
		}
	}
	if err := ctx.Err(); err != nil {
		return r.res, err
	}
	return r.res, r.err
}

func (f *fakeRunner) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var k []string
	for _, c := range f.calls {
		k = append(k, c.Key)
	}
	return k
}

func (f *fakeRunner) called(key string) bool {
	for _, k := range f.keys() {
		if k == key {
			return true
		}
	}
	return false
}

// testSystem creates a temporary root with fake executables for progs.
func testSystem(t *testing.T, r Runner, progs ...string) *System {
	t.Helper()
	root := t.TempDir()
	for _, p := range progs {
		writeFile(t, root, "/usr/bin/"+p, "#!/bin/false\n", 0o755)
	}
	return &System{Root: root, Runner: r, Now: func() time.Time { return time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) }}
}

func writeFile(t *testing.T, root, p, content string, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
