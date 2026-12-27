package backups

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Cmd is an external command. Args never contain secrets; secrets go into
// Env (or a 0600 option file referenced by path).
type Cmd struct {
	Path   string
	Args   []string
	Env    []string
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
	// Stderr receives the error output (bounded by the caller).
	Stderr io.Writer
	// Unprivileged drops child credentials to nobody/65534 (with no
	// supplementary groups and HOME=/nonexistent) when the agent runs as root.
	Unprivileged bool
}

// ExitError is a command that ran and exited with a non-zero code.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	if e.Stderr == "" {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return fmt.Sprintf("exit status %d: %s", e.Code, e.Stderr)
}

// Runner starts commands with argument arrays (never a shell).
type Runner interface {
	Run(ctx context.Context, c Cmd) error
	// LookPath resolves a bare command name.
	LookPath(name string) (string, error)
}

// ExecRunner implements Runner with os/exec.
type ExecRunner struct{}

// baseEnv is the environment of every child: no inherited variables (the
// agent environment could carry unrelated secrets), a fixed PATH and C
// locale for parseable output.
var baseEnv = []string{
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"LANG=C.UTF-8",
	"LC_ALL=C.UTF-8",
	"HOME=/root",
}

func buildCmdEnv(base, extra []string, unpriv bool) []string {
	env := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		if unpriv && strings.HasPrefix(kv, "HOME=") {
			env = append(env, "HOME=/nonexistent")
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

func unprivilegedCredential() *syscall.Credential {
	const fallbackID = 65534
	uid, gid := uint32(fallbackID), uint32(fallbackID)
	if u, err := user.Lookup("nobody"); err == nil {
		pu, errU := strconv.ParseUint(u.Uid, 10, 32)
		pg, errG := strconv.ParseUint(u.Gid, 10, 32)
		if errU == nil && errG == nil && pu != 0 && pg != 0 {
			uid, gid = uint32(pu), uint32(pg)
		}
	}
	return &syscall.Credential{
		Uid:    uid,
		Gid:    gid,
		Groups: []uint32{},
	}
}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, c Cmd) error {
	cmd := exec.CommandContext(ctx, c.Path, c.Args...) //nolint:gosec // G204: configured program, validated argument array
	unpriv := c.Unprivileged && os.Geteuid() == 0
	cmd.Env = buildCmdEnv(baseEnv, c.Env, unpriv)
	cmd.Dir = c.Dir
	if unpriv {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: unprivilegedCredential()}
		if cmd.Dir == "" {
			cmd.Dir = "/"
		}
	}
	cmd.Stdin = c.Stdin
	cmd.Stdout = c.Stdout
	cmd.Stderr = c.Stderr
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &ExitError{Code: ee.ExitCode()}
	}
	return err
}

// LookPath implements Runner.
func (ExecRunner) LookPath(name string) (string, error) {
	for _, dir := range []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found", name)
}

// limitedBuffer keeps the first n bytes written.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	n   int
}

func newLimitedBuffer(n int) *limitedBuffer { return &limitedBuffer{n: n} }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.n - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// Redactor removes known secrets from text (error output of child
// processes, S3 errors) before it leaves the agent.
type Redactor struct {
	secrets []string
}

// NewRedactor returns a redactor for the given secrets (empty and very
// short values are ignored to keep the output readable).
func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{}
	for _, s := range secrets {
		if len(s) >= 4 {
			r.secrets = append(r.secrets, s)
		}
	}
	return r
}

// Add registers another secret.
func (r *Redactor) Add(s string) {
	if len(s) >= 4 {
		r.secrets = append(r.secrets, s)
	}
}

// String redacts s.
func (r *Redactor) String(s string) string {
	for _, x := range r.secrets {
		s = strings.ReplaceAll(s, x, "[redacted]")
	}
	return s
}

// Err redacts an error message.
func (r *Redactor) Err(err error) error {
	if err == nil {
		return nil
	}
	msg := r.String(err.Error())
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, cause: err}
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }

// Is keeps errors.Is working for sentinel errors (context cancellation,
// ErrInvalid) without exposing the unredacted message.
func (e *redactedError) Is(target error) bool { return errors.Is(e.cause, target) }

// runCapture runs c with bounded, redacted stderr attached to the error.
func runCapture(ctx context.Context, r Runner, c Cmd, red *Redactor, maxStderr int) error {
	eb := newLimitedBuffer(maxStderr)
	if c.Stderr == nil {
		c.Stderr = eb
	} else {
		c.Stderr = io.MultiWriter(c.Stderr, eb)
	}
	err := r.Run(ctx, c)
	var ee *ExitError
	if errors.As(err, &ee) {
		msg := strings.TrimSpace(red.String(eb.String()))
		return fmt.Errorf("%s: %w", filepath.Base(c.Path), &ExitError{Code: ee.Code, Stderr: msg})
	}
	if err != nil {
		return red.Err(fmt.Errorf("%s: %w", filepath.Base(c.Path), err))
	}
	return nil
}
