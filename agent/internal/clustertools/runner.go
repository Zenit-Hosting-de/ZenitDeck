package clustertools

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Cmd is a command started with an argument array (never through a shell).
type Cmd struct {
	// Path is the absolute path of the program (from the configuration).
	Path string
	Args []string
	// Env is appended to a minimal environment (PATH, LANG=C).
	Env []string
	// Stdin is written to the standard input (e.g. the pvecm join password).
	// It is a secret channel: it is never logged.
	Stdin []byte
}

// String returns the command line for logs and errors (stdin and environment
// values are not included).
func (c Cmd) String() string { return strings.Join(append([]string{c.Path}, c.Args...), " ") }

// RunResult is the outcome of a command that could be started.
type RunResult struct {
	Stdout    []byte
	Stderr    []byte
	ExitCode  int
	Truncated bool
}

// Runner starts commands. Run returns an error only if the command could not
// be started or was interrupted; a non-zero exit code is reported in
// RunResult.ExitCode.
type Runner interface {
	Run(ctx context.Context, c Cmd, maxOutput int) (RunResult, error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

// baseEnv is the environment of every command: tools must produce
// machine-readable, untranslated output.
var baseEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "LC_ALL=C"}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, c Cmd, maxOutput int) (RunResult, error) {
	if c.Path == "" {
		return RunResult{}, errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...) // #nosec G204 -- configured absolute path, arguments validated by this package
	cmd.Env = append(append([]string(nil), baseEnv...), c.Env...)
	cmd.WaitDelay = 10 * time.Second
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	limit := clampOutputLimit(maxOutput)
	out := &limitedBuffer{max: limit}
	errb := &limitedBuffer{max: limit}
	cmd.Stdout, cmd.Stderr = out, errb
	err := cmd.Run()
	res := RunResult{Stdout: out.Bytes(), Stderr: errb.Bytes(), Truncated: out.Truncated() || errb.Truncated()}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ctx.Err() == nil {
			res.ExitCode = ee.ExitCode()
			return res, nil
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, err
	}
	return res, nil
}

func clampOutputLimit(maxOutput int) int {
	if maxOutput < 0 {
		return 0
	}
	if maxOutput > maxOutputLimit {
		return maxOutputLimit
	}
	return maxOutput
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if room := l.max - l.buf.Len(); room < len(p) {
		if room > 0 {
			l.buf.Write(p[:room])
		}
		l.truncated = true
		return len(p), nil
	}
	return l.buf.Write(p)
}

func (l *limitedBuffer) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Clone(l.buf.Bytes())
}

func (l *limitedBuffer) Truncated() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.truncated
}
