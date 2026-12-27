package pkgmgr

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// blockingManager blocks Upgrade until release is closed.
type blockingManager struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingManager) Name() string                  { return "fake" }
func (b *blockingManager) Refresh(context.Context) error { return nil }
func (b *blockingManager) ListUpgrades(context.Context, bool) (*UpgradeList, error) {
	return &UpgradeList{}, nil
}
func (b *blockingManager) Upgrade(context.Context, Mode, []string, bool, func(string)) (*Report, error) {
	close(b.started)
	<-b.release
	return &Report{}, nil
}
func (b *blockingManager) RebootStatus(context.Context) (*RebootInfo, error) {
	return &RebootInfo{}, nil
}

func TestExclusive(t *testing.T) {
	b := &blockingManager{started: make(chan struct{}), release: make(chan struct{})}
	g := &Guard{}
	m := Exclusive(b, g)
	done := make(chan error)
	go func() { _, err := m.Upgrade(context.Background(), ModeAll, nil, false, nil); done <- err }()
	<-b.started

	if err := m.Refresh(context.Background()); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "upgrade") {
		t.Errorf("Refresh err = %v", err)
	}
	if _, err := m.ListUpgrades(context.Background(), false); !errors.Is(err, ErrBusy) {
		t.Errorf("List err = %v", err)
	}
	if _, err := m.Upgrade(context.Background(), ModeAll, nil, false, nil); !errors.Is(err, ErrBusy) {
		t.Errorf("Upgrade err = %v", err)
	}
	if _, err := m.RebootStatus(context.Background()); err != nil {
		t.Errorf("RebootStatus must not be serialized: %v", err)
	}
	sys := testSystem(t, newFakeRunner(), "systemctl")
	rb := &Rebooter{Sys: sys, Method: RebootTimer, Guard: g, AfterFunc: func(time.Duration, func()) *time.Timer { return nil }}
	if _, err := rb.Schedule(context.Background(), 10*time.Second, ""); !errors.Is(err, ErrBusy) {
		t.Errorf("reboot during upgrade: err = %v", err)
	}
	close(b.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(context.Background()); err != nil {
		t.Errorf("after release: %v", err)
	}

	// Once a reboot is scheduled, upgrades are refused.
	g.SetRebootAt(time.Now().Add(time.Minute))
	if _, err := m.Upgrade(context.Background(), ModeAll, nil, false, nil); !errors.Is(err, ErrRebootScheduled) {
		t.Errorf("err = %v", err)
	}
	g.SetRebootAt(time.Now().Add(-RebootPendingGrace - time.Second))
	b2 := &blockingManager{started: make(chan struct{}), release: make(chan struct{})}
	close(b2.release)
	if _, err := Exclusive(b2, g).Upgrade(context.Background(), ModeAll, nil, false, nil); err != nil {
		t.Errorf("stale reboot must not block: %v", err)
	}
}

