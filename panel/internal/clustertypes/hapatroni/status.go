package hapatroni

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Detail is the type specific status (ClusterPluginService PatroniStatus).
type Detail struct {
	Scope          string
	Leader         string
	Paused         bool
	Members        []Member
	SourceServerID string
}

// Member is one Patroni member.
type Member struct {
	Name     string
	Role     string
	State    string
	Host     string
	Port     uint32
	Timeline uint64
	LagBytes int64
	ServerID string
}

func parseID(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil
	}
	return id
}

// Status implements clustertypes.Provider.
func (p *Provider) Status(ctx context.Context, c clustertypes.Cluster) (clustertypes.Status, error) {
	r, err := p.Report(ctx, c)
	return r.Status, err
}

// Report implements clustertools.Reporter.
func (p *Provider) Report(ctx context.Context, c clustertypes.Cluster) (clustertools.Report, error) {
	now := time.Now()
	if len(c.Members) == 0 {
		return clustertools.Report{Status: clustertypes.Status{State: clustertypes.StateEmpty, Reasons: []string{"cluster has no members"}}, ObservedAt: now}, nil
	}
	cfg, ns, err := p.cluster(c)
	if err != nil {
		return clustertools.Report{}, err
	}
	st, src, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, ns, p.state(cfg))
	if err != nil {
		out := clustertypes.Status{State: clustertypes.StateUnknown, Members: clustertools.MemberStatuses(ns),
			Reasons: []string{"no member answered: " + strings.Join(errs, "; ")}}
		for i := range ns {
			clustertools.Unhealthy(out.Members, i, "status unavailable")
		}
		return clustertools.Report{Status: out, ObservedAt: now}, nil
	}
	return clustertools.Report{Status: MapStatus(cfg, ns, st, p.cfg.Patroni.MaxLagBytes), Detail: MapDetail(ns, st, src), ObservedAt: now}, nil
}

// MapDetail converts the agent state into the detail.
func MapDetail(ns []clustertools.Node, st *agentv1.PatroniClusterState, src clustertools.Node) *Detail {
	byName := clustertools.ByName(ns)
	d := &Detail{Scope: clustertools.Sanitize(st.GetScope(), 128), Leader: clustertools.Sanitize(st.GetLeader(), 128), Paused: st.GetPaused(),
		SourceServerID: src.ServerID.String()}
	for _, m := range st.GetMembers() {
		dm := Member{Name: clustertools.Sanitize(m.GetName(), 128), Role: clustertools.Sanitize(m.GetRole(), 32), State: clustertools.Sanitize(m.GetState(), 32),
			Host: clustertools.Sanitize(m.GetHost(), 253), Port: m.GetPort(), Timeline: uint64(m.GetTimeline()), LagBytes: m.GetLagBytes()}
		if n, ok := byName[strings.ToLower(m.GetName())]; ok {
			dm.ServerID = n.ServerID.String()
		}
		d.Members = append(d.Members, dm)
	}
	return d
}

func isLeaderRole(r string) bool {
	return r == "leader" || r == "standby_leader" || r == "master" || r == "primary"
}

// MapStatus maps the agent state to the common status model.
func MapStatus(cfg Config, ns []clustertools.Node, st *agentv1.PatroniClusterState, maxLag int64) clustertypes.Status {
	out := clustertypes.Status{State: clustertypes.StateHealthy, Members: clustertools.MemberStatuses(ns)}
	if cfg.Scope != "" && cfg.Scope != st.GetScope() {
		clustertools.Degrade(&out, clustertypes.StateCritical, fmt.Sprintf("scope %q differs from the configured %q",
			clustertools.Sanitize(st.GetScope(), 64), cfg.Scope))
	}
	if st.GetLeader() == "" {
		clustertools.Degrade(&out, clustertypes.StateCritical, "no leader")
	}
	if st.GetPaused() {
		clustertools.Degrade(&out, clustertypes.StateDegraded, "maintenance mode (paused): no automatic failover")
	}
	byName := map[string]*agentv1.PatroniMember{}
	bad, lagging := 0, 0
	for _, m := range st.GetMembers() {
		byName[strings.ToLower(m.GetName())] = m
		if !healthyState(m.GetState()) {
			bad++
		}
		if !isLeaderRole(m.GetRole()) && maxLag > 0 && m.GetLagBytes() > maxLag {
			lagging++
		}
	}
	if bad > 0 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d of %d members not running", bad, len(st.GetMembers())))
	}
	if lagging > 0 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d replica(s) lag more than %d bytes", lagging, maxLag))
	}
	replicas := 0
	for _, m := range st.GetMembers() {
		if !isLeaderRole(m.GetRole()) && healthyState(m.GetState()) {
			replicas++
		}
	}
	if st.GetLeader() != "" && replicas == 0 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, "no healthy replica")
	}
	for i, n := range ns {
		m, ok := byName[strings.ToLower(n.Name)]
		switch {
		case !ok:
			clustertools.Unhealthy(out.Members, i, "not a Patroni member")
		case !healthyState(m.GetState()):
			clustertools.Unhealthy(out.Members, i, "postgres "+clustertools.Sanitize(m.GetState(), 32))
		case !isLeaderRole(m.GetRole()) && maxLag > 0 && m.GetLagBytes() > maxLag:
			clustertools.Unhealthy(out.Members, i, fmt.Sprintf("lag %d bytes", m.GetLagBytes()))
		}
	}
	return out
}
