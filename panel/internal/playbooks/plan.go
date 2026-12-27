package playbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// PlannedStep is a step rendered for one server.
type PlannedStep struct {
	Index           int             `json:"index"`
	StepID          string          `json:"step_id"`
	Name            string          `json:"name"`
	Kind            ActionKind      `json:"kind"`
	Skipped         bool            `json:"skipped,omitempty"`
	SkipReason      string          `json:"skip_reason,omitempty"`
	ContinueOnError bool            `json:"continue_on_error,omitempty"`
	Action          json.RawMessage `json:"action"`
	Summary         string          `json:"summary"`
}

// PlannedServer is the plan of one server.
type PlannedServer struct {
	ServerID   uuid.UUID     `json:"server_id"`
	ServerName string        `json:"server_name"`
	Skipped    bool          `json:"skipped,omitempty"`
	SkipReason string        `json:"skip_reason,omitempty"`
	OSFamily   string        `json:"os_family,omitempty"`
	Steps      []PlannedStep `json:"steps"`
	Warnings   []string      `json:"warnings,omitempty"`
}

// Plan is the rendered plan of a playbook (stored in playbook_runs.plan).
type Plan struct {
	Servers  []PlannedServer `json:"servers"`
	Warnings []string        `json:"warnings,omitempty"`
}

// RunServers returns the servers that are not skipped.
func (p Plan) RunServers() []PlannedServer {
	var out []PlannedServer
	for _, s := range p.Servers {
		if !s.Skipped {
			out = append(out, s)
		}
	}
	return out
}

// TargetStore resolves targets and reads server inventories (*sqlc.Queries).
type TargetStore interface {
	GetLogicalCluster(ctx context.Context, id uuid.UUID) (sqlc.LogicalCluster, error)
	ListClusterMembers(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ListClusterMembersRow, error)
	GetServersByIDs(ctx context.Context, ids []uuid.UUID) ([]sqlc.GetServersByIDsRow, error)
	ListServersWithLabels(ctx context.Context) ([]sqlc.ListServersWithLabelsRow, error)
	GetServer(ctx context.Context, id uuid.UUID) (sqlc.Server, error)
}

var _ TargetStore = (*sqlc.Queries)(nil)

// FirewallAnalyzer is the lockout analysis of *firewall.Manager (nil: no
// firewall warnings at plan time; the apply still analyzes).
type FirewallAnalyzer interface {
	Analyze(rs firewall.Ruleset, kubernetes bool) []firewall.Warning
	KubernetesNode(ctx context.Context, serverID uuid.UUID) bool
}

var _ FirewallAnalyzer = (*firewall.Manager)(nil)

// ErrNotFound means: playbook, plan, run, cluster or server not found.
var ErrNotFound = errors.New("not found")

// Planner renders plans.
type Planner struct {
	Store      TargetStore
	Firewall   FirewallAnalyzer
	Limits     Limits
	MaxServers int
	Now        func() time.Time
}

type candidate struct {
	id          uuid.UUID
	name        string
	maintenance *time.Time
}

