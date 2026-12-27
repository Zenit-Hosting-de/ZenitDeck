package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Conn is the agent end of a data stream (*streams.Stream implements it).
type Conn interface {
	Send(*agentv1.StreamFrame) error
	Incoming() <-chan *agentv1.StreamFrame
}

// Session end reasons reported in StreamClose.error.
var (
	ErrIdleTimeout = errors.New("terminal idle timeout")
	ErrMaxDuration = errors.New("terminal maximum session duration reached")
)

// buildEnv returns the shell's environment, sorted for determinism.
func buildEnv(cfg Config, acc Account, t *agentv1.TerminalOpen) []string {
	env := map[string]string{
		"HOME":    acc.Home,
		"USER":    acc.Name,
		"LOGNAME": acc.Name,
		"SHELL":   acc.Shell,
		"PATH":    cfg.Path,
		"TERM":    cfg.DefaultTerm,
	}
	for k, v := range t.GetEnv() { // keys/values validated by ValidateOpen
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// credential returns the process credential for acc. As root the shell
// always gets the account's uid, gid and supplementary groups. Without root
// only a terminal for the agent's own user is possible.
func credential(acc Account) (*syscall.Credential, error) {
	euid := os.Geteuid()
	if euid == 0 {
		return &syscall.Credential{Uid: acc.UID, Gid: acc.GID, Groups: acc.Groups}, nil
	}
	if uint32(euid) != acc.UID { //nolint:gosec // euid is non-negative
		return nil, fmt.Errorf("agent runs as uid %d and cannot open a terminal for %q", euid, acc.Name)
	}
	return nil, nil
}

func workDir(home string) string {
	if st, err := os.Stat(home); err == nil && st.IsDir() {
		return home
	}
	return "/"
}

// preparePTYSlave assigns PTY slave ownership and safe permissions when root
// spawns a non-root shell, before cmd.Start executes the child.
func preparePTYSlave(tty *os.File, euid int, uid, gid uint32, chown func(*os.File, int, int) error, chmod func(*os.File, os.FileMode) error) error {
	if euid != 0 || uid == 0 {
		return nil
	}
	if uint64(uid) > math.MaxInt || uint64(gid) > math.MaxInt {
		return errors.New("pty ownership uid/gid out of range")
	}
	if err := chown(tty, int(uid), int(gid)); err != nil {
		return fmt.Errorf("chown pty slave: %w", err)
	}
	if err := chmod(tty, 0o600); err != nil {
		return fmt.Errorf("chmod pty slave: %w", err)
	}
	return nil
}

// session is one running shell.
type session struct {
	cfg  Config
	log  *slog.Logger
	conn Conn

	cmd  *exec.Cmd
	ptmx *os.File

	procMu sync.Mutex
	reaped bool // true once cmd.Wait starts; PID may be reused afterwards
	killFn func(int, syscall.Signal) error

	shellExited chan struct{} // closed once child exits (still unreaped zombie)
	allowReap   chan struct{} // closed once session is done signaling p.Pid
	reapOnce    sync.Once
	waitDone    chan struct{} // closed after cmd.Wait completes and state is set
	state       *os.ProcessState
	killOnce    sync.Once
}

// start launches the login shell of acc in a new PTY.
func start(cfg Config, log *slog.Logger, acc Account, t *agentv1.TerminalOpen, conn Conn) (*session, error) {
	cred, err := credential(acc)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(acc.Shell) //nolint:gosec // shell validated against /etc/shells
	// A leading "-" in argv[0] makes the shell a login shell.
	cmd.Args = []string{"-" + filepath.Base(acc.Shell)}
	cmd.Env = buildEnv(cfg, acc, t)
	cmd.Dir = workDir(acc.Home)
	cols, rows := dims(t)
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, fmt.Errorf("open pty: %w", err)
	}
	defer func() { _ = tty.Close() }()
	if err := preparePTYSlave(tty, os.Geteuid(), acc.UID, acc.GID, (*os.File).Chown, (*os.File).Chmod); err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	if err := pty.Setsize(ptmx, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		_ = ptmx.Close()
		return nil, fmt.Errorf("set pty size: %w", err)
	}
	cmd.Stdin = tty
	cmd.Stdout = tty
	cmd.Stderr = tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Credential: cred}
	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		return nil, fmt.Errorf("start shell: %w", err)
	}
	s := &session{
		cfg: cfg, log: log, conn: conn, cmd: cmd, ptmx: ptmx,
		shellExited: make(chan struct{}), allowReap: make(chan struct{}), waitDone: make(chan struct{}),
	}
	pid := cmd.Process.Pid
	go func() {
		defer close(s.waitDone)
		waitUnreaped(pid)
		close(s.shellExited)
		<-s.allowReap
		s.procMu.Lock()
		s.reaped = true
		s.procMu.Unlock()
		_ = cmd.Wait()
		s.state = cmd.ProcessState
	}()
	return s, nil
}

