package clustertools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeRunner returns scripted results keyed by "<base name> <args...>" and
// records every command.
type fakeRunner struct {
	mu    sync.Mutex
	calls []Cmd
	resp  map[string]RunResult
}

func newFake(resp map[string]RunResult) *fakeRunner { return &fakeRunner{resp: resp} }

func key(c Cmd) string { return strings.Join(append([]string{filepath.Base(c.Path)}, c.Args...), " ") }

func (f *fakeRunner) Run(_ context.Context, c Cmd, _ int) (RunResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
	if r, ok := f.resp[key(c)]; ok {
		return r, nil
	}
	return RunResult{ExitCode: 127, Stderr: []byte("fake: unexpected command " + key(c))}, nil
}

func (f *fakeRunner) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, key(c))
	}
	return out
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ok(stdout string) RunResult { return RunResult{Stdout: []byte(stdout)} }

func newTestService(t *testing.T, cfg Config, r Runner, opts ...Option) *Service {
	t.Helper()
	s, err := New(cfg, r, nil, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}
