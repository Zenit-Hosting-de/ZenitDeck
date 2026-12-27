package clustertools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const defaultRollbackTimeout = 30 * time.Second

// Service runs the cluster tool operations.
type Service struct {
	cfg    Config
	runner Runner
	http   *http.Client
	ifaces InterfaceLister
	log    *slog.Logger
	now    func() time.Time

	pveMu        chan struct{}
	cephMu       chan struct{}
	keepalivedMu chan struct{}
	patroniMu    chan struct{}
	sentinelMu   chan struct{}
}

// Option customizes a Service (tests).
type Option func(*Service)

// WithHTTPClient replaces the HTTP client used for the Patroni REST API.
func WithHTTPClient(c *http.Client) Option { return func(s *Service) { s.http = c } }

// WithInterfaces replaces the network interface lister (keepalived status).
func WithInterfaces(l InterfaceLister) Option { return func(s *Service) { s.ifaces = l } }

// WithClock replaces the clock (backup file names).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a Service. A nil runner uses ExecRunner, a nil logger discards.
func New(cfg Config, runner Runner, log *slog.Logger, opts ...Option) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Service{
		cfg:          cfg,
		runner:       runner,
		log:          log,
		ifaces:       netInterfaces{},
		now:          time.Now,
		pveMu:        make(chan struct{}, 1),
		cephMu:       make(chan struct{}, 1),
		keepalivedMu: make(chan struct{}, 1),
		patroniMu:    make(chan struct{}, 1),
		sentinelMu:   make(chan struct{}, 1),
	}
	for _, o := range opts {
		o(s)
	}
	if s.http == nil {
		c, err := newPatroniClient(cfg.Patroni, cfg.timeout())
		if err != nil {
			return nil, err
		}
		s.http = c
	}
	return s, nil
}

// Config returns the configuration.
func (s *Service) Config() Config { return s.cfg }

func (c *Config) timeout() time.Duration { return time.Duration(c.CommandTimeoutSeconds) * time.Second }

func (s *Service) rollbackTimeout() time.Duration {
	if t := s.cfg.timeout(); t > 0 && t < defaultRollbackTimeout {
		return t
	}
	return defaultRollbackTimeout
}

// acquire serializes mutating operations for a tool while honoring ctx cancellation.
func acquire(ctx context.Context, mu chan struct{}) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case mu <- struct{}{}:
		return func() { <-mu }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// run runs c with a timeout and returns the result. Commands are logged
// without stdin and environment.
func (s *Service) run(ctx context.Context, timeout time.Duration, c Cmd) (RunResult, error) {
	return s.runWithSecrets(ctx, timeout, c, nil)
}

func (s *Service) runWithSecrets(ctx context.Context, timeout time.Duration, c Cmd, secrets []string) (RunResult, error) {
	allSecrets := collectSecrets(c, secrets)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	s.log.Debug("clustertools: run", "cmd", RedactText(c.String(), allSecrets))
	res, err := s.runner.Run(ctx, c, s.cfg.MaxOutputBytes)
	if len(allSecrets) > 0 {
		if len(res.Stdout) > 0 {
			res.Stdout = []byte(Redact(string(res.Stdout), allSecrets))
		}
		if len(res.Stderr) > 0 {
			res.Stderr = []byte(Redact(string(res.Stderr), allSecrets))
		}
	}
	if len(res.Stderr) > 0 {
		res.Stderr = []byte(redactPatterns(string(res.Stderr)))
	}
	var truncOut, truncErr bool
	res.Stdout, truncOut = boundBytes(res.Stdout, s.cfg.MaxOutputBytes)
	res.Stderr, truncErr = boundBytes(res.Stderr, s.cfg.MaxOutputBytes)
	res.Truncated = res.Truncated || truncOut || truncErr
	if err != nil {
		return res, redactErr(fmt.Errorf("%s: %w", filepath.Base(c.Path), err), allSecrets)
	}
	return res, nil
}