// waitUnreaped blocks until pid exits while keeping it as an unreaped zombie
// so the kernel cannot reuse its PID or session ID until cmd.Wait runs.
func waitUnreaped(pid int) {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return
		}
	}
}

func (s *session) reap() {
	s.reapOnce.Do(func() { close(s.allowReap) })
}

// exitCode converts the shell's process state (valid after waitDone).
func (s *session) exitCode() int32 {
	st := s.state
	if st == nil {
		return -1
	}
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int32(ws.Signal())
	}
	return int32(st.ExitCode()) //nolint:gosec // exit codes fit int32
}

// signalGroup sends sig to every process of the shell's session: the
// shell's process group (pgid = sid = pid, Setsid) and all other process
// groups of the session (job control puts background jobs into their own
// groups). Processes that started a new session themselves are not affected,
// as with SSH logins.
func (s *session) signalGroup(sig syscall.Signal) {
	p := s.cmd.Process
	if p == nil {
		return
	}
	s.procMu.Lock()
	defer s.procMu.Unlock()
	if s.reaped {
		return
	}
	kill := s.killFn
	if kill == nil {
		kill = syscall.Kill
	}
	_ = kill(-p.Pid, sig)
	for _, pid := range sessionMembers(s.cfg.ProcDir, p.Pid) {
		_ = kill(pid, sig)
	}
}

// sessionMembers returns the pids in procDir whose session id is sid.
func sessionMembers(procDir string, sid int) []int {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procDir, e.Name(), "stat"))
		if err != nil {
			continue
		}
		if s, ok := statSession(string(data)); ok && s == sid {
			out = append(out, pid)
		}
	}
	return out
}

// statSession extracts the session id from a /proc/<pid>/stat line. The
// command name (field 2) is in parentheses and may contain spaces.
func statSession(stat string) (int, bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(stat[i+1:])
	// f[0]=state f[1]=ppid f[2]=pgrp f[3]=session
	if len(f) < 4 {
		return 0, false
	}
	sid, err := strconv.Atoi(f[3])
	return sid, err == nil
}

// terminate ends the process group before reaping: SIGHUP, then SIGKILL after
// the grace period if still running, closes the PTY, and reaps the child.
// Idempotent.
func (s *session) terminate() {
	s.killOnce.Do(func() {
		select {
		case <-s.shellExited:
		default:
			s.signalGroup(syscall.SIGHUP)
			timer := time.NewTimer(s.cfg.KillGrace())
			select {
			case <-s.shellExited:
				timer.Stop()
			case <-timer.C:
			}
		}
		// Child is still an unreaped zombie here, so PID/SID reuse cannot occur.
		s.signalGroup(syscall.SIGKILL)
		_ = s.ptmx.Close()
		s.reap()
		<-s.waitDone
	})
}

// readOutput copies PTY output into out until the PTY fails (EIO once all
// slave descriptors are closed, or the master was closed).
func (s *session) readOutput(out chan<- []byte, done <-chan struct{}) {
	defer close(out)
	buf := make([]byte, s.cfg.OutputChunkBytes)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			select {
			case out <- slices.Clone(buf[:n]):
			case <-done:
				return
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) && !isEIO(err) {
				s.log.Debug("terminal read ended", "err", err)
			}
			return
		}
	}
}

func isEIO(err error) bool {
	var pe *os.PathError
	return errors.As(err, &pe) && errors.Is(pe.Err, syscall.EIO)
}