func TestRebooter(t *testing.T) {
	t.Run("systemd-run", func(t *testing.T) {
		r := newFakeRunner()
		sys := testSystem(t, r, "systemd-run", "systemctl")
		systemctl, _ := sys.LookPath("systemctl")
		key := "systemd-run --unit=zenitdeck-reboot --description=ZenitDeck scheduled reboot --collect --on-active=30s -- " + systemctl + " reboot --message=Kernel update"
		r.on(key, out("Running timer as unit: zenitdeck-reboot.timer", 0), fakeResp{res: Result{ExitCode: 1, Stderr: "Failed to start transient timer unit: Unit zenitdeck-reboot.timer already exists."}})
		rb := &Rebooter{Sys: sys, Method: RebootAuto}
		at, err := rb.Schedule(context.Background(), 30*time.Second, "Kernel update")
		if err != nil {
			t.Fatalf("err = %v, calls %v", err, r.keys())
		}
		if !at.Equal(sys.now().Add(30 * time.Second)) {
			t.Errorf("at = %v", at)
		}
		if _, err := rb.Schedule(context.Background(), 30*time.Second, "Kernel update"); !errors.Is(err, ErrRebootScheduled) {
			t.Errorf("second schedule: %v", err)
		}
		// Simulate an agent restart where Guard is empty while zenitdeck-reboot.timer still exists.
		g2 := &Guard{}
		rb2 := &Rebooter{Sys: sys, Method: RebootAuto, Guard: g2}
		if _, err := rb2.Schedule(context.Background(), 30*time.Second, "Kernel update"); !errors.Is(err, ErrRebootScheduled) {
			t.Errorf("restart schedule: %v", err)
		}
		if !g2.RebootPending(sys.now()) {
			t.Error("expected Guard to record pending reboot when timer already exists")
		}
	})
	t.Run("timer", func(t *testing.T) {
		r := newFakeRunner()
		sys := testSystem(t, r, "systemctl") // no systemd-run: auto -> timer
		systemctl, _ := sys.LookPath("systemctl")
		r.on("systemctl reboot", out("", 0))
		var fire func()
		var delay time.Duration
		g := &Guard{}
		rb := &Rebooter{Sys: sys, Method: RebootAuto, Guard: g, AfterFunc: func(d time.Duration, f func()) *time.Timer {
			delay, fire = d, f
			return time.NewTimer(time.Hour)
		}}
		if _, err := rb.Schedule(context.Background(), 5*time.Second, ""); err != nil {
			t.Fatal(err)
		}
		if delay != 5*time.Second || len(r.calls) != 0 {
			t.Fatalf("delay %s, reboot must not run synchronously: %v", delay, r.keys())
		}
		if _, err := rb.Schedule(context.Background(), 5*time.Second, ""); !errors.Is(err, ErrRebootScheduled) {
			t.Errorf("err = %v", err)
		}
		fire()
		if !r.called("systemctl reboot") {
			t.Errorf("calls %v (path %s)", r.keys(), systemctl)
		}
	})
	t.Run("no systemctl", func(t *testing.T) {
		rb := &Rebooter{Sys: testSystem(t, newFakeRunner()), Method: RebootTimer}
		var mp *MissingProgramError
		if _, err := rb.Schedule(context.Background(), 5*time.Second, ""); !errors.As(err, &mp) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestRebooterMessageFallback(t *testing.T) {
	t.Run("timer retries without --message on unrecognized option", func(t *testing.T) {
		r := newFakeRunner()
		sys := testSystem(t, r, "systemctl")
		r.on("systemctl reboot --message=Kernel update", fakeResp{res: Result{ExitCode: 1, Stderr: "systemctl: unrecognized option '--message=Kernel update'\n"}})
		r.on("systemctl reboot", out("", 0))
		var fire func()
		rb := &Rebooter{Sys: sys, Method: RebootTimer, AfterFunc: func(_ time.Duration, f func()) *time.Timer {
			fire = f
			return time.NewTimer(time.Hour)
		}}
		if _, err := rb.Schedule(context.Background(), 5*time.Second, "Kernel update"); err != nil {
			t.Fatal(err)
		}
		fire()
		want := []string{"systemctl reboot --message=Kernel update", "systemctl reboot"}
		if strings.Join(r.keys(), "|") != strings.Join(want, "|") {
			t.Fatalf("calls = %v, want %v", r.keys(), want)
		}
	})
	t.Run("timer does not retry on unrelated error", func(t *testing.T) {
		r := newFakeRunner()
		sys := testSystem(t, r, "systemctl")
		r.on("systemctl reboot --message=Kernel update", fakeResp{res: Result{ExitCode: 1, Stderr: "Failed to reboot: Access denied\n"}})
		var fire func()
		rb := &Rebooter{Sys: sys, Method: RebootTimer, AfterFunc: func(_ time.Duration, f func()) *time.Timer {
			fire = f
			return time.NewTimer(time.Hour)
		}}
		if _, err := rb.Schedule(context.Background(), 5*time.Second, "Kernel update"); err != nil {
			t.Fatal(err)
		}
		fire()
		if len(r.calls) != 1 {
			t.Fatalf("must not retry unrelated error: calls = %v", r.keys())
		}
	})
	t.Run("systemd-run omits --message on systemd < 250", func(t *testing.T) {
		r := newFakeRunner()
		sys := testSystem(t, r, "systemd-run", "systemctl")
		systemctl, _ := sys.LookPath("systemctl")
		r.on("systemctl --version", out("systemd 247 (247.3-7+deb11u4)\n+PAM +AUDIT\n", 0))
		key := "systemd-run --unit=zenitdeck-reboot --description=ZenitDeck scheduled reboot --collect --on-active=30s -- " + systemctl + " reboot"
		r.on(key, out("Running timer as unit: zenitdeck-reboot.timer", 0))
		rb := &Rebooter{Sys: sys, Method: RebootSystemdRun}
		if _, err := rb.Schedule(context.Background(), 30*time.Second, "Kernel update"); err != nil {
			t.Fatalf("err = %v, calls %v", err, r.keys())
		}
		if !r.called(key) {
			t.Fatalf("expected reboot without --message; calls = %v", r.keys())
		}
	})
	t.Run("systemd-run keeps --message on systemd >= 250", func(t *testing.T) {
		r := newFakeRunner()
		sys := testSystem(t, r, "systemd-run", "systemctl")
		systemctl, _ := sys.LookPath("systemctl")
		r.on("systemctl --version", out("systemd 252 (252.26-1~deb12u2)\n+PAM +AUDIT\n", 0))
		key := "systemd-run --unit=zenitdeck-reboot --description=ZenitDeck scheduled reboot --collect --on-active=30s -- " + systemctl + " reboot --message=Kernel update"
		r.on(key, out("Running timer as unit: zenitdeck-reboot.timer", 0))
		rb := &Rebooter{Sys: sys, Method: RebootSystemdRun}
		if _, err := rb.Schedule(context.Background(), 30*time.Second, "Kernel update"); err != nil {
			t.Fatalf("err = %v, calls %v", err, r.keys())
		}
		if !r.called(key) {
			t.Fatalf("expected reboot with --message; calls = %v", r.keys())
		}
	})
	t.Run("systemd-run retries without --message on unrecognized option", func(t *testing.T) {
		r := newFakeRunner()
		sys := testSystem(t, r, "systemd-run", "systemctl")
		systemctl, _ := sys.LookPath("systemctl")
		withMsg := "systemd-run --unit=zenitdeck-reboot --description=ZenitDeck scheduled reboot --collect --on-active=30s -- " + systemctl + " reboot --message=Kernel update"
		withoutMsg := "systemd-run --unit=zenitdeck-reboot --description=ZenitDeck scheduled reboot --collect --on-active=30s -- " + systemctl + " reboot"
		r.on(withMsg, fakeResp{res: Result{ExitCode: 1, Stderr: "systemctl: unknown option '--message=Kernel update'\n"}})
		r.on(withoutMsg, out("Running timer as unit: zenitdeck-reboot.timer", 0))
		rb := &Rebooter{Sys: sys, Method: RebootSystemdRun}
		if _, err := rb.Schedule(context.Background(), 30*time.Second, "Kernel update"); err != nil {
			t.Fatalf("err = %v, calls %v", err, r.keys())
		}
		if !r.called(withoutMsg) {
			t.Fatalf("expected fallback call without --message; calls = %v", r.keys())
		}
	})
}

func TestValidateReboot(t *testing.T) {
	tests := []struct {
		delay uint32
		msg   string
		ok    bool
	}{
		{5, "", true},
		{3600, "Wartung: Kernel-Update", true},
		{4, "", false},
		{3601, "", false},
		{60, strings.Repeat("x", 201), false},
		{60, "line\nbreak", false},
		{60, "esc\x1b[2J", false},
		{60, "\xff", false},
	}
	for _, tt := range tests {
		if err := ValidateReboot(tt.delay, tt.msg); (err == nil) != tt.ok {
			t.Errorf("ValidateReboot(%d, %q) = %v", tt.delay, tt.msg, err)
		}
	}
}

func TestLineBatcher(t *testing.T) {
	var mu sync.Mutex
	var msgs []string
	b := NewLineBatcher(50*time.Millisecond, 20, func(s string) { mu.Lock(); msgs = append(msgs, s); mu.Unlock() })
	b.Add("first") // emitted immediately
	b.Add("a")
	b.Add("b")
	b.Add(strings.Repeat("x", 30)) // exceeds maxBytes -> omitted
	time.Sleep(120 * time.Millisecond)
	b.Add("c")
	b.Close()
	b.Add("ignored after close")
	mu.Lock()
	defer mu.Unlock()
	want := []string{"first", "a\nb\n[1 lines omitted]", "c"}
	if strings.Join(msgs, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", msgs, want)
	}
}

func TestTailBuffer(t *testing.T) {
	tb := &TailBuffer{Max: 16}
	for _, l := range []string{"one", "two", "three", "four", "five"} {
		tb.Line(l)
	}
	got := tb.String()
	if len(got) > 16 || !strings.HasSuffix(got, "five\n") || strings.Contains(got, "one") {
		t.Errorf("tail = %q", got)
	}
	big := &TailBuffer{}
	for i := 0; i < 5000; i++ {
		big.Line(strings.Repeat("y", 40))
	}
	if n := len(big.String()); n > MaxLogTail {
		t.Errorf("tail size %d > %d", n, MaxLogTail)
	}
}

func TestExecRunner(t *testing.T) {
	sys := HostSystem()
	echo, ok := sys.LookPath("echo")
	if !ok {
		t.Skip("echo not found")
	}
	var got []string
	res, err := ExecRunner{}.Run(context.Background(), Command{Path: echo, Args: []string{"hello; rm -rf /", "$(id)"}, OnLine: func(l string) { got = append(got, l) }})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("res %+v err %v", res, err)
	}
	// Arguments are passed verbatim (no shell).
	if res.Stdout != "hello; rm -rf / $(id)\n" || len(got) != 1 || got[0] != "hello; rm -rf / $(id)" {
		t.Errorf("stdout %q lines %q", res.Stdout, got)
	}

	if f, ok := sys.LookPath("false"); ok {
		res, err := ExecRunner{}.Run(context.Background(), Command{Path: f})
		if err != nil || res.ExitCode != 1 {
			t.Errorf("false: %+v %v", res, err)
		}
	}
	if env, ok := sys.LookPath("env"); ok {
		res, err := ExecRunner{}.Run(context.Background(), Command{Path: env, Env: []string{"FOO=bar"}})
		if err != nil || !strings.Contains(res.Stdout, "LANG=C\n") || !strings.Contains(res.Stdout, "FOO=bar\n") {
			t.Errorf("env: %+v %v", res, err)
		}
	}
	if sl, ok := sys.LookPath("sleep"); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := ExecRunner{}.Run(ctx, Command{Path: sl, Args: []string{"30"}})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
			t.Errorf("sleep: err %v after %s", err, time.Since(start))
		}
	}
	if _, err := (ExecRunner{}).Run(context.Background(), Command{Path: "echo"}); err == nil {
		t.Error("relative path must be rejected")
	}
	if _, err := (ExecRunner{}).Run(context.Background(), Command{Path: "/nonexistent/prog"}); err == nil {
		t.Error("missing program must fail")
	}
}

