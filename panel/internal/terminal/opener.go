package terminal

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// AgentStream is an open TERMINAL data stream (*streams.Stream implements it).
type AgentStream interface {
	Send(f *agentv1.StreamFrame) error
	Recv() (*agentv1.StreamFrame, error)
	Close()
}

var _ AgentStream = (*streams.Stream)(nil)

// OpenParams describes the terminal to open on the agent.
type OpenParams struct {
	ServerID   uuid.UUID
	UserID     uuid.UUID
	Username   string
	SessionID  uuid.UUID
	Cols, Rows uint32
	LoginUser  string
	Term       string
}

// Opener opens TERMINAL data streams.
type Opener interface {
	Open(ctx context.Context, p OpenParams) (AgentStream, error)
}

// StreamBroker is the part of *streams.Broker used here.
type StreamBroker interface {
	Open(ctx context.Context, r streams.OpenRequest) (*streams.Stream, error)
}

// BrokerOpener opens terminals through the data-stream broker with a signed
// TerminalOpen action (ARCHITECTURE.md 3.5).
type BrokerOpener struct {
	Broker StreamBroker
	Signer streams.EnvelopeSigner
	// TTL of the TerminalOpen action (default and maximum 60s).
	TTL time.Duration
	Now func() time.Time
}

// Open signs a TerminalOpen action and opens the stream.
func (o *BrokerOpener) Open(ctx context.Context, p OpenParams) (AgentStream, error) {
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	signed, actionID, err := streams.Authorize(o.Signer, streams.Authorization{
		AgentID:     p.ServerID,
		RequestedBy: p.Username,
		AuditID:     "terminal_session:" + p.SessionID.String(),
		TTL:         o.TTL,
		Set: func(env *agentv1.ActionEnvelope) {
			env.Action = &agentv1.ActionEnvelope_TerminalOpen{TerminalOpen: terminalAction(p)}
		},
	}, now())
	if err != nil {
		return nil, err
	}
	s, err := o.Broker.Open(ctx, streams.OpenRequest{
		AgentID: p.ServerID, User: p.UserID.String(), Purpose: agentv1.StreamPurpose_STREAM_PURPOSE_TERMINAL,
		Authorization: signed, ActionID: actionID,
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

func terminalAction(p OpenParams) *agentv1.TerminalOpen {
	a := &agentv1.TerminalOpen{Cols: p.Cols, Rows: p.Rows, LoginUser: p.LoginUser}
	if p.Term != "" {
		a.Env = map[string]string{"TERM": p.Term}
	}
	return a
}
