package rollout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// HealthObservation is what the health check found on one server.
type HealthObservation struct {
	Online bool
	// UnitStates: unit -> active_state; missing = could not be read.
	UnitStates map[string]string
	// UnitErrors: unit -> error reading its state.
	UnitErrors map[string]string
	// CPUPercent of the latest sample; nil = no recent sample.
	CPUPercent *float64
}

// EvaluateHealth decides whether a server is healthy according to hc.
// Missing information counts as unhealthy (fail safe): a unit whose state
// cannot be read or a CPU limit without a recent sample.
func EvaluateHealth(hc HealthCheck, o HealthObservation) (bool, []string) {
	var reasons []string
	if hc.RequireOnline && !o.Online {
		reasons = append(reasons, "agent offline")
	}
	for _, u := range hc.UnitsActive {
		st, ok := o.UnitStates[u]
		switch {
		case ok && st == "active":
		case ok:
			reasons = append(reasons, fmt.Sprintf("unit %s is %s", u, st))
		case o.UnitErrors[u] != "":
			reasons = append(reasons, fmt.Sprintf("unit %s: %s", u, o.UnitErrors[u]))
		default:
			reasons = append(reasons, fmt.Sprintf("unit %s: state unknown", u))
		}
	}
	if hc.MaxCPUPercent != nil {
		switch {
		case o.CPUPercent == nil:
			reasons = append(reasons, "no recent CPU metric")
		case *o.CPUPercent > *hc.MaxCPUPercent:
			reasons = append(reasons, fmt.Sprintf("cpu %s%% above %s%%",
				strconv.FormatFloat(*o.CPUPercent, 'f', 1, 64), strconv.FormatFloat(*hc.MaxCPUPercent, 'f', 1, 64)))
		}
	}
	return len(reasons) == 0, reasons
}

// HealthProber reads the health inputs of a server.
type HealthProber interface {
	Observe(ctx context.Context, serverID uuid.UUID, hc HealthCheck) HealthObservation
}

// AgentClient is the subset of *gateway.Gateway used by rollouts.
type AgentClient interface {
	IsConnected(agentID uuid.UUID) bool
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ AgentClient = (*gateway.Gateway)(nil)

// MetricsReader reads the latest metric samples (*sqlc.Queries).
type MetricsReader interface {
	LatestServerMetrics(ctx context.Context, arg sqlc.LatestServerMetricsParams) ([]sqlc.ServerMetric, error)
}

// GatewayProber is the HealthProber on top of the gateway (online state, unit
// status) and the metrics tables (CPU).
type GatewayProber struct {
	Agents        AgentClient
	Metrics       MetricsReader
	ActionTimeout time.Duration
	MetricsMaxAge time.Duration
	Now           func() time.Time
}

// Observe implements HealthProber.
func (p *GatewayProber) Observe(ctx context.Context, serverID uuid.UUID, hc HealthCheck) HealthObservation {
	o := HealthObservation{Online: p.Agents.IsConnected(serverID), UnitStates: map[string]string{}, UnitErrors: map[string]string{}}
	for _, u := range hc.UnitsActive {
		if !o.Online {
			o.UnitErrors[u] = "agent offline"
			continue
		}
		if ctx.Err() != nil {
			o.UnitErrors[u] = "check canceled"
			continue
		}
		st, err := p.unitState(ctx, serverID, u)
		if err != nil {
			o.UnitErrors[u] = truncate(err.Error(), 200)
			continue
		}
		o.UnitStates[u] = st
	}
	if hc.MaxCPUPercent != nil && p.Metrics != nil {
		now := time.Now
		if p.Now != nil {
			now = p.Now
		}
		rows, err := p.Metrics.LatestServerMetrics(ctx, sqlc.LatestServerMetricsParams{
			ServerIds: []uuid.UUID{serverID}, Since: now().Add(-p.MetricsMaxAge),
		})
		if err == nil && len(rows) > 0 {
			v := rows[0].Cpu
			o.CPUPercent = &v
		}
	}
	return o
}

func (p *GatewayProber) unitState(ctx context.Context, serverID uuid.UUID, unit string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.ActionTimeout)
	defer cancel()
	res, err := p.Agents.Execute(ctx, gateway.Request{AgentID: serverID, RequestedBy: "system", Set: func(e *agentv1.ActionEnvelope) {
		e.Action = &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{
			Op: &agentv1.ServiceAction_Status{Status: &agentv1.UnitStatus{Unit: unit}},
		}}
	}})
	if err != nil {
		return "", err
	}
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		return "", errors.New(truncate(res.GetError(), 200))
	}
	u := res.GetUnit()
	if u == nil {
		return "", errors.New("no unit status returned")
	}
	if u.GetLoadState() == "not-found" {
		return "not-found", nil
	}
	return truncate(u.GetActiveState(), 128), nil
}

// checkBatch observes the servers until all are healthy or the wait time is
// over and returns the result per server.
func checkBatch(ctx context.Context, p HealthProber, hc HealthCheck, servers []uuid.UUID, poll time.Duration,
	now func() time.Time) map[uuid.UUID]HealthResult {
	out := make(map[uuid.UUID]HealthResult, len(servers))
	pending := slices.Clone(servers)
	deadline := now().Add(time.Duration(hc.WaitSeconds) * time.Second)
	for {
		var still []uuid.UUID
		for _, id := range pending {
			if ctx.Err() != nil {
				return out
			}
			ok, reasons := EvaluateHealth(hc, p.Observe(ctx, id, hc))
			out[id] = HealthResult{Healthy: ok, Reasons: reasons, CheckedAt: now().UTC()}
			if !ok {
				still = append(still, id)
			}
		}
		pending = still
		if len(pending) == 0 || !now().Before(deadline) || ctx.Err() != nil {
			return out
		}
		wait := min(poll, deadline.Sub(now()))
		if wait <= 0 {
			return out
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return out
		case <-t.C:
		}
	}
}
