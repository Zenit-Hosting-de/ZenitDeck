package terminal

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kind is the ActionEnvelope "action" field of the authorization.
const Kind = "terminal_open"

// ErrStreamOnly is returned when terminal_open arrives as a plain action.
var ErrStreamOnly = errors.New("terminal_open is only valid as OpenStream authorization")

// Terminal holds the shared configuration of both handlers.
type Terminal struct {
	cfg          Config
	allowedUsers []string
	log          *slog.Logger
}

// New validates cfg (zero values take defaults) and the policy allowlist
// (policy.terminal_users) and returns a Terminal. A nil logger discards logs.
func New(cfg Config, allowedUsers []string, log *slog.Logger) (*Terminal, error) {
	cfg = cfg.WithDefaults()
	if err := errors.Join(cfg.Validate(), ValidateAllowedUsers(allowedUsers)); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Terminal{cfg: cfg, allowedUsers: slices.Clone(allowedUsers), log: log}, nil
}

// Register adds the action handler to d and the stream handler for
// STREAM_PURPOSE_TERMINAL to m.
func (t *Terminal) Register(d *actions.Dispatcher, m *streams.Manager) {
	d.Register(Kind, ActionHandler{t: t})
	m.Register(agentv1.StreamPurpose_STREAM_PURPOSE_TERMINAL, StreamHandler{t: t})
}

// validate runs the full parameter check including the account databases.
func (t *Terminal) validate(env *agentv1.ActionEnvelope) (Account, error) {
	to := env.GetTerminalOpen()
	if err := ValidateOpen(to, t.allowedUsers); err != nil {
		return Account{}, err
	}
	return Resolve(t.cfg, LoginUser(to), to.GetShell())
}

// ActionHandler is the actions.Handler for "terminal_open".
type ActionHandler struct{ t *Terminal }

// Capability implements actions.Handler.
func (ActionHandler) Capability() config.Capability { return config.CapabilityTerminal }

// Validate implements actions.Handler.
func (h ActionHandler) Validate(env *agentv1.ActionEnvelope) error {
	_, err := h.t.validate(env)
	return err
}

// Execute implements actions.Handler; terminals only exist as data streams.
func (ActionHandler) Execute(context.Context, *agentv1.ActionEnvelope, actions.ProgressFunc) (*agentv1.ActionResult, error) {
	return nil, ErrStreamOnly
}

// StreamHandler is the streams.Handler for STREAM_PURPOSE_TERMINAL.
type StreamHandler struct{ t *Terminal }

// Kind implements streams.Handler.
func (StreamHandler) Kind() string { return Kind }

// Serve implements streams.Handler.
func (h StreamHandler) Serve(ctx context.Context, env *agentv1.ActionEnvelope, s *streams.Stream) (int32, error) {
	return h.t.Serve(ctx, env, s)
}

// Serve runs a terminal session for an already verified TerminalOpen on c.
// The parameters are validated again because the account database may have
// changed since verification.
func (t *Terminal) Serve(ctx context.Context, env *agentv1.ActionEnvelope, c Conn) (int32, error) {
	acc, err := t.validate(env)
	if err != nil {
		return 1, err
	}
	log := t.log.With("action_id", env.GetActionId(), "requested_by", env.GetRequestedBy(), "account", describe(acc))
	s, err := start(t.cfg, log, acc, env.GetTerminalOpen(), c)
	if err != nil {
		log.Warn("terminal start failed", "err", err)
		return 1, err
	}
	log.Info("terminal session started", "pid", s.cmd.Process.Pid)
	code, err := s.run(ctx)
	log.Info("terminal session ended", "exit_code", code, "err", err)
	return code, err
}