// handleInput writes panel data to the PTY and applies resize frames. It
// reports every frame on activity and closes panelGone when the panel ends
// the stream.
func (s *session) handleInput(activity chan<- struct{}, panelGone chan<- struct{}) {
	defer close(panelGone)
	for f := range s.conn.Incoming() {
		switch fr := f.GetFrame().(type) {
		case *agentv1.StreamFrame_Data:
			if _, err := s.ptmx.Write(fr.Data.GetData()); err != nil {
				s.log.Debug("terminal write failed", "err", err)
			}
		case *agentv1.StreamFrame_Resize:
			if !validResize(fr.Resize) {
				s.log.Debug("ignoring invalid resize", "cols", fr.Resize.GetCols(), "rows", fr.Resize.GetRows())
				continue
			}
			ws := &pty.Winsize{Cols: uint16(fr.Resize.GetCols()), Rows: uint16(fr.Resize.GetRows())} //nolint:gosec // bounded
			if err := pty.Setsize(s.ptmx, ws); err != nil {
				s.log.Debug("terminal resize failed", "err", err)
			}
		default:
			continue
		}
		select {
		case activity <- struct{}{}:
		default:
		}
	}
}

// run pumps data until the shell exits, the panel closes the stream, ctx is
// canceled or a timeout fires. It always terminates the process group.
func (s *session) run(ctx context.Context) (int32, error) {
	done := make(chan struct{})
	defer s.terminate()
	defer close(done)

	out := make(chan []byte, 16)
	go s.readOutput(out, done)
	activity := make(chan struct{}, 1)
	panelGone := make(chan struct{})
	go s.handleInput(activity, panelGone)

	idle := time.NewTimer(s.cfg.IdleTimeout())
	defer idle.Stop()
	maxDur := time.NewTimer(s.cfg.MaxDuration())
	defer maxDur.Stop()
	flush := time.NewTimer(time.Hour)
	flush.Stop()
	defer flush.Stop()
	flushArmed := false

	var pending []byte
	send := func(b []byte) error {
		return s.conn.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Data{Data: &agentv1.StreamData{Data: b}}})
	}
	sendFull := func() error {
		for len(pending) >= s.cfg.OutputChunkBytes {
			if err := send(pending[:s.cfg.OutputChunkBytes]); err != nil {
				return err
			}
			pending = pending[s.cfg.OutputChunkBytes:]
		}
		return nil
	}
	sendAll := func() error {
		if err := sendFull(); err != nil {
			return err
		}
		if len(pending) > 0 {
			if err := send(pending); err != nil {
				return err
			}
		}
		pending = nil
		return nil
	}

	shellExited := s.shellExited
	var drainDeadline <-chan time.Time
	for {
		select {
		case b, ok := <-out:
			if !ok {
				if err := sendAll(); err != nil {
					return 0, err
				}
				// Ends the process group if the PTY went away first and
				// makes sure the exit status is available.
				s.terminate()
				return s.exitCode(), nil
			}
			pending = append(pending, b...)
			if err := sendFull(); err != nil {
				return 0, err
			}
			if len(pending) > 0 && !flushArmed {
				flush.Reset(s.cfg.FlushDelay())
				flushArmed = true
			}
		case <-flush.C:
			flushArmed = false
			if err := sendAll(); err != nil {
				return 0, err
			}
		case <-shellExited:
			// The shell exited (still unreaped zombie, so its PID/SID cannot
			// be reused yet). Remaining output is read until the PTY reports
			// EIO; background processes still holding the terminal get SIGHUP
			// and the PTY is closed after the grace period.
			shellExited = nil
			s.signalGroup(syscall.SIGHUP)
			drainDeadline = time.After(s.cfg.KillGrace())
		case <-drainDeadline:
			drainDeadline = nil
			s.signalGroup(syscall.SIGKILL)
			_ = s.ptmx.Close() // unblocks readOutput; out is closed next
		case <-activity:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(s.cfg.IdleTimeout())
		case <-panelGone:
			// Panel closed the stream; the context is canceled as well.
			return 0, nil
		case <-ctx.Done():
			return 0, nil
		case <-idle.C:
			_ = sendAll()
			s.terminate()
			return s.exitCode(), ErrIdleTimeout
		case <-maxDur.C:
			_ = sendAll()
			s.terminate()
			return s.exitCode(), ErrMaxDuration
		}
	}
}

// describe returns a short log description of acc (no secrets).
func describe(acc Account) string {
	return fmt.Sprintf("%s(uid=%d) %s", acc.Name, acc.UID, strings.TrimSpace(acc.Shell))
}
