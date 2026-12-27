// Package streams implements the panel side of the agent data streams
// (docs/ARCHITECTURE.md 3.2 and 3.5): log follow, terminal, file transfer and
// the Kubernetes tunnel all use the same mechanism.
//
//  1. A panel component calls Broker.Open with a signed authorization action.
//     The broker registers a random 128 bit stream id and asks the agent via the
//     control stream (PanelMessage.open_stream) to open a data stream.
//  2. The agent verifies the action and calls AgentGatewayService.Stream; the
//     gateway delegates the RPC to Broker.HandleStream.
//  3. The first frame must be StreamHello with the stream id. The broker checks
//     that the mTLS identity of the new RPC is the agent the stream was opened
//     for, and hands the stream to the waiting Open call.
//
// Limits: concurrent streams per agent and per user, open timeout, idle
// timeout, maximum duration and maximum frame size (SECURITY.md 4.8).
package streams

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors returned by Open and by Stream methods.
var (
	ErrNotConnected     = errors.New("agent not connected")
	ErrOpenTimeout      = errors.New("agent did not open the stream in time")
	ErrRejected         = errors.New("stream rejected by agent")
	ErrLimit            = errors.New("too many concurrent streams")
	ErrIdentityMismatch = errors.New("stream opened by a different agent")
	ErrClosed           = errors.New("stream closed")
	ErrIdleTimeout      = errors.New("stream idle timeout")
	ErrMaxDuration      = errors.New("stream reached its maximum duration")
	ErrFrameTooLarge    = errors.New("stream frame too large")
	ErrAgentGone        = errors.New("agent disconnected")
)

// Sender delivers a message on the control stream of an agent. It returns false
// when the agent is not connected (gateway: conn.enqueue).
type Sender func(agentID uuid.UUID, m *agentv1.PanelMessage) bool

// IdentifyFunc returns the agent id of the verified mTLS peer of an incoming
// Stream RPC.
type IdentifyFunc func(ctx context.Context) (uuid.UUID, error)

// PeerAgentIdentity extracts the agent id from the verified client certificate
// of the gRPC peer. It does not check revocation; the gateway should pass an
// IdentifyFunc that also checks the certificate against the database.
func PeerAgentIdentity(ctx context.Context) (uuid.UUID, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return uuid.Nil, errors.New("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.VerifiedChains[0]) == 0 {
		return uuid.Nil, errors.New("no verified client certificate")
	}
	id, _, err := pki.AgentIdentity(info.State.VerifiedChains[0][0])
	return id, err
}

// Options configures a Broker.
type Options struct {
	Config Config
	// Send delivers PanelMessage.open_stream to the agent. Required.
	Send Sender
	// Identify extracts the agent identity of a Stream RPC. Defaults to
	// PeerAgentIdentity.
	Identify IdentifyFunc
	Log      *slog.Logger
	// Metrics records zenitdeck_data_stream_open_failures_total (nil: not
	// exported).
	Metrics *telemetry.Metrics
}

// Broker pairs Open calls with the agent's Stream RPCs.
type Broker struct {
	cfg      Config
	send     Sender
	identify IdentifyFunc
	log      *slog.Logger
	metrics  *telemetry.Metrics

	mu         sync.Mutex
	pending    map[string]*pending // by stream id
	byAction   map[string]string   // action id -> stream id
	active     map[string]*Stream  // by stream id
	perAgent   map[uuid.UUID]int   // pending + active
	perUser    map[string]int      // pending + active
	agentEpoch map[uuid.UUID]uint64
}

type pending struct {
	agentID  uuid.UUID
	user     string
	purpose  agentv1.StreamPurpose
	actionID string
	epoch    uint64

	once   sync.Once
	done   chan struct{} // closed once resolved
	stream *Stream
	err    error
}

// resolve settles the pending stream exactly once: either with an open stream
// (HandleStream) or with an error (Reject, CloseAgent, identity mismatch, or
// Open giving up). It reports whether this call settled it.
func (p *pending) resolve(s *Stream, err error) bool {
	ok := false
	p.once.Do(func() {
		p.stream, p.err, ok = s, err, true
		close(p.done)
	})
	return ok
}