// runOK runs c and fails on a non-zero exit code with the last line of
// stderr (or stdout).
func (s *Service) runOK(ctx context.Context, timeout time.Duration, c Cmd) (RunResult, error) {
	return s.runOKWithSecrets(ctx, timeout, c, nil)
}

func (s *Service) runOKWithSecrets(ctx context.Context, timeout time.Duration, c Cmd, secrets []string) (RunResult, error) {
	allSecrets := collectSecrets(c, secrets)
	res, err := s.runWithSecrets(ctx, timeout, c, allSecrets)
	if err != nil {
		return res, err
	}
	if res.ExitCode != 0 {
		return res, fmt.Errorf("%s exited with code %d: %s", filepath.Base(c.Path), res.ExitCode, lastLineRedacted(res, allSecrets))
	}
	return res, nil
}

func collectSecrets(c Cmd, extra []string) []string {
	var out []string
	out = append(out, extra...)
	if len(c.Stdin) > 0 {
		if s := strings.TrimRight(string(c.Stdin), "\r\n"); s != "" {
			out = append(out, s)
		}
	}
	for _, kv := range c.Env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && v != "" && isSecretEnvKey(k) {
			out = append(out, v)
		}
	}
	return out
}

func isSecretEnvKey(k string) bool {
	u := strings.ToUpper(k)
	return strings.Contains(u, "AUTH") ||
		strings.Contains(u, "PASS") ||
		strings.Contains(u, "TOKEN") ||
		strings.Contains(u, "SECRET") ||
		strings.Contains(u, "KEY")
}

func boundBytes(b []byte, limit int) ([]byte, bool) {
	if limit < 0 {
		limit = 0
	}
	if len(b) > limit {
		return b[:limit], true
	}
	return b, false
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactErr scrubs secrets from err while preserving context cancellation
// sentinel matching.
func redactErr(err error, secrets []string) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	msg := RedactText(raw, secrets)
	if msg == raw {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return &redactedError{msg: msg, err: context.Canceled}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &redactedError{msg: msg, err: context.DeadlineExceeded}
	}
	return errors.New(msg)
}

func lastLineRedacted(r RunResult, secrets []string) string {
	return lastLine(RunResult{
		Stdout: []byte(RedactText(string(r.Stdout), secrets)),
		Stderr: []byte(RedactText(string(r.Stderr), secrets)),
	})
}

// lastLine returns the last non-empty line of stderr, else of stdout.
func lastLine(r RunResult) string {
	for _, b := range [][]byte{r.Stderr, r.Stdout} {
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if l := strings.TrimSpace(lines[i]); l != "" {
				if len(l) > 512 {
					l = l[:512]
				}
				return l
			}
		}
	}
	return "no output"
}

// combined returns stdout and stderr for ClusterToolCommandResult.output.
func combined(r RunResult) string {
	var b bytes.Buffer
	b.Write(bytes.TrimSpace(r.Stdout))
	if e := bytes.TrimSpace(r.Stderr); len(e) > 0 {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.Write(e)
	}
	return b.String()
}

func (s *Service) cmdResult(tool, op string, r RunResult) *agentv1.ClusterToolCommandResult {
	return s.cmdResultWithSecrets(tool, op, r, nil)
}

func (s *Service) cmdResultWithSecrets(tool, op string, r RunResult, secrets []string) *agentv1.ClusterToolCommandResult {
	out := RedactText(combined(r), secrets)
	trunc := r.Truncated
	if len(out) > s.cfg.MaxOutputBytes {
		out, trunc = out[:s.cfg.MaxOutputBytes], true
	}
	return &agentv1.ClusterToolCommandResult{Tool: tool, Operation: op, Output: out, Truncated: trunc}
}

// ValidateAction checks an action against the configuration (no side effects).
func (s *Service) ValidateAction(a *agentv1.ClusterToolAction) error { return s.cfg.ValidateAction(a) }