func TestExecRunnerSafeKillLifecycle(t *testing.T) {
	sh, ok := HostSystem().LookPath("sh")
	if !ok {
		t.Skip("sh not found")
	}

	t.Run("normal exit does not SIGKILL process group after Wait", func(t *testing.T) {
		res, err := ExecRunner{}.Run(context.Background(), Command{
			Path: sh,
			Args: []string{"-c", "sleep 5 >/dev/null 2>&1 & echo $!"},
		})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
		if err != nil || pid <= 0 {
			t.Fatalf("bad child pid %q: %v", res.Stdout, err)
		}
		t.Cleanup(func() {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		})
		if err := syscall.Kill(pid, 0); err != nil {
			t.Fatalf("child pid %d was killed after leader Wait() returned: %v", pid, err)
		}
	})

	t.Run("cancellation sends SIGTERM to process group", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		pidCh := make(chan string, 1)
		start := time.Now()
		_, err := runCommand(ctx, Command{
			Path: sh,
			Args: []string{"-c", "sleep 30 >/dev/null 2>&1 & echo $!; wait"},
			OnLine: func(l string) {
				select {
				case pidCh <- strings.TrimSpace(l):
				default:
				}
			},
		}, 2*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("canceled command took too long: %s", elapsed)
		}
		select {
		case raw := <-pidCh:
			pid, perr := strconv.Atoi(raw)
			if perr != nil || pid <= 0 {
				t.Fatalf("bad child pid %q: %v", raw, perr)
			}
			t.Cleanup(func() {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			})
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("child pid %d still alive after process group SIGTERM", pid)
		default:
			t.Fatal("child pid not reported")
		}
	})

	t.Run("WaitDelay terminates command ignoring SIGTERM", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := runCommand(ctx, Command{
			Path: sh,
			Args: []string{"-c", "trap '' TERM; exec sleep 30"},
		}, 150*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("WaitDelay did not terminate command promptly: %s", elapsed)
		}
	})
}

