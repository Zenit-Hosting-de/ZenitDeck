package terminal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeConn records frames sent by the session and feeds panel frames.
type fakeConn struct {
	in chan *agentv1.StreamFrame

	mu     sync.Mutex
	frames [][]byte
	notify chan struct{}
}

func newFakeConn() *fakeConn {
	return &fakeConn{in: make(chan *agentv1.StreamFrame, 64), notify: make(chan struct{}, 1)}
}

func (c *fakeConn) Send(f *agentv1.StreamFrame) error {
	d := f.GetData()
	if d == nil {
		return fmt.Errorf("unexpected frame %T", f.GetFrame())
	}
	c.mu.Lock()
	c.frames = append(c.frames, d.GetData())
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
	return nil
}

func (c *fakeConn) Incoming() <-chan *agentv1.StreamFrame { return c.in }

func (c *fakeConn) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, f := range c.frames {
		b.Write(f)
	}
	return b.String()
}

func (c *fakeConn) input(s string) {
	c.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: []byte(s)}}}
}

func (c *fakeConn) resize(cols, rows uint32) {
	c.in <- &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Resize{Resize: &agentv1.StreamResize{Cols: cols, Rows: rows}}}
}

// waitOutput waits until the output contains want.
func (c *fakeConn) waitOutput(t *testing.T, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for !strings.Contains(c.output(), want) {
		select {
		case <-c.notify:
		case <-deadline:
			t.Fatalf("output does not contain %q:\n%q", want, c.output())
		}
	}
}

// testTerminal returns a Terminal with account files describing the current
// user (shell /bin/sh, home in a temp dir) and, if extra is set, more lines.
func testTerminal(t *testing.T, extraPasswd, group string, mod func(*Config)) (*Terminal, string) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	u, err := user.Current()
	if err != nil {
		t.Skipf("current user: %v", err)
	}
	home := t.TempDir()
	passwd := fmt.Sprintf("%s:x:%s:%s::%s:/bin/sh\n%s", u.Username, u.Uid, u.Gid, home, extraPasswd)
	cfg := accountFiles(t, passwd, group, "/bin/sh\n")
	if mod != nil {
		mod(&cfg)
	}
	term := &Terminal{cfg: cfg, allowedUsers: []string{u.Username, "nobody"}}
	term.log = slog.New(slog.DiscardHandler)
	return term, u.Username
}

func openEnv(open *agentv1.TerminalOpen) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "test", Action: &agentv1.ActionEnvelope_TerminalOpen{TerminalOpen: open}}
}

type result struct {
	code int32
	err  error
}

func serveAsync(ctx context.Context, term *Terminal, env *agentv1.ActionEnvelope, c Conn) <-chan result {
	ch := make(chan result, 1)
	go func() {
		code, err := term.Serve(ctx, env, c)
		ch <- result{code, err}
	}()
	return ch
}

func waitResult(t *testing.T, ch <-chan result) result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("terminal session did not end")
		return result{}
	}
}

func TestSessionExitCode(t *testing.T) {
	term, name := testTerminal(t, "", "", nil)
	tests := []struct {
		name     string
		input    string
		wantOut  string
		wantCode int32
	}{
		{"echo and exit 3", "echo hi; exit 3\n", "hi\r\n", 3},
		{"exit 0", "echo ok-$((40+2)); exit 0\n", "ok-42", 0},
		{"env", "echo \"[$TERM]\" | tr a-z A-Z; exit\n", "[XTERM-TEST]", 0},
		{"killed by signal", "kill -KILL $$\n", "", 128 + 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeConn()
			defer close(c.in)
			env := openEnv(&agentv1.TerminalOpen{LoginUser: name, Cols: 120, Rows: 30,
				Env: map[string]string{"TERM": "xterm-test", "LANG": "de_DE.UTF-8"}})
			ch := serveAsync(context.Background(), term, env, c)
			c.input(tt.input)
			r := waitResult(t, ch)
			if r.err != nil {
				t.Fatalf("Serve: %v", r.err)
			}
			if r.code != tt.wantCode {
				t.Fatalf("exit code %d, want %d; output %q", r.code, tt.wantCode, c.output())
			}
			if !strings.Contains(c.output(), tt.wantOut) {
				t.Fatalf("output %q does not contain %q", c.output(), tt.wantOut)
			}
		})
	}
}