// NewBroker returns a broker.
func NewBroker(opts Options) (*Broker, error) {
	if opts.Send == nil {
		return nil, errors.New("streams: Send is required")
	}
	if err := opts.Config.Validate(); err != nil {
		return nil, err
	}
	if opts.Identify == nil {
		opts.Identify = PeerAgentIdentity
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	return &Broker{
		cfg: opts.Config, send: opts.Send, identify: opts.Identify, log: opts.Log, metrics: telemetry.Discard(opts.Metrics),
		pending: map[string]*pending{}, byAction: map[string]string{}, active: map[string]*Stream{},
		perAgent: map[uuid.UUID]int{}, perUser: map[string]int{}, agentEpoch: map[uuid.UUID]uint64{},
	}, nil
}

// OpenRequest describes a data stream to open.
type OpenRequest struct {
	AgentID uuid.UUID
	// User the stream is opened for (per-user limit); e.g. the user id.
	User    string
	Purpose agentv1.StreamPurpose
	// Authorization is the signed action authorizing the stream (e.g.
	// journal_follow for LOG_FOLLOW).
	Authorization *agentv1.SignedAction
	// ActionID is the action_id inside Authorization. It lets Reject match an
	// ActionAck{rejected} and is compared with StreamHello.action_id.
	ActionID string
}

// Open asks the agent to open a data stream and waits until it is connected.
// The caller must Close the returned stream.
func (b *Broker) Open(ctx context.Context, r OpenRequest) (*Stream, error) {
	if r.AgentID == uuid.Nil || r.Purpose == agentv1.StreamPurpose_STREAM_PURPOSE_UNSPECIFIED || r.Authorization == nil || r.ActionID == "" {
		return nil, errors.New("streams: incomplete open request")
	}
	id, err := newStreamID()
	if err != nil {
		return nil, err
	}
	p := &pending{agentID: r.AgentID, user: r.User, purpose: r.Purpose, actionID: r.ActionID, done: make(chan struct{})}

	b.mu.Lock()
	if b.perAgent[r.AgentID] >= b.cfg.MaxPerAgent || b.perUser[r.User] >= b.cfg.MaxPerUser {
		b.mu.Unlock()
		b.countOpenFailure(ErrLimit)
		return nil, ErrLimit
	}
	p.epoch = b.agentEpoch[r.AgentID]
	b.perAgent[r.AgentID]++
	b.perUser[r.User]++
	b.pending[id] = p
	b.byAction[r.ActionID] = id
	b.mu.Unlock()

	msg := &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_OpenStream{OpenStream: &agentv1.OpenStream{
		StreamId: id, Purpose: r.Purpose, Authorization: r.Authorization,
	}}}
	if !b.send(r.AgentID, msg) {
		p.resolve(nil, ErrNotConnected)
	}

	timer := time.NewTimer(b.cfg.OpenTimeout.Duration)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		p.resolve(nil, ErrOpenTimeout)
	case <-ctx.Done():
		p.resolve(nil, ctx.Err())
	}
	<-p.done
	if p.err != nil {
		// No stream owns the slots: release them here.
		b.mu.Lock()
		b.unregisterLocked(id, p)
		b.releaseLocked(p.agentID, p.user)
		b.mu.Unlock()
		b.countOpenFailure(p.err)
		return nil, p.err
	}
	return p.stream, nil
}

// countOpenFailure records a failed Open by reason; a caller that gave up
// (context canceled) is not counted.
func (b *Broker) countOpenFailure(err error) {
	var reason string
	switch {
	case errors.Is(err, ErrLimit):
		reason = telemetry.StreamOpenLimit
	case errors.Is(err, ErrOpenTimeout):
		reason = telemetry.StreamOpenTimeout
	case errors.Is(err, ErrNotConnected), errors.Is(err, ErrAgentGone):
		reason = telemetry.StreamOpenNotConnected
	case errors.Is(err, ErrRejected), errors.Is(err, ErrIdentityMismatch):
		reason = telemetry.StreamOpenRejected
	default:
		return
	}
	b.metrics.StreamOpenFailures.WithLabelValues(reason).Inc()
}

