package clustertypes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// TypeGeneric is the type of logical clusters.
const TypeGeneric = "generic"

// GenericConfig is the type configuration of a generic cluster
// (LogicalCluster.config_json). All fields are optional.
type GenericConfig struct {
	// CriticalOfflinePercent: the cluster is critical when at least this
	// percentage of its active (not in maintenance) members is offline.
	// 0 = only when no active member is online. Default 50.
	CriticalOfflinePercent *int `json:"critical_offline_percent,omitempty"`
	// DriftDegrades: configuration drift makes the cluster degraded. Default true.
	DriftDegrades *bool `json:"drift_degrades,omitempty"`
	// AlertsDegrade: firing alerts make the cluster degraded. Default true.
	AlertsDegrade *bool `json:"alerts_degrade,omitempty"`
}

func (c GenericConfig) criticalPercent() int {
	if c.CriticalOfflinePercent == nil {
		return 50
	}
	return *c.CriticalOfflinePercent
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// Generic is the provider of logical clusters: status and drift only; join
// and remove are database operations.
type Generic struct{}

var _ Provider = Generic{}
var _ ConfigValidator = Generic{}

// Type implements Provider.
func (Generic) Type() string { return TypeGeneric }

// Capabilities implements Provider.
func (Generic) Capabilities() Capabilities {
	return Capabilities{Create: true, Join: true, Remove: true, Status: true, Drift: true, SharedMembers: true}
}

// ConfigSchema implements Provider.
func (Generic) ConfigSchema() []byte {
	return []byte(`{"type":"object","additionalProperties":false,"properties":{` +
		`"critical_offline_percent":{"type":"integer","minimum":0,"maximum":100,"default":50},` +
		`"drift_degrades":{"type":"boolean","default":true},` +
		`"alerts_degrade":{"type":"boolean","default":true}}}`)
}

// ValidateConfig implements ConfigValidator: strict decoding, "{}" for empty.
func (Generic) ValidateConfig(cfg json.RawMessage) (json.RawMessage, error) {
	c, err := parseGenericConfig(cfg)
	if err != nil {
		return nil, err
	}
	if p := c.CriticalOfflinePercent; p != nil && (*p < 0 || *p > 100) {
		return nil, errors.New("critical_offline_percent must be between 0 and 100")
	}
	out, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func parseGenericConfig(cfg json.RawMessage) (GenericConfig, error) {
	var c GenericConfig
	if len(bytes.TrimSpace(cfg)) == 0 {
		return c, nil
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("invalid cluster configuration: %w", err)
	}
	if dec.More() {
		return c, errors.New("invalid cluster configuration: trailing data")
	}
	return c, nil
}

// roleRe: free-form but safe roles ("web", "db-primary", "zone.a").
var roleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// MaxRolesPerMember bounds the roles of a member.
const MaxRolesPerMember = 16

// NormalizeRoles validates roles and returns them sorted and deduplicated.
func NormalizeRoles(roles []string) ([]string, error) {
	if len(roles) > MaxRolesPerMember {
		return nil, fmt.Errorf("at most %d roles per member", MaxRolesPerMember)
	}
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		if !roleRe.MatchString(r) {
			return nil, fmt.Errorf("invalid role %q (lower case letters, digits, '.', '_', '-'; max 32)", truncate(r, 40))
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out, nil
}

// Preflight implements Provider: duplicate servers and invalid roles block;
// offline members are a warning (membership does not need the agent).
func (Generic) Preflight(_ context.Context, _ Spec, members []Member) (PreflightReport, error) {
	var rep PreflightReport
	seen := map[string]bool{}
	for _, m := range members {
		if seen[m.ServerID] {
			rep.Checks = append(rep.Checks, PreflightCheck{Name: "unique", ServerID: m.ServerID, Blocking: true,
				Message: "server listed twice"})
			continue
		}
		seen[m.ServerID] = true
		if _, err := NormalizeRoles(m.Roles); err != nil {
			rep.Checks = append(rep.Checks, PreflightCheck{Name: "roles", ServerID: m.ServerID, Blocking: true, Message: err.Error()})
		}
		if !m.Facts.Online {
			rep.Checks = append(rep.Checks, PreflightCheck{Name: "online", ServerID: m.ServerID, Message: "server is offline"})
		}
	}
	return rep, nil
}

func memberSteps(op string, ms []Member) []Step {
	steps := make([]Step, 0, len(ms))
	for _, m := range ms {
		steps = append(steps, Step{
			Name:     fmt.Sprintf("%s %s", op, nameOr(m)),
			Target:   StepTarget{Kind: TargetPanel},
			Internal: &InternalOp{Op: op, ServerID: m.ServerID, Roles: slices.Clone(m.Roles)},
		})
	}
	return steps
}

func nameOr(m Member) string {
	if m.Facts.Name != "" {
		return m.Facts.Name
	}
	return m.ServerID
}

func offlineWarnings(ms []Member) []string {
	var w []string
	for _, m := range ms {
		if !m.Facts.Online {
			w = append(w, fmt.Sprintf("%s is offline", nameOr(m)))
		}
	}
	return w
}

// PlanCreate implements Provider (database only).
func (g Generic) PlanCreate(ctx context.Context, spec Spec, members []Member) (Plan, error) {
	rep, err := g.Preflight(ctx, spec, members)
	if err != nil {
		return Plan{}, err
	}
	if !rep.OK() {
		return Plan{}, preflightError(rep)
	}
	steps := append([]Step{{Name: "create cluster " + spec.Name, Target: StepTarget{Kind: TargetPanel},
		Internal: &InternalOp{Op: "create_cluster"}}}, memberSteps("add_member", members)...)
	return Plan{Summary: fmt.Sprintf("create logical cluster %s with %d members", spec.Name, len(members)),
		Steps: steps, Warnings: offlineWarnings(members)}, nil
}

// PlanJoin implements Provider (database only).
func (g Generic) PlanJoin(ctx context.Context, c Cluster, add []Member) (Plan, error) {
	rep, err := g.Preflight(ctx, Spec{Name: c.Name, Type: c.Type}, add)
	if err != nil {
		return Plan{}, err
	}
	if !rep.OK() {
		return Plan{}, preflightError(rep)
	}
	return Plan{Summary: fmt.Sprintf("add %d members to %s", len(add), c.Name),
		Steps: memberSteps("add_member", add), Warnings: offlineWarnings(add)}, nil
}

// PlanRemove implements Provider (database only). Removing members only
// removes the grouping; nothing changes on the servers.
func (Generic) PlanRemove(_ context.Context, c Cluster, remove []Member) (Plan, error) {
	var warnings []string
	if len(remove) > 0 && len(remove) == len(c.Members) {
		warnings = append(warnings, "the cluster will have no members")
	}
	return Plan{Summary: fmt.Sprintf("remove %d members from %s", len(remove), c.Name),
		Steps: memberSteps("remove_member", remove), Warnings: warnings}, nil
}

// PlanUpgrade implements Provider: generic clusters have no version.
func (Generic) PlanUpgrade(context.Context, Cluster, string, RolloutStrategy) (Plan, error) {
	return Plan{}, ErrUnsupported
}

// PlanBackup implements Provider.
func (Generic) PlanBackup(context.Context, Cluster, BackupTarget) (Plan, error) {
	return Plan{}, ErrUnsupported
}

// PlanRestore implements Provider.
func (Generic) PlanRestore(context.Context, Cluster, BackupRef) (Plan, error) {
	return Plan{}, ErrUnsupported
}

// Status implements Provider. The caller fills Member.Facts (Online,
// InMaintenance, AlertsFiring, DriftedItems, DriftErrors).
func (Generic) Status(_ context.Context, c Cluster) (Status, error) {
	cfg, err := parseGenericConfig(c.Config)
	if err != nil {
		return Status{State: StateUnknown, Reasons: []string{err.Error()}}, nil
	}
	if len(c.Members) == 0 {
		return Status{State: StateEmpty, Reasons: []string{"cluster has no members"}}, nil
	}
	var (
		st                      Status
		active, online, offline int
		maint, alerts, drifted  int
		driftErrors             int
	)
	for _, m := range c.Members {
		ms := MemberStatus{ServerID: m.ServerID, Healthy: true}
		f := m.Facts
		if f.InMaintenance {
			maint++
		} else {
			active++
			if f.Online {
				online++
			} else {
				offline++
				ms.Healthy = false
				ms.Reasons = append(ms.Reasons, "offline")
			}
		}
		if f.AlertsFiring > 0 {
			alerts += f.AlertsFiring
			if boolOr(cfg.AlertsDegrade, true) {
				ms.Healthy = false
			}
			ms.Reasons = append(ms.Reasons, fmt.Sprintf("%d alerts firing", f.AlertsFiring))
		}
		if f.DriftedItems > 0 {
			drifted++
			if boolOr(cfg.DriftDegrades, true) {
				ms.Healthy = false
			}
			ms.Reasons = append(ms.Reasons, fmt.Sprintf("%d items drifted", f.DriftedItems))
		}
		if f.DriftErrors > 0 {
			driftErrors++
		}
		st.Members = append(st.Members, ms)
	}
	st.State = StateHealthy
	degrade := func(reason string) {
		if st.State == StateHealthy {
			st.State = StateDegraded
		}
		st.Reasons = append(st.Reasons, reason)
	}
	switch {
	case active == 0:
		degrade("all members are in maintenance")
	case online == 0:
		st.State = StateCritical
		st.Reasons = append(st.Reasons, "no active member is online")
	case offline > 0 && cfg.criticalPercent() > 0 && offline*100 >= cfg.criticalPercent()*active:
		st.State = StateCritical
		st.Reasons = append(st.Reasons, fmt.Sprintf("%d of %d active members offline", offline, active))
	case offline > 0:
		degrade(fmt.Sprintf("%d of %d active members offline", offline, active))
	}
	if alerts > 0 && boolOr(cfg.AlertsDegrade, true) {
		degrade(fmt.Sprintf("%d alerts firing", alerts))
	}
	if drifted > 0 && boolOr(cfg.DriftDegrades, true) {
		degrade(fmt.Sprintf("configuration drift on %d members", drifted))
	}
	if driftErrors > 0 && boolOr(cfg.DriftDegrades, true) {
		degrade(fmt.Sprintf("drift check failed on %d members", driftErrors))
	}
	if maint > 0 {
		st.Reasons = append(st.Reasons, fmt.Sprintf("%d members in maintenance", maint))
	}
	return st, nil
}

func preflightError(rep PreflightReport) error {
	for _, c := range rep.Checks {
		if !c.OK && c.Blocking {
			if c.ServerID != "" {
				return fmt.Errorf("preflight %s failed for %s: %s", c.Name, c.ServerID, c.Message)
			}
			return fmt.Errorf("preflight %s failed: %s", c.Name, c.Message)
		}
	}
	return errors.New("preflight failed")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// DefaultRegistry returns a registry with the generic provider.
func DefaultRegistry() *Registry {
	r, err := NewRegistry(Generic{})
	if err != nil {
		panic(err) // static input
	}
	return r
}
