package pkgmgr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Command is an external program invocation. It is always started directly
// with an argument array, never through a shell.
type Command struct {
	// Path is the absolute path of the program (see System.LookPath).
	Path string
	Args []string
	// Env holds additional KEY=VALUE pairs on top of BaseEnv.
	Env []string
	// OnLine, if set, receives every output line (stdout and stderr) as it
	// is produced. Calls are serialized.
	OnLine func(line string)
	// Isolate marks commands that change the system (installing packages).
	// SystemdRunRunner starts only those as transient units.
	Isolate bool
}

// Result of a finished command. A non-zero exit code is not an error.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// Runner starts external commands. Run returns an error only if the command
// could not be started or ctx ended; a non-zero exit is reported in Result.
type Runner interface {
	Run(ctx context.Context, cmd Command) (Result, error)
}

// SearchPath is the fixed program search path (the agent's own PATH is not
// trusted for privileged commands).
var SearchPath = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}

// passEnv are variables passed through from the agent's environment.
var passEnv = []string{"http_proxy", "https_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"}

// BaseEnv is the environment of every command: fixed PATH, C locale and
// proxy variables of the agent.
func BaseEnv() []string {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C", "LC_ALL=C", "HOME=/root", "TERM=dumb",
	}
	for _, k := range passEnv {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Output limits of ExecRunner.
const (
	maxCapture = 32 << 20 // per stream
	maxLine    = 64 << 10
	// KillDelay is how long a canceled command gets after SIGTERM before it
	// is killed. Package managers should finish the current dpkg/rpm step.
	KillDelay = 30 * time.Second
)

// ExecRunner runs commands with os/exec in their own process group.
// On cancellation the process group gets SIGTERM and, after KillDelay, the
// command is killed and I/O is closed.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, c Command) (Result, error) {
	return runCommand(ctx, c, KillDelay)
}

func runCommand(ctx context.Context, c Command, killDelay time.Duration) (Result, error) {
	if !filepath.IsAbs(c.Path) {
		return Result{}, errors.New("pkgmgr: command path must be absolute")
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...) // #nosec G204 -- absolute backend binary path, arguments built by the backends (names validated)
	cmd.Env = append(BaseEnv(), c.Env...)
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = killDelay

	// Output is collected through io.Writers (not pipes read by us), so that
	// WaitDelay also bounds the wait for a grandchild that keeps stdout open
	// after the command itself exited.
	var mu sync.Mutex
	onLine := func(string) {}
	if c.OnLine != nil {
		onLine = func(l string) { mu.Lock(); defer mu.Unlock(); c.OnLine(l) }
	}
	outW := &lineWriter{fn: onLine}
	errW := &lineWriter{fn: onLine}
	cmd.Stdout, cmd.Stderr = outW, errW
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	werr := cmd.Wait()
	outW.flush()
	errW.flush()
	outBuf, errBuf := &outW.buf, &errW.buf

	res := Result{Stdout: outBuf.String(), Stderr: errBuf.String()}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var ee *exec.ExitError
	if werr != nil && !errors.As(werr, &ee) {
		return res, werr
	}
	return res, nil
}

// lineWriter captures output (up to maxCapture) and calls fn for each
// complete line; overlong lines are cut at maxLine.
type lineWriter struct {
	mu   sync.Mutex
	buf  capBuffer
	line []byte
	fn   func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	w.buf.Write(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if room := maxLine - len(w.line); room > 0 {
			if len(chunk) > room {
				chunk = chunk[:room]
			}
			w.line = append(w.line, chunk...)
		}
		if i < 0 {
			break
		}
		w.emit()
		p = p[i+1:]
	}
	return n, nil
}

func (w *lineWriter) emit() {
	w.fn(string(bytes.TrimRight(w.line, "\r")))
	w.line = w.line[:0]
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.line) > 0 {
		w.emit()
	}
}

// capBuffer keeps at most maxCapture bytes.
type capBuffer struct{ b bytes.Buffer }

func (c *capBuffer) Write(p []byte) {
	if room := maxCapture - c.b.Len(); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		c.b.Write(p)
	}
}

func (c *capBuffer) String() string { return c.b.String() }

// System bundles the host access of the backends so that tests can replace it.
type System struct {
	// Root is the file system root ("/" in production, a temp dir in tests).
	Root string
	// Runner executes commands.
	Runner Runner
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

// HostSystem returns the System of the running host.
func HostSystem() *System { return &System{Root: "/", Runner: ExecRunner{}} }

func (s *System) path(p string) string { return filepath.Join(s.Root, p) }

func (s *System) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// ReadFile reads a file relative to Root.
func (s *System) ReadFile(p string) ([]byte, error) { return os.ReadFile(s.path(p)) }

// Stat stats a file relative to Root.
func (s *System) Stat(p string) (os.FileInfo, error) { return os.Stat(s.path(p)) }

// Exists reports whether p exists below Root.
func (s *System) Exists(p string) bool { _, err := s.Stat(p); return err == nil }

// ReadDir lists a directory relative to Root.
func (s *System) ReadDir(p string) ([]os.DirEntry, error) { return os.ReadDir(s.path(p)) }

// LookPath searches name in SearchPath below Root and returns the absolute
// path (including Root) of the first executable regular file.
func (s *System) LookPath(name string) (string, bool) {
	for _, dir := range SearchPath {
		p := s.path(filepath.Join(dir, name))
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, true
		}
	}
	return "", false
}