// unregisterLocked removes a pending stream from the registry if still present.
func (b *Broker) unregisterLocked(id string, p *pending) {
	if b.pending[id] == p {
		delete(b.pending, id)
		delete(b.byAction, p.actionID)
	}
}

func (b *Broker) releaseLocked(agentID uuid.UUID, user string) {
	if b.perAgent[agentID]--; b.perAgent[agentID] <= 0 {
		delete(b.perAgent, agentID)
	}
	if b.perUser[user]--; b.perUser[user] <= 0 {
		delete(b.perUser, user)
	}
}

// Reject fails a pending stream whose authorization the agent rejected
// (ActionAck{status: REJECTED} with the action id). It reports whether a
// pending stream matched.
func (b *Broker) Reject(agentID uuid.UUID, actionID, reason string) bool {
	b.mu.Lock()
	id, ok := b.byAction[actionID]
	p := b.pending[id]
	b.mu.Unlock()
	if !ok || p == nil || p.agentID != agentID {
		return false
	}
	return p.resolve(nil, fmt.Errorf("%w: %s", ErrRejected, reason))
}

// OwnsAction reports whether actionID authorizes a pending or open stream of
// the agent (the gateway uses it to recognize the ActionAck of a stream
// authorization, which is not a pending action).
func (b *Broker) OwnsAction(agentID uuid.UUID, actionID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.pending[b.byAction[actionID]]; p != nil && p.agentID == agentID {
		return true
	}
	for _, s := range b.active {
		if s.actionID == actionID && s.agentID == agentID {
			return true
		}
	}
	return false
}

// CloseAgent closes all open streams of an agent (e.g. on certificate
// revocation or when the control stream is replaced).
func (b *Broker) CloseAgent(agentID uuid.UUID) {
	b.mu.Lock()
	b.agentEpoch[agentID]++
	var list []*Stream
	for _, s := range b.active {
		if s.agentID == agentID {
			list = append(list, s)
		}
	}
	for _, p := range b.pending {
		if p.agentID == agentID {
			p.resolve(nil, ErrAgentGone)
		}
	}
	b.mu.Unlock()
	for _, s := range list {
		s.closeWith(ErrAgentGone)
	}
}

// Counts returns the number of pending and active streams (for metrics/tests).
func (b *Broker) Counts() (pendingStreams, activeStreams int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending), len(b.active)
}

