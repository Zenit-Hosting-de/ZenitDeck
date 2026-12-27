// Package streams implements the agent side of the data-stream mechanism
// (docs/ARCHITECTURE.md 3.2, 3.5).
//
// The panel requests a stream with PanelMessage.open_stream. The Manager
// verifies the embedded SignedAction with the regular action pipeline
// (signature, target, time window, nonce, local policy, parameters), checks
// that the action matches the requested purpose, opens
// AgentGatewayService.Stream on the existing gRPC connection, sends
// StreamHello as first frame and runs the purpose handler. The stream ends
// with StreamClose from the agent when the handler returns, or when the panel
// sends StreamClose / ends the RPC (the handler's context is canceled).
//
// Later steps (terminal, file transfer, Kubernetes tunnel) only register a
// new Handler for their purpose.
package streams

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/protosafe"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Config is the "streams" part of the agent's services configuration
// (agent.json "services.streams"). Zero values take the defaults.
type Config struct {
	// MaxConcurrent limits the number of simultaneously open data streams.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// CloseTimeoutSeconds is how long the agent waits for the panel to end
	// the RPC after sending StreamClose.
	CloseTimeoutSeconds int `json:"close_timeout_seconds,omitempty"`
}

// Defaults.
const (
	DefaultMaxConcurrent       = 16
	DefaultCloseTimeoutSeconds = 5
	// incomingBuffer is the number of panel frames buffered for a handler.
	incomingBuffer = 64
)

// WithDefaults fills zero values with defaults.
func (c Config) WithDefaults() Config {
	if c.MaxConcurrent == 0 {
		c.MaxConcurrent = DefaultMaxConcurrent
	}
	if c.CloseTimeoutSeconds == 0 {
		c.CloseTimeoutSeconds = DefaultCloseTimeoutSeconds
	}
	return c
}

// Validate checks the configuration (after WithDefaults).
func (c Config) Validate() error {
	var errs []error
	if c.MaxConcurrent < 1 || c.MaxConcurrent > 1024 {
		errs = append(errs, errors.New("max_concurrent: must be between 1 and 1024"))
	}
	if c.CloseTimeoutSeconds < 1 || c.CloseTimeoutSeconds > 300 {
		errs = append(errs, errors.New("close_timeout_seconds: must be between 1 and 300"))
	}
	return errors.Join(errs...)
}

// VerifyFunc runs the action verification pipeline. On rejection it may
// return the decoded envelope together with the error so that the ActionAck
// can reference the action_id.
type VerifyFunc func(*agentv1.SignedAction) (*agentv1.ActionEnvelope, error)

// Handler serves one stream purpose.
type Handler interface {
	// Kind is the ActionEnvelope "action" field the authorization must
	// carry, e.g. "journal_follow".
	Kind() string
	// Serve runs until the work is done or ctx is canceled (panel closed the
	// stream, agent shutdown). The returned exit code and error are sent to
	// the panel in StreamClose; errors caused by ctx cancellation are not.
	Serve(ctx context.Context, env *agentv1.ActionEnvelope, s *Stream) (exitCode int32, err error)
}

// Stream is the agent end of one data stream, handed to a Handler.
type Stream struct {
	id      string
	mu      sync.Mutex
	cs      grpc.BidiStreamingClient[agentv1.StreamFrame, agentv1.StreamFrame]
	in      chan *agentv1.StreamFrame
	closing bool
}

// ID returns the stream id.
func (s *Stream) ID() string { return s.id }

// Send sends a frame to the panel; the stream id is filled in. Safe for
// concurrent use.
func (s *Stream) Send(f *agentv1.StreamFrame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return errors.New("stream closed")
	}
	f.StreamId = s.id
	protosafe.FixUTF8(f) // e.g. journal fields or container names from the host
	return s.cs.Send(f)
}

// Incoming yields frames from the panel other than StreamClose (data,
// resize). It is closed when the panel ends the stream.
func (s *Stream) Incoming() <-chan *agentv1.StreamFrame { return s.in }