func TestSessionWorkDirAndEnv(t *testing.T) {
	term, name := testTerminal(t, "", "", nil)
	acc, err := Resolve(term.cfg, name, "")
	if err != nil {
		t.Fatal(err)
	}
	c := newFakeConn()
	defer close(c.in)
	ch := serveAsync(context.Background(), term, openEnv(&agentv1.TerminalOpen{LoginUser: name}), c)
	c.input("echo \"[$PWD][$HOME][$SHELL][$LOGNAME]\"; exit\n")
	if r := waitResult(t, ch); r.err != nil || r.code != 0 {
		t.Fatalf("result %+v", r)
	}
	want := fmt.Sprintf("[%s][%s][/bin/sh][%s]", acc.Home, acc.Home, name)
	if !strings.Contains(c.output(), want) {
		t.Fatalf("output %q does not contain %q", c.output(), want)
	}
}

func TestSessionResize(t *testing.T) {
	if _, err := exec.LookPath("stty"); err != nil {
		t.Skip("stty not available")
	}
	term, name := testTerminal(t, "", "", nil)
	c := newFakeConn()
	defer close(c.in)
	ch := serveAsync(context.Background(), term, openEnv(&agentv1.TerminalOpen{LoginUser: name, Cols: 90, Rows: 20}), c)
	// The quotes keep the echoed input from matching the marker.
	c.input("stty size; echo MA\"\"RK1\n")
	c.waitOutput(t, "20 90", 10*time.Second)
	c.waitOutput(t, "MARK1\r\n", 10*time.Second)
	c.resize(0, 50)   // invalid: ignored
	c.resize(132, 43) // valid
	c.input("stty size; exit 0\n")
	r := waitResult(t, ch)
	if r.err != nil || r.code != 0 {
		t.Fatalf("result %+v", r)
	}
	if !strings.Contains(c.output(), "43 132") {
		t.Fatalf("output after resize %q", c.output())
	}
}

func TestSessionDefaultSize(t *testing.T) {
	if _, err := exec.LookPath("stty"); err != nil {
		t.Skip("stty not available")
	}
	term, name := testTerminal(t, "", "", nil)
	c := newFakeConn()
	defer close(c.in)
	ch := serveAsync(context.Background(), term, openEnv(&agentv1.TerminalOpen{LoginUser: name}), c)
	c.input("stty size; exit 0\n")
	if r := waitResult(t, ch); r.err != nil {
		t.Fatal(r.err)
	}
	if !strings.Contains(c.output(), fmt.Sprintf("%d %d", DefaultRows, DefaultCols)) {
		t.Fatalf("output %q", c.output())
	}
}

func TestSessionChunking(t *testing.T) {
	term, name := testTerminal(t, "", "", func(c *Config) { c.OutputChunkBytes = 4096 })
	c := newFakeConn()
	defer close(c.in)
	ch := serveAsync(context.Background(), term, openEnv(&agentv1.TerminalOpen{LoginUser: name}), c)
	// 200000 bytes of output without relying on external tools.
	c.input("i=0; s=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx; while [ $i -lt 2000 ]; do echo $s; i=$((i+1)); done; exit 0\n")
	if r := waitResult(t, ch); r.err != nil || r.code != 0 {
		t.Fatalf("result %+v", r)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, f := range c.frames {
		if len(f) > 4096 || len(f) == 0 {
			t.Fatalf("frame of %d bytes", len(f))
		}
		total += len(f)
	}
	if total < 2000*97 {
		t.Fatalf("only %d bytes of output", total)
	}
}

func TestSessionPanelClose(t *testing.T) {
	term, name := testTerminal(t, "", "", nil)
	c := newFakeConn()
	ch := serveAsync(context.Background(), term, openEnv(&agentv1.TerminalOpen{LoginUser: name}), c)
	// A background process in the same session must die with the session.
	c.input("sleep 300 & echo BG\"\"PID=$!\n")
	c.waitOutput(t, "BGPID=", 10*time.Second)
	var pid int
	out := c.output()
	if _, err := fmt.Sscanf(out[strings.LastIndex(out, "BGPID=")+len("BGPID="):], "%d", &pid); err != nil {
		t.Fatalf("parse pid from %q: %v", out, err)
	}
	close(c.in) // panel ends the stream
	r := waitResult(t, ch)
	if r.err != nil || r.code != 0 {
		t.Fatalf("result %+v", r)
	}
	waitGone(t, pid)
}

func TestSessionContextCancel(t *testing.T) {
	term, name := testTerminal(t, "", "", nil)
	c := newFakeConn()
	defer close(c.in)
	ctx, cancel := context.WithCancel(context.Background())
	ch := serveAsync(ctx, term, openEnv(&agentv1.TerminalOpen{LoginUser: name}), c)
	c.input("echo $$ > \"$HOME/pid\"; echo RE\"\"ADY\n")
	c.waitOutput(t, "READY\r\n", 10*time.Second)
	cancel()
	if r := waitResult(t, ch); r.err != nil {
		t.Fatalf("result %+v", r)
	}
	acc, _ := Resolve(term.cfg, name, "")
	data, err := os.ReadFile(acc.Home + "/pid")
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil {
		t.Fatal(err)
	}
	waitGone(t, pid)
}

func TestSessionTimeouts(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Config)
		wantErr error
	}{
		{"idle", func(c *Config) { c.IdleTimeoutSeconds = 1 }, ErrIdleTimeout},
		{"max duration", func(c *Config) { c.MaxDurationSeconds = 1 }, ErrMaxDuration},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			term, name := testTerminal(t, "", "", func(c *Config) { c.KillGraceSeconds = 1; tt.mod(c) })
			c := newFakeConn()
			defer close(c.in)
			start := time.Now()
			r := waitResult(t, serveAsync(context.Background(), term, openEnv(&agentv1.TerminalOpen{LoginUser: name}), c))
			if !errors.Is(r.err, tt.wantErr) {
				t.Fatalf("err %v, want %v", r.err, tt.wantErr)
			}
			if r.code == 0 {
				t.Fatalf("exit code 0 after forced termination")
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("took %s", d)
			}
		})
	}
}