// HandleStream serves one AgentGatewayService.Stream RPC. The gateway's Stream
// method delegates to it. It returns when the stream ends.
func (b *Broker) HandleStream(gs agentv1.AgentGatewayService_StreamServer) error {
	ctx := gs.Context()
	agentID, err := b.identify(ctx)
	if err != nil {
		b.log.Warn("data stream rejected", "err", err)
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}
	b.mu.Lock()
	startEpoch := b.agentEpoch[agentID]
	b.mu.Unlock()
	log := b.log.With("agent_id", agentID)

	first, err := recvFirst(ctx, gs, b.cfg.OpenTimeout.Duration)
	if err != nil {
		log.Warn("data stream without hello", "err", err)
		return status.Error(codes.InvalidArgument, "expected stream hello")
	}
	hello := first.GetHello()
	if hello == nil || hello.GetStreamId() == "" || (first.GetStreamId() != "" && first.GetStreamId() != hello.GetStreamId()) {
		return status.Error(codes.InvalidArgument, "expected stream hello")
	}
	if proto.Size(first) > b.cfg.MaxFrameBytes {
		return status.Error(codes.ResourceExhausted, "frame too large")
	}
	// Re-check identity/revocation after waiting for the hello frame.
	if agentID2, err := b.identify(ctx); err != nil || agentID2 != agentID {
		log.Warn("data stream rejected after hello", "err", err)
		return status.Error(codes.PermissionDenied, "certificate not accepted")
	}

	sctx, cancel := context.WithCancelCause(context.Background())
	// Claim the pending stream, check the agent epoch, resolve Open, and
	// publish into b.active under one lock so CloseAgent can never miss a
	// stream transitioning from pending to active.
	b.mu.Lock()
	streamID := hello.GetStreamId()
	p := b.pending[streamID]
	if p == nil {
		b.mu.Unlock()
		cancel(ErrClosed)
		log.Warn("data stream with unknown id")
		return status.Error(codes.PermissionDenied, "unknown stream")
	}
	delete(b.pending, streamID)
	if b.byAction[p.actionID] == streamID {
		delete(b.byAction, p.actionID)
	}
	failLocked := func(cause error, code codes.Code, msg string) error {
		b.mu.Unlock()
		cancel(cause)
		p.resolve(nil, cause)
		return status.Error(code, msg)
	}
	if p.agentID != agentID {
		log.Warn("data stream opened by a different agent", "expected_agent_id", p.agentID)
		return failLocked(ErrIdentityMismatch, codes.PermissionDenied, "stream belongs to a different agent")
	}
	if hello.GetPurpose() != p.purpose || (hello.GetActionId() != "" && hello.GetActionId() != p.actionID) {
		log.Warn("data stream hello does not match", "purpose", hello.GetPurpose(), "action_id", hello.GetActionId())
		return failLocked(errors.New("stream hello does not match the request"), codes.InvalidArgument, "hello does not match the request")
	}
	if b.agentEpoch[agentID] != startEpoch || b.agentEpoch[agentID] != p.epoch {
		return failLocked(ErrAgentGone, codes.Aborted, ErrAgentGone.Error())
	}
	s := &Stream{
		id: streamID, actionID: p.actionID, agentID: agentID, purpose: p.purpose, user: p.user,
		b: b, ctx: sctx, cancel: cancel, maxFrame: b.cfg.MaxFrameBytes,
		in: make(chan *agentv1.StreamFrame, b.cfg.RecvBuffer), out: make(chan *agentv1.StreamFrame),
	}
	s.touch()
	if !p.resolve(s, nil) {
		// Open gave up (timeout, cancel, rejection) just before the hello arrived.
		// The slots stay with Open, which releases them.
		b.mu.Unlock()
		cancel(ErrClosed)
		return status.Error(codes.DeadlineExceeded, "stream no longer expected")
	}
	b.active[s.id] = s
	b.mu.Unlock()
	log.Debug("data stream open", "stream_id", s.id, "purpose", s.purpose)

	go s.recvLoop(gs)
	return s.serve(ctx, gs, b.cfg)
}