// Has reports whether program name is installed.
func (s *System) Has(name string) bool { _, ok := s.LookPath(name); return ok }

// run resolves name and runs it.
func (s *System) run(ctx context.Context, name string, args []string, env []string, onLine func(string)) (Result, error) {
	return s.exec(ctx, Command{Path: name, Args: args, Env: env, OnLine: onLine})
}

// runIsolated is run for system changing commands (Command.Isolate).
func (s *System) runIsolated(ctx context.Context, name string, args []string, env []string, onLine func(string)) (Result, error) {
	return s.exec(ctx, Command{Path: name, Args: args, Env: env, OnLine: onLine, Isolate: true})
}

func (s *System) exec(ctx context.Context, c Command) (Result, error) {
	p, ok := s.LookPath(c.Path)
	if !ok {
		return Result{}, &MissingProgramError{Name: c.Path}
	}
	c.Path = p
	return s.Runner.Run(ctx, c)
}

// MissingProgramError reports a required program that is not installed.
type MissingProgramError struct{ Name string }

func (e *MissingProgramError) Error() string { return "program " + e.Name + " not found" }

// SystemdRunRunner runs isolated commands (Command.Isolate) as a transient
// systemd service
// ("systemd-run --wait --pipe"), outside the agent's own sandbox. The agent
// unit uses ProtectKernelModules=yes, which makes /usr/lib/modules
// inaccessible for the agent and all its children, so a kernel package could
// not be installed by a directly started package manager (SECURITY.md 4.3:
// update child processes run through their own unit). Output, exit code and
// environment are passed through; on cancellation the unit is stopped.
// Other commands are passed to Inner unchanged.
type SystemdRunRunner struct {
	// Inner starts systemd-run itself (ExecRunner in production).
	Inner Runner
	// SystemdRun and Systemctl are the absolute program paths.
	SystemdRun, Systemctl string
	// UnitName returns a unique unit name; nil uses zenitdeck-pkg-<unix nanos>.
	UnitName func() string
}

// Run implements Runner.
func (s SystemdRunRunner) Run(ctx context.Context, c Command) (Result, error) {
	if !c.Isolate {
		return s.Inner.Run(ctx, c)
	}
	if !filepath.IsAbs(c.Path) {
		return Result{}, errors.New("pkgmgr: command path must be absolute")
	}
	unit := "zenitdeck-pkg-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if s.UnitName != nil {
		unit = s.UnitName()
	}
	args := []string{"--quiet", "--wait", "--pipe", "--collect", "--service-type=exec",
		"--unit=" + unit, "--description=ZenitDeck package operation", "--working-directory=/"}
	for _, e := range append(BaseEnv(), c.Env...) {
		// Command lines are world readable: never pass proxy credentials, and
		// skip bare entries without '=' (systemd-run would pull their value
		// from the caller's environment into unit properties).
		k, v, ok := strings.Cut(e, "=")
		if !ok || (strings.Contains(v, "@") && strings.HasSuffix(strings.ToLower(k), "_proxy")) {
			continue
		}
		args = append(args, "--setenv="+e)
	}
	args = append(args, "--", c.Path)
	args = append(args, c.Args...)
	res, err := s.Inner.Run(ctx, Command{Path: s.SystemdRun, Args: args, OnLine: c.OnLine})
	if ctx.Err() != nil && s.Systemctl != "" {
		stopCtx, cancel := context.WithTimeout(context.Background(), KillDelay+10*time.Second)
		defer cancel()
		_, _ = s.Inner.Run(stopCtx, Command{Path: s.Systemctl, Args: []string{"stop", unit + ".service"}})
	}
	return res, err
}

// Exec modes (Config.ExecMode).
const (
	ExecAuto       = "auto"
	ExecDirect     = "direct"
	ExecSystemdRun = "systemd-run"
)

// HostSystemFor returns the host System with the runner selected by
// cfg.ExecMode: "auto" uses systemd-run when the agent runs as a systemd
// service (INVOCATION_ID set) and systemd-run is installed, else direct.
func HostSystemFor(cfg Config) (*System, error) {
	sys := HostSystem()
	mode := cfg.ExecMode
	if mode == "" || mode == ExecAuto {
		mode = ExecDirect
		if os.Getenv("INVOCATION_ID") != "" && sys.Has("systemd-run") {
			mode = ExecSystemdRun
		}
	}
	if mode == ExecSystemdRun {
		sr, ok := sys.LookPath("systemd-run")
		if !ok {
			return nil, &MissingProgramError{Name: "systemd-run"}
		}
		sc, _ := sys.LookPath("systemctl")
		sys.Runner = SystemdRunRunner{Inner: ExecRunner{}, SystemdRun: sr, Systemctl: sc}
	}
	return sys, nil
}