// TestSessionSetuid runs the shell as another user with supplementary
// groups. It needs root.
func TestSessionSetuid(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("setuid test needs root")
	}
	term, _ := testTerminal(t, "nobody:x:65534:65534::/nonexistent:/bin/sh\n", "zdtest:x:4242:nobody\nother:x:4343:someone\n", nil)
	c := newFakeConn()
	defer close(c.in)
	ch := serveAsync(context.Background(), term, openEnv(&agentv1.TerminalOpen{LoginUser: "nobody"}), c)
	c.input("echo \"U=$(id -u) G=$(id -g) GS=$(id -G) PWD=$PWD\"; exit 3\n")
	r := waitResult(t, ch)
	if r.err != nil || r.code != 3 {
		t.Fatalf("result %+v, output %q", r, c.output())
	}
	out := c.output()
	for _, want := range []string{"U=65534 ", "G=65534 ", "4242", "PWD=/"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q does not contain %q", out, want)
		}
	}
	if strings.Contains(out, "4343") {
		t.Fatalf("unexpected group 4343 in %q", out)
	}
}

func TestSessionNonRootOtherUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("only meaningful without root")
	}
	term, _ := testTerminal(t, "nobody:x:65534:65534::/:/bin/sh\n", "", nil)
	code, err := term.Serve(context.Background(), openEnv(&agentv1.TerminalOpen{LoginUser: "nobody"}), newFakeConn())
	if err == nil || code == 0 {
		t.Fatalf("expected failure, got %d %v", code, err)
	}
}

