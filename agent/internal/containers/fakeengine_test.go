package containers

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeEngine is an httptest server on a unix socket emulating the parts of
// the Docker Engine API the agent uses.
type fakeEngine struct {
	t      *testing.T
	socket string
	srv    *httptest.Server

	mu       sync.Mutex
	requests []string // "METHOD path?query"
	routes   map[string]http.HandlerFunc
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	dir, err := os.MkdirTemp("", "zdce")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "e.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeEngine{t: t, socket: sock, routes: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.Listener = ln
	f.srv.Start()
	t.Cleanup(f.srv.Close)
	return f
}

// handle registers a handler for "METHOD /path" (exact path match).
func (f *fakeEngine) handle(pattern string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[pattern] = h
}

func (f *fakeEngine) json(pattern string, status int, v any) {
	f.handle(pattern, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	})
}

func (f *fakeEngine) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	q := ""
	if r.URL.RawQuery != "" {
		q = "?" + r.URL.RawQuery
	}
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+q)
	h := f.routes[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if h == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no such route ` + r.URL.Path + `"}`))
		return
	}
	h(w, r)
}

func (f *fakeEngine) seen(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			out = append(out, r)
		}
	}
	return out
}

// muxFrame builds one multiplexed stdout/stderr frame.
func muxFrame(stream byte, p string) []byte {
	b := make([]byte, 8+len(p))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(p)))
	copy(b[8:], p)
	return b
}

// fakeRunner records compose invocations.
type fakeRunner struct {
	mu    sync.Mutex
	calls []fakeCall
	out   string
	err   error
}

type fakeCall struct {
	argv, env []string
	dir       string
}

func (r *fakeRunner) Run(_ context.Context, argv, env []string, dir string, _ int) (RunResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fakeCall{argv: argv, env: env, dir: dir})
	return RunResult{Output: r.out}, r.err
}

func newTestService(t *testing.T, f *fakeEngine, r Runner, mod func(*Config)) *Service {
	t.Helper()
	cfg := Config{SocketPath: f.socket, ComposeDir: filepath.Join(t.TempDir(), "compose"), Runtime: RuntimeDocker}
	if mod != nil {
		mod(&cfg)
	}
	if r == nil {
		r = &fakeRunner{}
	}
	s, err := New(cfg, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func jsonDecode(r io.Reader, v any) error { return json.NewDecoder(r).Decode(v) }
