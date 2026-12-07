package gameservers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Command is an external program invocation, always started directly with
// an argument array (never through a shell).
type Command struct {
	// Path is the absolute path of the program.
	Path string
	Args []string
	// Dir is the working directory ("/" when empty).
	Dir string
	// Env is the complete environment (a fixed minimal one when nil).
	Env []string
	// UID/GID run the command as an unprivileged user when Credential is
	// set (SteamCMD runs as the instance user).
	Credential *Credential
	// Output receives stdout and stderr while the command runs (optional).
	Output io.Writer
}

// Credential is the user a command runs as.
type Credential struct {
	UID, GID uint32
}

func (c Command) String() string {
	return filepath.Base(c.Path) + " " + strings.Join(c.Args, " ")
}

// Result of a finished command. A non-zero exit code is not an error of Run.
type Result struct {
	ExitCode int
	// Output is the tail of stdout+stderr (bounded).
	Output string
}

// Runner starts external commands. Run returns an error only if the command
// could not be started or ctx ended.
type Runner interface {
	Run(ctx context.Context, cmd Command) (Result, error)
}

// baseEnv is the fixed environment of root commands.
var baseEnv = []string{
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"LANG=C.UTF-8", "LC_ALL=C.UTF-8", "HOME=/root",
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct {
	// MaxOutput bounds the kept output tail (default 64 KiB).
	MaxOutput int
}

// tailBuffer keeps the last n bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	n   int
	buf []byte
	cut bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.n {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.n:]...)
		t.cut = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cut {
		return "[...]\n" + string(t.buf)
	}
	return string(t.buf)
}

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, c Command) (Result, error) {
	if !filepath.IsAbs(c.Path) {
		return Result{}, errors.New("gameservers: command path must be absolute")
	}
	n := r.MaxOutput
	if n <= 0 {
		n = DefaultMaxOutputBytes
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...) //nolint:gosec // G204: configured program, validated argument array
	cmd.Env = c.Env
	if cmd.Env == nil {
		cmd.Env = baseEnv
	}
	cmd.Dir = c.Dir
	if cmd.Dir == "" {
		cmd.Dir = "/"
	}
	cmd.Stdin = nil
	attr := &syscall.SysProcAttr{Setpgid: true}
	if c.Credential != nil {
		if c.Credential.UID == 0 || c.Credential.GID == 0 {
			return Result{}, errors.New("gameservers: refusing to run an unprivileged command as root")
		}
		attr.Credential = &syscall.Credential{Uid: c.Credential.UID, Gid: c.Credential.GID, NoSetGroups: false, Groups: []uint32{}}
	}
	cmd.SysProcAttr = attr
	cmd.WaitDelay = 10 * time.Second
	tail := &tailBuffer{n: n}
	var w io.Writer = tail
	if c.Output != nil {
		w = io.MultiWriter(tail, c.Output)
	}
	cmd.Stdout, cmd.Stderr = w, w
	err := cmd.Run()
	res := Result{Output: tail.String()}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return res, err
	}
	return res, nil
}

// commandError formats a failed command (non-zero exit).
func commandError(c Command, r Result) error {
	msg := strings.TrimSpace(r.Output)
	if len(msg) > 512 {
		msg = "..." + msg[len(msg)-512:]
	}
	return fmt.Errorf("%s failed (exit %d): %s", filepath.Base(c.Path), r.ExitCode, msg)
}

// lineWriter calls fn for every complete line written (for progress).
type lineWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
	fn  func(string)
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	for {
		b := l.buf.Bytes()
		i := bytes.IndexAny(b, "\r\n")
		if i < 0 {
			if l.buf.Len() > 4096 {
				l.buf.Reset()
			}
			return len(p), nil
		}
		line := strings.TrimSpace(string(b[:i]))
		l.buf.Next(i + 1)
		if line != "" {
			l.fn(line)
		}
	}
}