func TestServeRevalidates(t *testing.T) {
	term, _ := testTerminal(t, "", "", nil)
	code, err := term.Serve(context.Background(), openEnv(&agentv1.TerminalOpen{LoginUser: "ghost"}), newFakeConn())
	if err == nil || code != 1 {
		t.Fatalf("expected rejection, got %d %v", code, err)
	}
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		// A zombie still accepts signal 0; check its state.
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			f := strings.Fields(string(data))
			if len(f) > 2 && f[2] == "Z" {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process %d still running", pid)
}

func TestBuildEnv(t *testing.T) {
	cfg := Config{}.WithDefaults()
	acc := Account{Name: "deploy", Home: "/home/deploy", Shell: "/bin/bash"}
	tests := []struct {
		name string
		env  map[string]string
		want []string
	}{
		{"defaults", nil, []string{
			"HOME=/home/deploy", "LOGNAME=deploy", "PATH=" + DefaultPath, "SHELL=/bin/bash", "TERM=xterm-256color", "USER=deploy",
		}},
		{"request values", map[string]string{"TERM": "vt100", "LANG": "de_DE.UTF-8", "LC_TIME": "C"}, []string{
			"HOME=/home/deploy", "LANG=de_DE.UTF-8", "LC_TIME=C", "LOGNAME=deploy", "PATH=" + DefaultPath, "SHELL=/bin/bash", "TERM=vt100", "USER=deploy",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildEnv(cfg, acc, &agentv1.TerminalOpen{Env: tt.env})
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStatSession(t *testing.T) {
	tests := []struct {
		stat    string
		wantSID int
		wantOK  bool
	}{
		{"123 (bash) S 1 123 123 34816 0", 123, true},
		{"456 (my (odd) proc) R 123 456 123 0", 123, true},
		{"789 (x) S 1", 0, false},
		{"garbage", 0, false},
		{"1 (x) S 1 1 abc", 0, false},
	}
	for _, tt := range tests {
		sid, ok := statSession(tt.stat)
		if sid != tt.wantSID || ok != tt.wantOK {
			t.Errorf("statSession(%q) = %d,%v", tt.stat, sid, ok)
		}
	}
}

func TestPreparePTYSlave(t *testing.T) {
	t.Run("root to non-root chowns and chmods 0600", func(t *testing.T) {
		var gotUID, gotGID int
		var gotMode os.FileMode
		var calls []string
		err := preparePTYSlave(nil, 0, 1001, 1002,
			func(_ *os.File, uid, gid int) error {
				calls = append(calls, "chown")
				gotUID, gotGID = uid, gid
				return nil
			},
			func(_ *os.File, mode os.FileMode) error {
				calls = append(calls, "chmod")
				gotMode = mode
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Join(calls, ",") != "chown,chmod" || gotUID != 1001 || gotGID != 1002 || gotMode != 0o600 {
			t.Fatalf("calls=%v uid=%d gid=%d mode=%04o", calls, gotUID, gotGID, gotMode)
		}
	})
	t.Run("root to root and non-root skip chown", func(t *testing.T) {
		for _, tc := range []struct {
			euid int
			uid  uint32
		}{{0, 0}, {1000, 1000}, {1000, 1001}} {
			called := false
			err := preparePTYSlave(nil, tc.euid, tc.uid, 1000,
				func(*os.File, int, int) error { called = true; return nil },
				func(*os.File, os.FileMode) error { called = true; return nil },
			)
			if err != nil || called {
				t.Fatalf("euid=%d uid=%d: err=%v called=%v", tc.euid, tc.uid, err, called)
			}
		}
	})
	t.Run("chown and chmod errors propagate", func(t *testing.T) {
		boom := errors.New("boom")
		if err := preparePTYSlave(nil, 0, 1001, 1002,
			func(*os.File, int, int) error { return boom },
			func(*os.File, os.FileMode) error { return nil },
		); !errors.Is(err, boom) {
			t.Fatalf("chown err = %v", err)
		}
		if err := preparePTYSlave(nil, 0, 1001, 1002,
			func(*os.File, int, int) error { return nil },
			func(*os.File, os.FileMode) error { return boom },
		); !errors.Is(err, boom) {
			t.Fatalf("chmod err = %v", err)
		}
	})
}

func TestSignalGroupSkippedAfterReapAndExit(t *testing.T) {
	term, name := testTerminal(t, "", "", nil)
	acc, err := Resolve(term.cfg, name, "")
	if err != nil {
		t.Fatal(err)
	}
	c := newFakeConn()
	defer close(c.in)
	s, err := start(term.cfg, term.log, acc, &agentv1.TerminalOpen{LoginUser: name}, c)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var sigs []syscall.Signal
	s.killFn = func(pid int, sig syscall.Signal) error {
		mu.Lock()
		sigs = append(sigs, sig)
		mu.Unlock()
		return syscall.Kill(pid, sig)
	}
	// Exit the shell normally before terminate is called.
	_, _ = s.ptmx.Write([]byte("exit 0\n"))
	select {
	case <-s.shellExited:
	case <-time.After(10 * time.Second):
		t.Fatal("shell did not exit")
	}
	s.terminate()
	mu.Lock()
	var sawGroupKill bool
	for _, sig := range sigs {
		if sig == syscall.SIGKILL {
			sawGroupKill = true
		}
	}
	before := len(sigs)
	mu.Unlock()
	if !sawGroupKill {
		t.Fatalf("expected SIGKILL to process group before reaping, got %v", sigs)
	}
	// Calling signalGroup after Wait/reap must be a no-op (prevents PID reuse kill).
	s.signalGroup(syscall.SIGKILL)
	mu.Lock()
	defer mu.Unlock()
	if len(sigs) != before {
		t.Fatalf("unexpected signals sent after reap: %v", sigs[before:])
	}
}