func recvFirst(ctx context.Context, gs agentv1.AgentGatewayService_StreamServer, timeout time.Duration) (*agentv1.StreamFrame, error) {
	type res struct {
		f   *agentv1.StreamFrame
		err error
	}
	ch := make(chan res, 1)
	go func() {
		f, err := gs.Recv()
		ch <- res{f, err}
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		return r.f, r.err
	case <-t.C:
		return nil, errors.New("hello timeout")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ---------------------------------------------------------------------------

// Stream is an open data stream to an agent.
type Stream struct {
	id       string
	actionID string
	agentID  uuid.UUID
	purpose  agentv1.StreamPurpose
	user     string
	b        *Broker
	maxFrame int

	ctx    context.Context
	cancel context.CancelCauseFunc
	once   sync.Once

	in      chan *agentv1.StreamFrame // closed by recvLoop after recvErr is set
	recvErr error
	out     chan *agentv1.StreamFrame

	last atomic.Int64 // unix nanos of the last frame in either direction
}

// ID returns the stream id.
func (s *Stream) ID() string { return s.id }

// AgentID returns the agent the stream belongs to.
func (s *Stream) AgentID() uuid.UUID { return s.agentID }

// Purpose returns the stream purpose.
func (s *Stream) Purpose() agentv1.StreamPurpose { return s.purpose }

// Done is closed when the stream has been closed by either side.
func (s *Stream) Done() <-chan struct{} { return s.ctx.Done() }

// Err returns why the stream was closed (nil while open).
func (s *Stream) Err() error { return context.Cause(s.ctx) }

// Recv returns the next frame from the agent. After the agent ended the RPC it
// returns the remaining buffered frames and then io.EOF (or the receive error).
// After Close or a limit violation it returns the close cause.
func (s *Stream) Recv() (*agentv1.StreamFrame, error) {
	select {
	case f, ok := <-s.in:
		if !ok {
			return nil, s.recvErr
		}
		return f, nil
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	}
}

// Send sends a frame to the agent. The stream id is filled in.
func (s *Stream) Send(f *agentv1.StreamFrame) error {
	f.StreamId = s.id
	if proto.Size(f) > s.maxFrame {
		return ErrFrameTooLarge
	}
	select {
	case s.out <- f:
		return nil
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	}
}

// Close ends the stream. It is safe to call more than once.
func (s *Stream) Close() { s.closeWith(ErrClosed) }

func (s *Stream) closeWith(cause error) {
	s.once.Do(func() {
		s.cancel(cause)
		s.b.mu.Lock()
		delete(s.b.active, s.id)
		s.b.releaseLocked(s.agentID, s.user)
		s.b.mu.Unlock()
	})
}

func (s *Stream) touch() { s.last.Store(time.Now().UnixNano()) }

func (s *Stream) idleFor() time.Duration { return time.Since(time.Unix(0, s.last.Load())) }

func (s *Stream) recvLoop(gs agentv1.AgentGatewayService_StreamServer) {
	for {
		f, err := gs.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.recvErr = fmt.Errorf("%w: %w", ErrAgentGone, err)
			} else {
				s.recvErr = io.EOF
			}
			close(s.in)
			return
		}
		if proto.Size(f) > s.maxFrame {
			s.recvErr = ErrFrameTooLarge
			close(s.in)
			s.closeWith(ErrFrameTooLarge)
			return
		}
		s.touch()
		select {
		case s.in <- f:
		case <-s.ctx.Done():
			s.recvErr = context.Cause(s.ctx)
			close(s.in)
			return
		}
	}
}

// serve owns gs.Send and runs the idle/duration watchdog until the stream ends.
func (s *Stream) serve(rpcCtx context.Context, gs agentv1.AgentGatewayService_StreamServer, cfg Config) error {
	var tick <-chan time.Time
	if cfg.IdleTimeout.Duration > 0 {
		t := time.NewTicker(max(cfg.IdleTimeout.Duration/4, 10*time.Millisecond))
		defer t.Stop()
		tick = t.C
	}
	var deadline <-chan time.Time
	if cfg.MaxDuration.Duration > 0 {
		t := time.NewTimer(cfg.MaxDuration.Duration)
		defer t.Stop()
		deadline = t.C
	}
	for {
		select {
		case <-s.ctx.Done():
			return closeStatus(context.Cause(s.ctx))
		case <-rpcCtx.Done():
			s.closeWith(ErrAgentGone)
			return nil
		case f := <-s.out:
			if err := gs.Send(f); err != nil {
				s.closeWith(fmt.Errorf("%w: %w", ErrAgentGone, err))
				return nil
			}
			s.touch()
		case <-tick:
			if s.idleFor() > cfg.IdleTimeout.Duration {
				s.closeWith(ErrIdleTimeout)
			}
		case <-deadline:
			s.closeWith(ErrMaxDuration)
		}
	}
}

// closeStatus maps the close cause to the status the agent sees.
func closeStatus(cause error) error {
	switch {
	case errors.Is(cause, ErrClosed):
		return nil
	case errors.Is(cause, ErrIdleTimeout), errors.Is(cause, ErrMaxDuration):
		return status.Error(codes.DeadlineExceeded, cause.Error())
	case errors.Is(cause, ErrFrameTooLarge):
		return status.Error(codes.ResourceExhausted, cause.Error())
	case errors.Is(cause, ErrAgentGone):
		return status.Error(codes.Aborted, cause.Error())
	}
	return status.Error(codes.Canceled, cause.Error())
}

func newStreamID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
