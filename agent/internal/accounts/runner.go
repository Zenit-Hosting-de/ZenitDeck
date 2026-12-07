package accounts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Command is an external program invocation, always started directly with
// an argument array (never through a shell).
type Command struct {
	// Path is the absolute path of the program.
	Path string
	Args []string
}

func (c Command) String() string {
	return filepath.Base(c.Path) + " " + strings.Join(c.Args, " ")
}

// Result of a finished command. A non-zero exit code is not an error of Run.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// Runner starts external commands. Run returns an error only if the command
// could not be started or ctx ended.
type Runner interface {
	Run(ctx context.Context, cmd Command) (Result, error)
}

// commandEnv is the fixed environment of every command.
var commandEnv = []string{
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"LANG=C", "LC_ALL=C", "HOME=/root",
}

const maxOutput = 1 << 20

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

type limitedBuffer struct{ b bytes.Buffer }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := maxOutput - l.b.Len(); room > 0 {
		if len(p) > room {
			l.b.Write(p[:room])
		} else {
			l.b.Write(p)
		}
	}
	return len(p), nil
}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, c Command) (Result, error) {
	if !filepath.IsAbs(c.Path) {
		return Result{}, errors.New("accounts: command path must be absolute")
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...) //nolint:gosec // G204: absolute program path and validated argument array, no shell
	cmd.Env = commandEnv
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	var out, stderr limitedBuffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	res := Result{Stdout: out.b.String(), Stderr: stderr.b.String()}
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

var _ io.Writer = (*limitedBuffer)(nil)

// commandError formats a failed command (non-zero exit).
func commandError(c Command, r Result) error {
	msg := strings.TrimSpace(r.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(r.Stdout)
	}
	if len(msg) > 512 {
		msg = msg[:512] + "..."
	}
	return fmt.Errorf("%s failed (exit %d): %s", filepath.Base(c.Path), r.ExitCode, msg)
}
