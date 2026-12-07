package clustertools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Service runs the cluster tool operations.
type Service struct {
	cfg    Config
	runner Runner
	http   *http.Client
	ifaces InterfaceLister
	log    *slog.Logger
	now    func() time.Time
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
	s := &Service{cfg: cfg, runner: runner, log: log, ifaces: netInterfaces{}, now: time.Now}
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

// run runs c with a timeout and returns the result. Commands are logged
// without stdin and environment.
func (s *Service) run(ctx context.Context, timeout time.Duration, c Cmd) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	s.log.Debug("clustertools: run", "cmd", c.String())
	res, err := s.runner.Run(ctx, c, s.cfg.MaxOutputBytes)
	if err != nil {
		return res, fmt.Errorf("%s: %w", filepath.Base(c.Path), err)
	}
	return res, nil
}

// runOK runs c and fails on a non-zero exit code with the last line of
// stderr (or stdout).
func (s *Service) runOK(ctx context.Context, timeout time.Duration, c Cmd) (RunResult, error) {
	res, err := s.run(ctx, timeout, c)
	if err != nil {
		return res, err
	}
	if res.ExitCode != 0 {
		return res, fmt.Errorf("%s exited with code %d: %s", filepath.Base(c.Path), res.ExitCode, lastLine(res))
	}
	return res, nil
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

// ValidateAction checks an action against the configuration (no side effects).
func (s *Service) ValidateAction(a *agentv1.ClusterToolAction) error { return s.cfg.ValidateAction(a) }