func TestLineWriter(t *testing.T) {
	var got []string
	w := &lineWriter{fn: func(l string) { got = append(got, l) }}
	data := strings.Repeat("z", maxLine*2+10) + "\nshort\r\nsplit"
	// Write in odd chunk sizes.
	for i := 0; i < len(data); i += 7777 {
		end := min(i+7777, len(data))
		if n, err := w.Write([]byte(data[i:end])); err != nil || n != end-i {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	_, _ = w.Write([]byte("-line\n"))
	_, _ = w.Write([]byte("noeol"))
	w.flush()
	if len(got) != 4 || len(got[0]) != maxLine || got[1] != "short" || got[2] != "split-line" || got[3] != "noeol" {
		t.Errorf("lines: %d %q", len(got), got[1:])
	}
	if len(w.buf.String()) != len(data)+len("-line\n")+len("noeol") {
		t.Errorf("captured %d bytes", len(w.buf.String()))
	}
}

func TestSystemdRunRunner(t *testing.T) {
	inner := newFakeRunner()
	sr := SystemdRunRunner{Inner: inner, SystemdRun: "/usr/bin/systemd-run", Systemctl: "/usr/bin/systemctl", UnitName: func() string { return "zenitdeck-pkg-1" }}

	// Non-isolated commands are passed through.
	inner.on("apt list --upgradable", out("Listing...", 0))
	if res, err := sr.Run(context.Background(), Command{Path: "/usr/bin/apt", Args: []string{"list", "--upgradable"}}); err != nil || res.Stdout != "Listing..." {
		t.Fatalf("passthrough: %+v %v", res, err)
	}

	var env []string
	for _, e := range BaseEnv() {
		env = append(env, "--setenv="+e)
	}
	key := "systemd-run --quiet --wait --pipe --collect --service-type=exec --unit=zenitdeck-pkg-1 --description=ZenitDeck package operation --working-directory=/ " +
		strings.Join(env, " ") + " --setenv=DEBIAN_FRONTEND=noninteractive -- /usr/bin/apt-get -y dist-upgrade"
	inner.on(key, fakeResp{res: Result{ExitCode: 100}, lines: []string{"E: failed"}})
	var lines []string
	res, err := sr.Run(context.Background(), Command{Path: "/usr/bin/apt-get", Args: []string{"-y", "dist-upgrade"}, Env: []string{"DEBIAN_FRONTEND=noninteractive"}, Isolate: true, OnLine: func(l string) { lines = append(lines, l) }})
	if err != nil || res.ExitCode != 100 || len(lines) != 1 {
		t.Fatalf("isolated: %+v %v %v; calls %v", res, err, lines, inner.keys())
	}
	if inner.called("systemctl stop zenitdeck-pkg-1.service") {
		t.Error("unit must only be stopped on cancellation")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	inner.on("systemctl stop zenitdeck-pkg-1.service", out("", 0))
	if _, err := sr.Run(ctx, Command{Path: "/usr/bin/apt-get", Args: []string{"-y", "dist-upgrade"}, Env: []string{"DEBIAN_FRONTEND=noninteractive"}, Isolate: true}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if !inner.called("systemctl stop zenitdeck-pkg-1.service") {
		t.Errorf("unit not stopped; calls %v", inner.keys())
	}

	t.Run("proxy env forwarding", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "http://proxy.internal:3128")
		t.Setenv("HTTPS_PROXY", "http://proxy.internal:3129")
		t.Setenv("NO_PROXY", "localhost,127.0.0.1")
		t.Setenv("http_proxy", "http://alice:secret@proxy.internal:3128")
		t.Setenv("https_proxy", "")
		t.Setenv("no_proxy", "")
		pin := newFakeRunner()
		psr := SystemdRunRunner{Inner: pin, SystemdRun: "/usr/bin/systemd-run", Systemctl: "/usr/bin/systemctl", UnitName: func() string { return "zenitdeck-pkg-proxy" }}
		res, err := psr.Run(context.Background(), Command{
			Path:    "/usr/bin/apt-get",
			Args:    []string{"-y", "dist-upgrade"},
			Env:     []string{"DEBIAN_FRONTEND=noninteractive", "HTTP_PROXY"},
			Isolate: true,
		})
		if err != nil || len(pin.calls) != 1 {
			t.Fatalf("res=%+v err=%v calls=%v", res, err, pin.keys())
		}
		cmd := pin.calls[0].Key
		for _, want := range []string{
			"--setenv=HTTP_PROXY=http://proxy.internal:3128",
			"--setenv=HTTPS_PROXY=http://proxy.internal:3129",
			"--setenv=NO_PROXY=localhost,127.0.0.1",
			"--setenv=DEBIAN_FRONTEND=noninteractive",
		} {
			if !strings.Contains(cmd, want) {
				t.Errorf("missing %q in %q", want, cmd)
			}
		}
		if strings.Contains(cmd, "alice:secret") || strings.Contains(cmd, "--setenv=http_proxy") {
			t.Errorf("credential-bearing proxy leaked in %q", cmd)
		}
		if strings.Contains(cmd, "--setenv=HTTP_PROXY --") || strings.Contains(cmd, "--setenv=HTTP_PROXY ") {
			t.Errorf("bare env key forwarded in %q", cmd)
		}
	})
}