func (s *Stream) sendClose(code int32, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	s.closing = true
	closeFrame := &agentv1.StreamFrame{StreamId: s.id, Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{ExitCode: code, Error: msg}}}
	protosafe.FixUTF8(closeFrame)
	_ = s.cs.Send(closeFrame)
	_ = s.cs.CloseSend()
}

// Manager opens and tracks data streams.
type Manager struct {
	cfg Config
	log *slog.Logger

	mu       sync.Mutex
	handlers map[agentv1.StreamPurpose]Handler
	active   map[string]context.CancelFunc
	wg       sync.WaitGroup
}

// NewManager returns a Manager. A nil logger discards logs.
func NewManager(cfg Config, log *slog.Logger) (*Manager, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Manager{cfg: cfg, log: log, handlers: map[agentv1.StreamPurpose]Handler{}, active: map[string]context.CancelFunc{}}, nil
}

// Register sets the handler for purpose. It panics on duplicates and on
// kinds that are not fields of ActionEnvelope.action (programming errors).
func (m *Manager) Register(p agentv1.StreamPurpose, h Handler) {
	if p == agentv1.StreamPurpose_STREAM_PURPOSE_UNSPECIFIED {
		panic("streams: unspecified purpose")
	}
	if !validKind(h.Kind()) {
		panic(fmt.Sprintf("streams: %q is not a field of ActionEnvelope.action", h.Kind()))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.handlers[p]; dup {
		panic(fmt.Sprintf("streams: duplicate handler for %v", p))
	}
	m.handlers[p] = h
}

// Active returns the number of open streams.
func (m *Manager) Active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

// CloseAll cancels all open streams and waits for their handlers to end.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	for _, c := range m.active {
		c()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Rejection reasons (in addition to the verification reasons).
const (
	ReasonBadRequest     = "invalid stream request"
	ReasonUnsupported    = "unsupported stream purpose"
	ReasonPurposeKind    = "authorization does not match stream purpose"
	ReasonDuplicate      = "stream id already in use"
	ReasonTooManyStreams = "too many concurrent streams"
)

var streamIDRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// Open handles an OpenStream request. It verifies the request synchronously
// and returns the ActionAck to send on the control stream (ACCEPTED or
// REJECTED with reason; action_id is empty if the authorization could not be
// decoded). On acceptance the stream runs in the background on cc until the
// handler finishes, the panel closes it or ctx is canceled; the returned
// error is nil. On rejection the error describes the reason.
func (m *Manager) Open(ctx context.Context, cc grpc.ClientConnInterface, req *agentv1.OpenStream, verify VerifyFunc) (*agentv1.ActionAck, error) {
	if req.GetAuthorization() == nil {
		return rejected("", ReasonBadRequest, errors.New("missing authorization"))
	}
	env, err := verify(req.GetAuthorization())
	if err != nil {
		return rejected(env.GetActionId(), err.Error(), err)
	}
	actionID := env.GetActionId()
	if !streamIDRe.MatchString(req.GetStreamId()) {
		return rejected(actionID, ReasonBadRequest, fmt.Errorf("invalid stream id %q", req.GetStreamId()))
	}

	m.mu.Lock()
	h, ok := m.handlers[req.GetPurpose()]
	switch {
	case !ok:
		m.mu.Unlock()
		return rejected(actionID, ReasonUnsupported, fmt.Errorf("purpose %v", req.GetPurpose()))
	case kindOf(env) != h.Kind():
		m.mu.Unlock()
		return rejected(actionID, ReasonPurposeKind, fmt.Errorf("purpose %v requires %q, got %q", req.GetPurpose(), h.Kind(), kindOf(env)))
	}
	if _, dup := m.active[req.GetStreamId()]; dup {
		m.mu.Unlock()
		return rejected(actionID, ReasonDuplicate, errors.New(req.GetStreamId()))
	}
	if len(m.active) >= m.cfg.MaxConcurrent {
		m.mu.Unlock()
		return rejected(actionID, ReasonTooManyStreams, fmt.Errorf("limit %d", m.cfg.MaxConcurrent))
	}
	sctx, cancel := context.WithCancel(ctx)
	m.active[req.GetStreamId()] = cancel
	m.wg.Add(1)
	m.mu.Unlock()

	go m.run(sctx, cancel, cc, req, env, h)
	return &agentv1.ActionAck{ActionId: actionID, Status: agentv1.AckStatus_ACK_STATUS_ACCEPTED}, nil
}

func rejected(actionID, reason string, err error) (*agentv1.ActionAck, error) {
	return &agentv1.ActionAck{ActionId: actionID, Status: agentv1.AckStatus_ACK_STATUS_REJECTED, Reason: reason},
		fmt.Errorf("stream rejected: %w", err)
}

func (m *Manager) release(id string) {
	m.mu.Lock()
	delete(m.active, id)
	m.mu.Unlock()
	m.wg.Done()
}

func (m *Manager) run(ctx context.Context, cancel context.CancelFunc, cc grpc.ClientConnInterface, req *agentv1.OpenStream, env *agentv1.ActionEnvelope, h Handler) {
	id := req.GetStreamId()
	log := m.log.With("stream_id", id, "purpose", req.GetPurpose().String(), "action_id", env.GetActionId(), "requested_by", env.GetRequestedBy())
	defer m.release(id)
	defer cancel()

	cs, err := agentv1.NewAgentGatewayServiceClient(cc).Stream(ctx)
	if err != nil {
		log.Warn("open data stream failed", "err", err)
		return
	}
	s := &Stream{id: id, cs: cs, in: make(chan *agentv1.StreamFrame, incomingBuffer)}
	if err := s.Send(&agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Hello{Hello: &agentv1.StreamHello{
		StreamId: id, ActionId: env.GetActionId(), Purpose: req.GetPurpose(),
	}}}); err != nil {
		log.Warn("send stream hello failed", "err", err)
		return
	}
	log.Info("data stream opened")

	readOnly := false
	if ro, ok := h.(interface{ ReadOnly() bool }); ok {
		readOnly = ro.ReadOnly()
	}
	serveDone := make(chan struct{})
	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		defer close(s.in)
		defer cancel() // panel closed the stream or the RPC ended
		for {
			f, err := cs.Recv()
			if err != nil {
				return
			}
			if f.GetStreamId() != "" && f.GetStreamId() != id {
				continue
			}
			if f.GetClose() != nil {
				return
			}
			if readOnly {
				continue
			}
			switch f.GetFrame().(type) {
			case *agentv1.StreamFrame_Data, *agentv1.StreamFrame_Resize:
				select {
				case <-serveDone:
					// Handler has returned and will not read s.in again;
					// keep draining so StreamClose / RPC EOF can arrive.
					continue
				default:
				}
				select {
				case s.in <- f:
				case <-serveDone:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	code, herr := h.Serve(ctx, env, s)
	close(serveDone)
	msg := ""
	if herr != nil && ctx.Err() == nil {
		msg = herr.Error()
		if code == 0 {
			code = 1
		}
	}
	s.sendClose(code, msg)
	timer := time.NewTimer(time.Duration(m.cfg.CloseTimeoutSeconds) * time.Second)
	defer timer.Stop()
	select {
	case <-recvDone:
	case <-timer.C:
		cancel()
		<-recvDone
	}
	log.Info("data stream closed", "exit_code", code, "err", msg)
}

// kindOf returns the field name set in env's "action" oneof.
func kindOf(env *agentv1.ActionEnvelope) string {
	od := env.ProtoReflect().Descriptor().Oneofs().ByName("action")
	if od == nil {
		return ""
	}
	if fd := env.ProtoReflect().WhichOneof(od); fd != nil {
		return string(fd.Name())
	}
	return ""
}

func validKind(kind string) bool {
	od := (&agentv1.ActionEnvelope{}).ProtoReflect().Descriptor().Oneofs().ByName("action")
	return od != nil && od.Fields().ByName(protoreflect.Name(kind)) != nil
}
