package backups

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Call identifies who requests a backup action on which server.
type Call struct {
	ServerID    uuid.UUID
	RequestedBy string
	// AuditID is ActionEnvelope.audit_id ("job:<id>" for queued runs).
	AuditID string
}

// Agent executes backup actions (ActionEnvelope field 100) on node agents.
// GatewayAgent implements it; tests use fakes.
type Agent interface {
	Do(ctx context.Context, c Call, a *agentv1.BackupAction) (*agentv1.ActionResult, error)
}

// Gateway is the subset of *gateway.Gateway used by GatewayAgent.
type Gateway interface {
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ Gateway = (*gateway.Gateway)(nil)

// GatewayAgent implements Agent with signed actions over the gateway.
type GatewayAgent struct{ GW Gateway }

var _ Agent = GatewayAgent{}

// Do implements Agent. Errors wrap ErrNotConnected or ErrRejected; the
// agent redacts secrets from its error messages.
func (g GatewayAgent) Do(ctx context.Context, c Call, a *agentv1.BackupAction) (*agentv1.ActionResult, error) {
	by := c.RequestedBy
	if by == "" {
		by = "system"
	}
	res, err := g.GW.Execute(ctx, gateway.Request{AgentID: c.ServerID, RequestedBy: by, AuditID: c.AuditID,
		Set: func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Backups{Backups: a} }})
	switch {
	case errors.Is(err, gateway.ErrNotConnected), errors.Is(err, gateway.ErrDisconnected):
		return nil, fmt.Errorf("%w: %w", ErrNotConnected, err)
	case errors.Is(err, gateway.ErrRejected):
		return nil, fmt.Errorf("%w: %s", ErrRejected, strings.TrimPrefix(err.Error(), gateway.ErrRejected.Error()+": "))
	case err != nil:
		return nil, err
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		msg := truncate(res.GetError(), 2000)
		if msg == "" {
			msg = res.GetStatus().String()
		}
		return nil, fmt.Errorf("%w: %s", ErrRejected, msg)
	}
	return res, nil
}

func truncate(s string, n int) string {
	s = textutil.Clean(s, 0)
	if len(s) <= n {
		return s
	}
	return textutil.Truncate(s, n) + "…"
}
