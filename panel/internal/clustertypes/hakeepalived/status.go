package hakeepalived

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Detail is the type specific status (ClusterPluginService KeepalivedStatus).
type Detail struct {
	VIPs    []VIP
	Members []MemberState
}

// VIP is one virtual address and its holders.
type VIP struct {
	Instance        string
	VirtualRouterID uint32
	Interface       string
	Address         string
	Holders         []string // server ids
}

// MemberState is the keepalived state of one member.
type MemberState struct {
	ServerID      string
	ServerName    string
	Reachable     bool
	ServiceActive bool
	Priority      uint32
	HeldVIPs      []string
	Error         string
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

// Observation is the result of KeepalivedStatus on one member (State nil if
// Err is set).
type Observation struct {
	State *agentv1.KeepalivedState
	Err   error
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
	obs := make([]Observation, len(ns))
	clustertools.ForEach(len(ns), p.cfg.Concurrency, func(i int) {
		obs[i].State, obs[i].Err = p.state(ctx, ns[i])
	})
	st, d := Map(cfg, ns, obs)
	return clustertools.Report{Status: st, Detail: d, ObservedAt: now}, nil
}

// addr strips the prefix length of an address.
func addr(s string) string {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i]
	}
	return s
}

// Map maps the observations to the common status and the detail:
//   - a VIP held by no member or by several members (split brain): critical
//   - no member answered: unknown
//   - unreachable members, inactive unit, FAULT instances, no standby: degraded
func Map(cfg Config, ns []clustertools.Node, obs []Observation) (clustertypes.Status, *Detail) {
	out := clustertypes.Status{State: clustertypes.StateHealthy, Members: clustertools.MemberStatuses(ns)}
	prio := Priorities(cfg, ns)
	d := &Detail{}
	holders := map[string][]string{} // address -> server ids
	answered, healthy := 0, 0
	for i, n := range ns {
		id := n.ServerID.String()
		ms := MemberState{ServerID: id, ServerName: n.ServerName, Priority: uint32(prio[id])}
		o := obs[i]
		switch {
		case o.Err != nil:
			ms.Error = clustertools.Sanitize(o.Err.Error(), 200)
			clustertools.Unhealthy(out.Members, i, "unreachable: "+ms.Error)
		case !o.State.GetInstalled():
			ms.Reachable = true
			clustertools.Unhealthy(out.Members, i, "keepalived not installed")
		default:
			answered++
			ms.Reachable = true
			ms.ServiceActive = o.State.GetActiveState() == "active"
			if !ms.ServiceActive {
				clustertools.Unhealthy(out.Members, i, "keepalived "+clustertools.Sanitize(o.State.GetActiveState(), 32))
			}
			if !o.State.GetManaged() {
				out.Members[i].Reasons = append(out.Members[i].Reasons, "configuration changed outside ZenitDeck")
			}
			for _, in := range o.State.GetInstances() {
				if in.GetObservedState() == "FAULT" {
					clustertools.Unhealthy(out.Members, i, fmt.Sprintf("instance %s FAULT", clustertools.Sanitize(in.GetName(), 32)))
				}
				for _, a := range in.GetPresentAddresses() {
					k := addr(a)
					if !slices.Contains(holders[k], id) {
						holders[k] = append(holders[k], id)
						ms.HeldVIPs = append(ms.HeldVIPs, clustertools.Sanitize(a, 64))
					}
				}
			}
		}
		if out.Members[i].Healthy {
			healthy++
		}
		d.Members = append(d.Members, ms)
	}
	for _, in := range cfg.Instances {
		for _, v := range in.VirtualIPAddresses {
			vip := VIP{Instance: in.Name, VirtualRouterID: uint32(in.VirtualRouterID), Interface: in.Interface, Address: v,
				Holders: slices.Clone(holders[addr(v)])}
			d.VIPs = append(d.VIPs, vip)
			switch {
			case answered == 0:
			case len(vip.Holders) == 0:
				clustertools.Degrade(&out, clustertypes.StateCritical, fmt.Sprintf("virtual IP %s is not held by any member", v))
			case len(vip.Holders) > 1:
				clustertools.Degrade(&out, clustertypes.StateCritical, fmt.Sprintf("virtual IP %s is held by %d members (split brain)", v, len(vip.Holders)))
			}
		}
	}
	if answered == 0 {
		clustertools.Degrade(&out, clustertypes.StateUnknown, "no member answered")
		return out, d
	}
	if unhealthy := len(ns) - healthy; unhealthy > 0 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d of %d members unhealthy", unhealthy, len(ns)))
	}
	if healthy < 2 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, "no healthy standby member")
	}
	return out, d
}
