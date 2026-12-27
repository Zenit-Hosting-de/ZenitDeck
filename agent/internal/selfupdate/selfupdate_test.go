package selfupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/release"
)

type fakeSystem struct {
	mu    sync.Mutex
	calls [][]string
	fail  map[string]error
}

func (f *fakeSystem) run(ctx context.Context, name string, args ...string) (string, error) {
	if filepath.IsAbs(name) {
		// The staged binary: a shell script in the test.
		return ExecRun(ctx, name, args...)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{name}, args...))
	if len(args) > 0 {
		if err := f.fail[name+" "+args[0]]; err != nil {
			return "", err
		}
	}
	if err := f.fail[name]; err != nil {
		return "", err
	}
	return "", nil
}

func (f *fakeSystem) called(name string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if c[0] == name {
			out = append(out, c)
		}
	}
	return out
}

type env struct {
	t        *testing.T
	dir      string
	stateDir string
	bin      string
	priv     ed25519.PrivateKey
	pub      ed25519.PublicKey
	files    map[string][]byte
	srv      *httptest.Server
	sys      *fakeSystem
	restarts atomic.Int32
}

func script(version string) []byte {
	return []byte("#!/bin/sh\necho \"zenitdeck-agent " + version + " (commit test, built now)\"\n")
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	e := &env{t: t, dir: dir, stateDir: filepath.Join(dir, "state"), bin: filepath.Join(dir, "bin", "zenitdeck-agent"),
		priv: priv, pub: pub, files: map[string][]byte{}, sys: &fakeSystem{fail: map[string]error{}}}
	saved := unitDir
	unitDir = filepath.Join(dir, "units")
	t.Cleanup(func() { unitDir = saved })
	for _, d := range []string{e.stateDir, filepath.Dir(e.bin), unitDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(e.bin, script("v1.0.0"), 0o755); err != nil { // #nosec G306 -- test binary
		t.Fatal(err)
	}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := e.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// publish serves a release with content data signed by key (nil: e.priv).
func (e *env) publish(version string, data []byte, key ed25519.PrivateKey) {
	if key == nil {
		key = e.priv
	}
	p := "/releases/agent/" + version + "/" + BinaryName("amd64")
	e.files[p] = data
	e.files[p+".sig"] = ed25519.Sign(key, data)
}

func (e *env) updater(current string, mut func(*Options)) *Updater {
	e.t.Helper()
	cfg := DefaultConfig()
	cfg.BinaryPath = e.bin
	o := Options{
		Config: cfg, StateDir: e.stateDir, CurrentVersion: current, PanelURL: e.srv.URL + "/", HTTPClient: e.srv.Client(),
		PublicKey: e.pub, Arch: "amd64", Run: e.sys.run, UnderSystemd: func() bool { return true },
		Restart: func() { e.restarts.Add(1) }, AllowHTTP: true,
	}
	if mut != nil {
		mut(&o)
	}
	u, err := New(o)
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *env) content(path string) string {
	e.t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- test file
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *env) noLeftovers() {
	e.t.Helper()
	ents, err := os.ReadDir(filepath.Dir(e.bin))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, ent := range ents {
		if strings.Contains(ent.Name(), ".new-") {
			e.t.Errorf("staged file left behind: %s", ent.Name())
		}
	}
}

func TestUpdateSuccess(t *testing.T) {
	e := newEnv(t)
	e.publish("v1.1.0", script("v1.1.0"), nil)
	u := e.updater("v1.0.0", nil)
	var steps []string
	res, err := u.Update(context.Background(), Request{Version: "v1.1.0", ConfirmTimeout: 10 * time.Second},
		func(m string, _ uint32) { steps = append(steps, m) })
	if err != nil {
		t.Fatal(err)
	}
	if !res.RestartScheduled || res.PreviousVersion != "v1.0.0" || res.Version != "v1.1.0" || len(res.SHA256) != 64 {
		t.Fatalf("result = %+v", res)
	}
	if res.ConfirmTimeout != time.Minute {
		t.Errorf("confirm timeout = %s, want clamped to 1m", res.ConfirmTimeout)
	}
	if e.restarts.Load() != 1 {
		t.Errorf("restart requested %d times", e.restarts.Load())
	}
	if got := e.content(e.bin); got != string(script("v1.1.0")) {
		t.Errorf("binary not replaced: %q", got)
	}
	if got := e.content(e.bin + BackupSuffix); got != string(script("v1.0.0")) {
		t.Errorf("backup = %q", got)
	}
	st, err := ReadState(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != "v1.1.0" || st.PreviousVersion != "v1.0.0" || st.Binary != e.bin || st.Unit != DefaultUnit {
		t.Errorf("state = %+v", st)
	}
	// Persistent rollback units (survive a reboot), no transient timer.
	if runs := e.sys.called("systemd-run"); len(runs) != 0 {
		t.Errorf("systemd-run calls = %v", runs)
	}
	timer, service := rollbackUnitPaths(st.ID)
	wantTimer, wantService := RollbackUnits(st, e.stateDir, time.Minute)
	if got := e.content(timer); got != wantTimer || !strings.Contains(got, "OnActiveSec=60s\n") ||
		!strings.Contains(got, "WantedBy=timers.target") {
		t.Errorf("timer unit = %q", got)
	}
	wantExec := fmt.Sprintf("ExecStart=%q %q \"--state-dir\" %q \"--id\" %q\n", e.bin+BackupSuffix, RollbackCommand, e.stateDir, st.ID)
	if got := e.content(service); got != wantService || !strings.Contains(got, wantExec) {
		t.Errorf("service unit = %q, want %q", got, wantExec)
	}
	name := RollbackUnitPrefix + st.ID + ".timer"
	if got, want := e.sys.called("systemctl"), [][]string{
		{"systemctl", "daemon-reload"}, {"systemctl", "enable", name}, {"systemctl", "restart", name},
	}; !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("systemctl calls = %v, want %v", got, want)
	}
	if len(steps) == 0 {
		t.Error("no progress reported")
	}
	e.noLeftovers()

	// A second update is refused until the first is confirmed.
	e.publish("v1.2.0", script("v1.2.0"), nil)
	if _, err := e.updater("v1.1.0", nil).Update(context.Background(), Request{Version: "v1.2.0"}, nil); !errors.Is(err, ErrPending) {
		t.Errorf("err = %v, want ErrPending", err)
	}
}

func TestUpdateRejects(t *testing.T) {
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	cases := []struct {
		name    string
		setup   func(e *env)
		mut     func(*Options)
		req     Request
		current string
		want    string
	}{
		{name: "bad signature", setup: func(e *env) { e.publish("v1.1.0", script("v1.1.0"), otherKey) },
			req: Request{Version: "v1.1.0"}, want: "signature"},
		{name: "tampered binary", setup: func(e *env) {
			e.publish("v1.1.0", script("v1.1.0"), nil)
			e.files["/releases/agent/v1.1.0/"+BinaryName("amd64")] = script("v6.6.6")
		}, req: Request{Version: "v1.1.0"}, want: "signature"},
		{name: "version mismatch", setup: func(e *env) { e.publish("v1.1.0", script("v1.0.5"), nil) },
			req: Request{Version: "v1.1.0"}, want: `reports version "v1.0.5"`},
		{name: "missing release", setup: func(*env) {}, req: Request{Version: "v1.1.0"}, want: "HTTP 404"},
		{name: "invalid version", setup: func(*env) {}, req: Request{Version: "../x"}, want: "invalid version"},
		{name: "latest", setup: func(*env) {}, req: Request{Version: "latest"}, want: "invalid version"},
		{name: "downgrade", setup: func(e *env) { e.publish("v0.9.0", script("v0.9.0"), nil) },
			req: Request{Version: "v0.9.0"}, want: "allow_downgrade not set"},
		{name: "downgrade without local permission", setup: func(e *env) { e.publish("v0.9.0", script("v0.9.0"), nil) },
			req: Request{Version: "v0.9.0", AllowDowngrade: true}, want: "self_update.allow_downgrade is off"},
		{name: "not under systemd", setup: func(e *env) { e.publish("v1.1.0", script("v1.1.0"), nil) },
			mut: func(o *Options) { o.UnderSystemd = func() bool { return false } }, req: Request{Version: "v1.1.0"}, want: "systemd"},
		{name: "too large", setup: func(e *env) { e.publish("v1.1.0", make([]byte, 2<<20), nil) },
			mut: func(o *Options) { o.Config.MaxBinaryBytes = 1 << 20 }, req: Request{Version: "v1.1.0"}, want: "limit"},
		{name: "http refused", setup: func(e *env) { e.publish("v1.1.0", script("v1.1.0"), nil) },
			mut: func(o *Options) { o.AllowHTTP = false }, req: Request{Version: "v1.1.0"}, want: "https"},
		{name: "timer fails", setup: func(e *env) {
			e.publish("v1.1.0", script("v1.1.0"), nil)
			e.sys.fail["systemctl enable"] = errors.New("no systemd")
			e.sys.fail["systemd-run"] = errors.New("no systemd")
		}, req: Request{Version: "v1.1.0"}, want: "arm rollback timer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			tc.setup(e)
			cur := tc.current
			if cur == "" {
				cur = "v1.0.0"
			}
			_, err := e.updater(cur, tc.mut).Update(context.Background(), tc.req, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := e.content(e.bin); got != string(script("v1.0.0")) {
				t.Errorf("binary changed: %q", got)
			}
			if _, err := ReadState(e.stateDir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("state left behind: %v", err)
			}
			if e.restarts.Load() != 0 {
				t.Error("restart requested")
			}
			if units, _ := filepath.Glob(filepath.Join(unitDir, "*")); len(units) != 0 {
				t.Errorf("rollback units left behind: %v", units)
			}
			e.noLeftovers()
		})
	}
}

// Without a writable unit directory the rollback timer is transient.
func TestUpdateFallsBackToTransientTimer(t *testing.T) {
	e := newEnv(t)
	unitDir = filepath.Join(e.bin, "not-a-directory")
	st := installUpdate(t, e)
	runs := e.sys.called("systemd-run")
	if len(runs) != 1 || !slices.Equal(runs[0][1:], RollbackArgs(st, e.stateDir, 5*time.Minute)) {
		t.Fatalf("systemd-run calls = %v", runs)
	}
	if !slices.Contains(runs[0], "--on-active=300s") || !slices.Contains(runs[0], e.bin+BackupSuffix) {
		t.Errorf("rollback timer = %v", runs[0])
	}
}

func TestRollbackUnitsQuoting(t *testing.T) {
	st := State{ID: "0123456789abcdef", Backup: `/opt/zen deck/50%$HOME"\agent.bak`}
	_, service := RollbackUnits(st, "/var/lib/zenitdeck", 1500*time.Millisecond)
	want := `ExecStart="/opt/zen deck/50%%$$HOME\"\\agent.bak" "self-update-rollback" "--state-dir" "/var/lib/zenitdeck" "--id" "0123456789abcdef"` + "\n"
	if !strings.Contains(service, want) {
		t.Errorf("service = %q, want line %q", service, want)
	}
	timer, _ := RollbackUnits(st, "/x", 1500*time.Millisecond)
	if !strings.Contains(timer, "OnActiveSec=2s\n") {
		t.Errorf("timer = %q", timer)
	}
	if err := validUnitInput(State{ID: st.ID, Backup: "/a\nb"}, "/x"); err == nil {
		t.Error("newline in path accepted")
	}
}

func TestStartupRemovesStaleUnits(t *testing.T) {
	e := newEnv(t)
	stale := State{ID: "00000000000000aa", Backup: e.bin + BackupSuffix}
	if err := armPersistent(context.Background(), e.sys.run, stale, e.stateDir, time.Minute); err != nil {
		t.Fatal(err)
	}
	st := installUpdate(t, e)
	Startup(context.Background(), e.stateDir, "v1.1.0", e.sys.run, slogDiscard())
	if _, err := os.Stat(filepath.Join(unitDir, RollbackUnitPrefix+stale.ID+".timer")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale timer kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, RollbackUnitPrefix+st.ID+".timer")); err != nil {
		t.Errorf("timer of the pending update removed: %v", err)
	}
}

func TestUpdateDowngradeAllowed(t *testing.T) {
	e := newEnv(t)
	e.publish("v0.9.0", script("v0.9.0"), nil)
	u := e.updater("v1.0.0", func(o *Options) { o.Config.AllowDowngrade = true })
	res, err := u.Update(context.Background(), Request{Version: "v0.9.0", AllowDowngrade: true}, nil)
	if err != nil || !res.RestartScheduled {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestUpdateSameVersionIsNoop(t *testing.T) {
	e := newEnv(t)
	res, err := e.updater("v1.0.0", nil).Update(context.Background(), Request{Version: "v1.0.0"}, nil)
	if err != nil || res.RestartScheduled {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if len(e.sys.calls) != 0 || e.restarts.Load() != 0 {
		t.Error("no-op update had side effects")
	}
}

func installUpdate(t *testing.T, e *env) State {
	t.Helper()
	e.publish("v1.1.0", script("v1.1.0"), nil)
	if _, err := e.updater("v1.0.0", nil).Update(context.Background(), Request{Version: "v1.1.0"}, nil); err != nil {
		t.Fatal(err)
	}
	st, err := ReadState(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

type sentEvent struct {
	kind, msg string
	attrs     map[string]string
}

func TestRollback(t *testing.T) {
	e := newEnv(t)
	st := installUpdate(t, e)
	ok, err := Rollback(context.Background(), e.stateDir, "0123456789abcdef", e.sys.run, nil, slogDiscard())
	if ok || err != nil {
		t.Fatalf("rollback of another id = %v, %v", ok, err)
	}
	ok, err = Rollback(context.Background(), e.stateDir, st.ID, e.sys.run, nil, slogDiscard())
	if !ok || err != nil {
		t.Fatalf("rollback = %v, %v", ok, err)
	}
	if got := e.content(e.bin); got != string(script("v1.0.0")) {
		t.Errorf("binary not restored: %q", got)
	}
	// The rollback removes its own units, then restarts the agent.
	name := RollbackUnitPrefix + st.ID + ".timer"
	calls := e.sys.called("systemctl")[3:] // [3:]: arming
	if want := [][]string{{"systemctl", "stop", name}, {"systemctl", "disable", name}, {"systemctl", "daemon-reload"},
		{"systemctl", "restart", "--no-block", DefaultUnit}}; !slices.EqualFunc(calls, want, slices.Equal) {
		t.Errorf("systemctl calls = %v, want %v", calls, want)
	}
	if units, _ := filepath.Glob(filepath.Join(unitDir, "*")); len(units) != 0 {
		t.Errorf("rollback units left behind: %v", units)
	}
	// Repeated timer runs are no-ops.
	if ok, err := Rollback(context.Background(), e.stateDir, st.ID, e.sys.run, nil, slogDiscard()); ok || err != nil {
		t.Errorf("second rollback = %v, %v", ok, err)
	}
	// The restored (old) agent reports the rollback after it connected.
	c := Startup(context.Background(), e.stateDir, "v1.0.0", e.sys.run, slogDiscard())
	if c.Pending() {
		t.Error("pending after rollback")
	}
	var sent []sentEvent
	send := func(k, m string, a map[string]string) bool { sent = append(sent, sentEvent{k, m, a}); return true }
	c.Connected(context.Background(), send)
	if len(sent) != 1 || sent[0].kind != EventRolledBack || sent[0].attrs["version"] != "v1.1.0" {
		t.Fatalf("events = %+v", sent)
	}
	c.Connected(context.Background(), send)
	if len(sent) != 1 {
		t.Errorf("outcome reported twice: %+v", sent)
	}
}

func TestConfirm(t *testing.T) {
	e := newEnv(t)
	st := installUpdate(t, e)
	c := Startup(context.Background(), e.stateDir, "v1.1.0", e.sys.run, slogDiscard())
	if !c.Pending() {
		t.Fatal("update not pending")
	}
	var sent []sentEvent
	// A failed send keeps the outcome for the next connection.
	c.Connected(context.Background(), func(k, m string, a map[string]string) bool { return false })
	c.Connected(context.Background(), func(k, m string, a map[string]string) bool {
		sent = append(sent, sentEvent{k, m, a})
		return true
	})
	if len(sent) != 1 || sent[0].kind != EventConfirmed || sent[0].attrs["previous_version"] != "v1.0.0" {
		t.Fatalf("events = %+v", sent)
	}
	if _, err := ReadState(e.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state not removed: %v", err)
	}
	name := RollbackUnitPrefix + st.ID + ".timer"
	stops := slices.DeleteFunc(e.sys.called("systemctl")[3:], func(c []string) bool { return c[1] == "is-active" })
	if want := [][]string{{"systemctl", "stop", name}, {"systemctl", "disable", name}, {"systemctl", "daemon-reload"}}; !slices.EqualFunc(stops, want, slices.Equal) {
		t.Errorf("systemctl calls = %v, want %v", stops, want)
	}
	if units, _ := filepath.Glob(filepath.Join(unitDir, "*")); len(units) != 0 {
		t.Errorf("rollback units left behind: %v", units)
	}
	// The timer firing late changes nothing.
	if ok, err := Rollback(context.Background(), e.stateDir, st.ID, e.sys.run, nil, slogDiscard()); ok || err != nil {
		t.Errorf("rollback after confirmation = %v, %v", ok, err)
	}
	if got := e.content(e.bin); got != string(script("v1.1.0")) {
		t.Errorf("binary = %q", got)
	}
}

func TestStartupRearmsMissingTimer(t *testing.T) {
	e := newEnv(t)
	st := installUpdate(t, e)
	name := RollbackUnitPrefix + st.ID + ".timer"
	restarts := func() int {
		n := 0
		for _, c := range e.sys.called("systemctl") {
			if slices.Equal(c, []string{"systemctl", "restart", name}) {
				n++
			}
		}
		return n
	}
	armed := restarts()
	// The timer is active: nothing to do.
	Startup(context.Background(), e.stateDir, "v1.1.0", e.sys.run, slogDiscard())
	if n := restarts(); n != armed {
		t.Fatalf("re-armed although the timer is active (%d starts)", n)
	}
	// The timer is not active (e.g. a transient timer of an older agent
	// after a reboot): re-armed as persistent units.
	e.sys.mu.Lock()
	e.sys.fail["systemctl is-active"] = errors.New("inactive")
	e.sys.mu.Unlock()
	c := Startup(context.Background(), e.stateDir, "v1.1.0", e.sys.run, slogDiscard())
	if !c.Pending() {
		t.Fatal("update not pending")
	}
	if n := restarts(); n != armed+1 {
		t.Fatalf("timer started %d times, want %d", n, armed+1)
	}
	// The original deadline (5 min after the update) is kept.
	timer, _ := rollbackUnitPaths(st.ID)
	got := e.content(timer)
	w1, _ := RollbackUnits(st, e.stateDir, time.Until(st.Deadline))
	w2, _ := RollbackUnits(st, e.stateDir, time.Until(st.Deadline)+time.Second)
	if got != w1 && got != w2 {
		t.Errorf("re-armed with %q", got)
	}
}

func TestConfirmLosesAgainstRollback(t *testing.T) {
	e := newEnv(t)
	st := installUpdate(t, e)
	c := Startup(context.Background(), e.stateDir, "v1.1.0", e.sys.run, slogDiscard())
	if ok, err := Rollback(context.Background(), e.stateDir, st.ID, e.sys.run, nil, slogDiscard()); !ok || err != nil {
		t.Fatalf("rollback = %v, %v", ok, err)
	}
	var sent []sentEvent
	c.Connected(context.Background(), func(k, m string, a map[string]string) bool {
		sent = append(sent, sentEvent{k, m, a})
		return true
	})
	if len(sent) != 0 {
		t.Errorf("confirmed after the rollback claimed the update: %+v", sent)
	}
}

func TestStartupWithOtherVersionFails(t *testing.T) {
	e := newEnv(t)
	installUpdate(t, e)
	c := Startup(context.Background(), e.stateDir, "v1.0.0", e.sys.run, slogDiscard())
	if c.Pending() {
		t.Fatal("pending although another version runs")
	}
	if _, err := ReadState(e.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state not cleared: %v", err)
	}
	var kinds []string
	c.Connected(context.Background(), func(k, _ string, _ map[string]string) bool { kinds = append(kinds, k); return true })
	if !slices.Equal(kinds, []string{EventFailed}) {
		t.Errorf("events = %v", kinds)
	}
}

func TestParseVersionOutput(t *testing.T) {
	for in, want := range map[string]string{
		"zenitdeck-agent v1.2.3 (commit abc, built x, go1.26 linux/amd64)\n": "v1.2.3",
		"zenitdeck-agent dev (commit unknown)":                               "dev",
		"something else v1.2.3":                                              "",
		"":                                                                   "",
	} {
		if got := ParseVersionOutput(in); got != want {
			t.Errorf("ParseVersionOutput(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		cmp  int
		ok   bool
	}{
		{"v1.2.3", "v1.2.3", 0, true},
		{"v1.2.3", "1.2.4", -1, true},
		{"v1.10.0", "v1.9.9", 1, true},
		{"v2.0.0", "v10.0.0", -1, true},
		{"v1.2.3-rc.1", "v1.2.3", -1, true},
		{"v1.2.3-rc.2", "v1.2.3-rc.10", -1, true},
		{"v1.2.3-alpha", "v1.2.3-beta", -1, true},
		{"v1.2.3-rc.1", "v1.2.3-rc.1.1", -1, true},
		{"v1.2.3+build", "v1.2.3", 0, true},
		{"dev", "v1.0.0", 0, false},
		{"v1.2", "v1.0.0", 0, false},
	}
	for _, c := range cases {
		cmp, ok := CompareVersions(c.a, c.b)
		if cmp != c.cmp || ok != c.ok {
			t.Errorf("CompareVersions(%q, %q) = %d, %v; want %d, %v", c.a, c.b, cmp, ok, c.cmp, c.ok)
		}
	}
	for _, c := range []struct {
		cur, target string
		want        bool
	}{
		{"v1.2.0", "v1.1.9", true},
		{"v1.0.0", "v1.0.1", false},
		{"v1.0.0", "v1.0.0", false},
		{"dev", "v1.0.0", false},
		{"dev", "nightly", false},
		// From a release, a target without an order needs allow_downgrade.
		{"v1.0.0", "nightly", true},
		{"v1.0.0", "v1.1", true},
	} {
		if got := IsDowngrade(c.cur, c.target); got != c.want {
			t.Errorf("IsDowngrade(%q, %q) = %v, want %v", c.cur, c.target, got, c.want)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Config{}).WithDefaults().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []Config{
		{BinaryPath: "relative/agent"},
		{Unit: "zenitdeck-agent"},
		{Unit: "a b.service"},
		{ConfirmTimeoutSeconds: 10},
		{DownloadTimeoutSeconds: 5},
		{MaxBinaryBytes: 10},
	}
	for _, c := range bad {
		if err := c.WithDefaults().Validate(); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func slogDiscard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// An update interrupted while arming (agent shutting down) leaves no unit
// that would start again at boot and does not fall back to systemd-run.
func TestArmInterruptedCleansUp(t *testing.T) {
	e := newEnv(t)
	st := State{ID: "00000000000000bb", Backup: e.bin + BackupSuffix}
	ctx, cancel := context.WithCancel(context.Background())
	e.sys.fail["systemctl restart"] = errors.New("signal: terminated")
	cancel()
	if err := os.MkdirAll(filepath.Dir(rollbackWantsLink(st.ID)), 0o755); err != nil {
		t.Fatal(err)
	}
	timer, _ := rollbackUnitPaths(st.ID)
	if err := os.Symlink(timer, rollbackWantsLink(st.ID)); err != nil { // as "systemctl enable" did
		t.Fatal(err)
	}
	if err := armRollbackTimer(ctx, e.sys.run, st, e.stateDir, time.Minute, slogDiscard()); err == nil {
		t.Fatal("no error")
	}
	if runs := e.sys.called("systemd-run"); len(runs) != 0 {
		t.Errorf("fell back to systemd-run: %v", runs)
	}
	for _, p := range []string{timer, rollbackWantsLink(st.ID)} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind: %v", p, err)
		}
	}
}

// A dangling enable symlink (unit file already gone) is removed at startup.
func TestStartupRemovesDanglingWantsLink(t *testing.T) {
	e := newEnv(t)
	link := rollbackWantsLink("00000000000000cc")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(unitDir, "gone.timer"), link); err != nil {
		t.Fatal(err)
	}
	Startup(context.Background(), e.stateDir, "v1.0.0", e.sys.run, slogDiscard())
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dangling link kept: %v", err)
	}
}

func TestReadStateRejectsInvalidUnit(t *testing.T) {
	badUnits := []string{
		"",
		"zenitdeck-agent",
		"../evil.service",
		"..service",
		"foo..bar.service",
		"-bad.service",
		"zenitdeck\n.service",
		"zenitdeck\x00.service",
		"zenitdeck;id.service",
		"zenitdeck.timer",
	}
	for _, unit := range badUnits {
		t.Run(fmt.Sprintf("%q", unit), func(t *testing.T) {
			dir := t.TempDir()
			st := State{
				ID:     "0123456789abcdef",
				Binary: "/usr/local/bin/zenitdeck-agent",
				Backup: "/usr/local/bin/zenitdeck-agent.bak",
				Unit:   unit,
			}
			if err := WriteState(dir, st); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadState(dir); err == nil {
				t.Fatalf("ReadState accepted invalid unit %q", unit)
			}
		})
	}
}

func TestConfirmerConnectedRace(t *testing.T) {
	e := newEnv(t)
	installUpdate(t, e)
	c := Startup(context.Background(), e.stateDir, "v1.1.0", e.sys.run, slogDiscard())
	var sent atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.Connected(context.Background(), func(string, string, map[string]string) bool {
				sent.Add(1)
				return true
			})
		}()
		go func() {
			defer wg.Done()
			_ = c.Pending()
		}()
	}
	wg.Wait()
	if got := sent.Load(); got != 1 {
		t.Fatalf("confirmation event sent %d times, want 1", got)
	}
	if c.Pending() {
		t.Fatal("still pending after confirmation")
	}
}

func TestExecRunBoundsOutput(t *testing.T) {
	out, err := ExecRun(context.Background(), "/bin/sh", "-c", "i=0; while [ $i -lt 2048 ]; do printf '%0512d' 1; i=$((i+1)); done; i=0; while [ $i -lt 100 ]; do printf 'err-chunk' >&2; i=$((i+1)); done")
	if err != nil {
		t.Fatalf("ExecRun failed: %v", err)
	}
	if len(out) != maxExecOutputBytes {
		t.Fatalf("ExecRun output length = %d, want %d", len(out), maxExecOutputBytes)
	}
}

func TestDevReleaseKeyGuard(t *testing.T) {
	pub, err := release.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if !isDevReleaseKey(pub) {
		t.Fatal("expected embedded release.pub in repo to match devReleaseKeySPKISHA256")
	}

	e := newEnv(t)
	var nonDevLog bytes.Buffer
	nonDev := e.updater("v1.0.0", func(o *Options) {
		o.PublicKey = nil
		o.Log = slog.New(slog.NewTextHandler(&nonDevLog, nil))
	})
	if !strings.Contains(nonDevLog.String(), "level=ERROR") || !strings.Contains(nonDevLog.String(), "development release key") {
		t.Fatalf("expected error log for dev key in non-dev build, got: %s", nonDevLog.String())
	}
	if _, err := nonDev.Update(context.Background(), Request{Version: "v1.1.0"}, nil); !errors.Is(err, ErrDevReleaseKey) {
		t.Fatalf("Update with dev key on non-dev version = %v, want ErrDevReleaseKey", err)
	}

	var devLog bytes.Buffer
	_ = e.updater("dev", func(o *Options) {
		o.PublicKey = nil
		o.Log = slog.New(slog.NewTextHandler(&devLog, nil))
	})
	if !strings.Contains(devLog.String(), "level=WARN") || !strings.Contains(devLog.String(), "development release key") {
		t.Fatalf("expected warning log for dev key in dev build, got: %s", devLog.String())
	}
}