// resolveTarget returns the target servers sorted by name (same semantics as
// the rollout target resolution).
func (p *Planner) resolveTarget(ctx context.Context, t rollout.Target) ([]candidate, error) {
	var out []candidate
	switch {
	case t.ClusterID != nil:
		if _, err := p.Store.GetLogicalCluster(ctx, *t.ClusterID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("%w: cluster", ErrNotFound)
			}
			return nil, err
		}
		rows, err := p.Store.ListClusterMembers(ctx, *t.ClusterID)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if drift.Applies(t.Roles, r.Roles) {
				out = append(out, candidate{r.ServerID, r.ServerName, r.MaintenanceUntil})
			}
		}
	case len(t.ServerIDs) > 0:
		rows, err := p.Store.GetServersByIDs(ctx, t.ServerIDs)
		if err != nil {
			return nil, err
		}
		if len(rows) != len(t.ServerIDs) {
			return nil, fmt.Errorf("%w: server", ErrNotFound)
		}
		for _, r := range rows {
			out = append(out, candidate{r.ID, r.Name, r.MaintenanceUntil})
		}
	default:
		rows, err := p.Store.ListServersWithLabels(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var labels map[string]string
			if json.Unmarshal(r.Labels, &labels) != nil {
				continue
			}
			match := true
			for k, v := range t.Labels {
				if labels[k] != v {
					match = false
					break
				}
			}
			if match {
				out = append(out, candidate{r.ID, r.Name, r.MaintenanceUntil})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// Build validates the parameters, resolves the target and renders the steps
// per server. Validation errors wrap ErrInvalid.
func (p *Planner) Build(ctx context.Context, d Definition, paramsJSON []byte, t rollout.Target, includeMaintenance bool) (Values, Plan, error) {
	vals, err := ResolveParams(d, paramsJSON, p.Limits)
	if err != nil {
		return nil, Plan{}, err
	}
	if err := t.Validate(rollout.Config{MaxServers: p.MaxServers}); err != nil {
		return nil, Plan{}, invalidf("target: %v", err)
	}
	for k, v := range t.Labels {
		if !textutil.IsClean(k) || !textutil.IsClean(v) {
			return nil, Plan{}, invalidf("target label must be valid UTF-8 without NUL characters")
		}
	}
	// Render every step once (parameters are global); conditions are per server.
	rendered := make([]Rendered, len(d.Steps))
	var plan Plan
	for i, s := range d.Steps {
		if s.When != nil && s.When.Param != "" && vals[s.When.Param] != true {
			// Disabled by a parameter: the action may reference values that
			// are irrelevant; do not fail on them.
			if r, err := Render(s, vals, p.Limits); err == nil {
				rendered[i] = r
			} else {
				rendered[i] = Rendered{Kind: s.Kind, Action: json.RawMessage(`{}`), Summary: ""}
			}
			continue
		}
		r, err := Render(s, vals, p.Limits)
		if err != nil {
			return nil, Plan{}, fmt.Errorf("step %s: %w", s.ID, err)
		}
		rendered[i] = r
		if s.Kind == KindSSHKeys {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("step %s: SSH keys managed by the key library may replace these keys on the next sync", s.ID))
		}
		if s.Kind == KindFirewall {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("step %s: replaces the complete managed firewall ruleset", s.ID))
		}
	}
	cands, err := p.resolveTarget(ctx, t)
	if err != nil {
		return nil, Plan{}, err
	}
	if len(cands) == 0 {
		return nil, Plan{}, invalidf("the target matches no server")
	}
	if p.MaxServers > 0 && len(cands) > p.MaxServers {
		return nil, Plan{}, invalidf("the target matches %d servers, at most %d allowed", len(cands), p.MaxServers)
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	unknownFacts := 0
	for _, c := range cands {
		ps := PlannedServer{ServerID: c.id, ServerName: textutil.Clean(c.name, 0), Steps: []PlannedStep{}}
		srv, err := p.Store.GetServer(ctx, c.id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, Plan{}, err
		}
		facts := FactsFrom(srv.Inventory, srv.Capabilities)
		ps.OSFamily = facts["os_family"]
		if !facts.Known() {
			unknownFacts++
			ps.Warnings = append(ps.Warnings, "no inventory: steps with fact conditions are skipped")
		}
		if srv.Status != "" && srv.Status != "online" {
			ps.Warnings = append(ps.Warnings, "server is offline: its steps will fail unless it reconnects")
		}
		if c.maintenance != nil && c.maintenance.After(now()) && !includeMaintenance {
			ps.Skipped, ps.SkipReason = true, "maintenance window until "+c.maintenance.UTC().Format(time.RFC3339)
		}
		run := 0
		for i, s := range d.Steps {
			st := PlannedStep{Index: i, StepID: s.ID, Name: s.Name, Kind: s.Kind, ContinueOnError: s.ContinueOnError,
				Action: rendered[i].Action, Summary: rendered[i].Summary}
			if ok, why := s.When.Eval(facts, vals); !ok {
				st.Skipped, st.SkipReason = true, why
			} else {
				run++
				if s.Kind == KindFirewall && p.Firewall != nil {
					ps.Warnings = append(ps.Warnings, p.firewallWarnings(ctx, c.id, s.ID, rendered[i])...)
				}
			}
			ps.Steps = append(ps.Steps, st)
		}
		if run == 0 && !ps.Skipped {
			ps.Skipped, ps.SkipReason = true, "no step applies to this server"
		}
		plan.Servers = append(plan.Servers, ps)
	}
	if unknownFacts > 0 {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("%d server(s) without inventory", unknownFacts))
	}
	if len(plan.RunServers()) == 0 {
		plan.Warnings = append(plan.Warnings, "no server to run on")
	}
	return vals, plan, nil
}

func (p *Planner) firewallWarnings(ctx context.Context, serverID uuid.UUID, stepID string, r Rendered) []string {
	sp, err := r.decode()
	if err != nil {
		return nil
	}
	rs, err := sp.(*FirewallSpec).Ruleset(p.Limits.Firewall)
	if err != nil {
		return nil
	}
	var out []string
	for _, w := range p.Firewall.Analyze(rs, p.Firewall.KubernetesNode(ctx, serverID)) {
		msg := fmt.Sprintf("step %s: firewall %s: %s", stepID, w.Severity, w.Message)
		if w.Severity == firewall.SeverityBlocked {
			msg += " (the step will fail; playbooks never force a firewall apply)"
		}
		out = append(out, msg)
	}
	return out
}
