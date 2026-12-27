package gameservers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors.
var (
	// ErrInvalid: invalid parameters (InvalidArgument).
	ErrInvalid = errors.New("invalid")
	// ErrNotFound: unknown instance or template.
	ErrNotFound = errors.New("not found")
	// ErrConflict: duplicate name, port clash (AlreadyExists) and, via
	// ErrStale, concurrent changes.
	ErrConflict = errors.New("conflict")
	// ErrStale: the instance was changed concurrently (expected_version
	// mismatch; Aborted, the client should reload and retry). It matches
	// ErrConflict too and has the same message.
	ErrStale error = staleError{}
	// ErrState: the instance is in a state that does not allow the
	// operation (FailedPrecondition).
	ErrState = errors.New("not possible in the current state")
	// ErrNotConnected: the agent has no control stream.
	ErrNotConnected = errors.New("agent not connected")
	// ErrRejected: the agent rejected the action or reported an error.
	ErrRejected = errors.New("rejected by agent")
	// ErrLimit: a configured limit is reached.
	ErrLimit = errors.New("limit reached")
)

// staleError is ErrStale: a distinct sentinel that unwraps to ErrConflict.
type staleError struct{}

func (staleError) Error() string { return ErrConflict.Error() }
func (staleError) Unwrap() error { return ErrConflict }

// Call identifies who requests an operation on which server.
type Call struct {
	ServerID    uuid.UUID
	RequestedBy string
	// AuditID is ActionEnvelope.audit_id (empty for read-only calls).
	AuditID string
}

// Agent executes gameserver actions on node agents (GatewayAgent; fakes in
// tests). The result has status OK; agent errors are returned as
// ErrRejected / ErrNotConnected.
type Agent interface {
	IsConnected(serverID uuid.UUID) bool
	Do(ctx context.Context, c Call, a *agentv1.GameserverAction) (*agentv1.ActionResult, error)
}

// Gateway is the subset of *gateway.Gateway used by GatewayAgent.
type Gateway interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ Gateway = (*gateway.Gateway)(nil)

// GatewayAgent implements Agent with signed actions over the gateway
// (ActionEnvelope field 90 "gameservers").
type GatewayAgent struct {
	GW Gateway
}

var _ Agent = (*GatewayAgent)(nil)

// IsConnected implements Agent.
func (g *GatewayAgent) IsConnected(id uuid.UUID) bool { return g.GW.IsConnected(id) }

// Do implements Agent.
func (g *GatewayAgent) Do(ctx context.Context, c Call, a *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
	by := c.RequestedBy
	if by == "" {
		by = "system"
	}
	res, err := g.GW.Execute(ctx, gateway.Request{AgentID: c.ServerID, RequestedBy: by, AuditID: c.AuditID,
		Set: func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Gameservers{Gameservers: a} }})
	switch {
	case errors.Is(err, gateway.ErrNotConnected), errors.Is(err, gateway.ErrDisconnected):
		return nil, fmt.Errorf("%w: %w", ErrNotConnected, err)
	case errors.Is(err, gateway.ErrRejected):
		return nil, fmt.Errorf("%w: %s", ErrRejected, strings.TrimPrefix(err.Error(), gateway.ErrRejected.Error()+": "))
	case err != nil:
		return nil, err
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := truncate(res.GetError(), 1000)
		if msg == "" {
			msg = res.GetStatus().String()
		}
		return nil, fmt.Errorf("%w: %s", ErrRejected, msg)
	}
	return res, nil
}

func stripNUL(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

// truncate shortens s to at most n bytes on a rune boundary without NUL bytes.
func truncate(s string, n int) string {
	s = stripNUL(s)
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}
