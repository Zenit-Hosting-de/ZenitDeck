package haredis

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Detail is the type specific status (ClusterPluginService RedisSentinelStatus).
type Detail struct {
	Masters        []Master
	Sentinels      []Sentinel
	SourceServerID string
}

// Master is one monitored master (as seen by the first answering sentinel).
type Master struct {
	Name              string
	IP                string
	Port              uint32
	Flags             []string
	NumReplicas       uint32
	NumOtherSentinels uint32
	Quorum            uint32
	QuorumOK          bool
	QuorumMessage     string
	OK                bool
	SeenBySentinels   uint32
}

// Sentinel is one sentinel member.
type Sentinel struct {
	ServerID   string
	ServerName string
	Reachable  bool
	Error      string
	Masters    uint32
}

func parseID(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil
	}
	return id
}

// Observation is the result of RedisSentinelStatus on one sentinel.
type Observation struct {
	State *agentv1.RedisSentinelState
	Err   error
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
	obs := make([]Observation, len(ns))
	clustertools.ForEach(len(ns), p.cfg.Concurrency, func(i int) {
		if ns[i].HasRole(RoleSentinel) {
			obs[i].State, obs[i].Err = p.state(ctx, ns[i])
		}
	})
	st, d := Map(cfg, ns, obs, p.cfg.Redis.MinSentinels)
	return clustertools.Report{Status: st, Detail: d, ObservedAt: now}, nil
}

func flagSet(flags []string, f string) bool { return slices.Contains(flags, f) }

// masterOK: no down/disconnected flag and quorum reachable.
func masterOK(m *agentv1.RedisSentinelMaster) bool {
	f := m.GetFlags()
	return !flagSet(f, "s_down") && !flagSet(f, "o_down") && !flagSet(f, "disconnected") && m.GetQuorumOk()
}

// Map maps the observations (one per member; members without role sentinel
// have neither State nor Err) to the common status and the detail.
func Map(cfg Config, ns []clustertools.Node, obs []Observation, minSentinels int) (clustertypes.Status, *Detail) {
	out := clustertypes.Status{State: clustertypes.StateHealthy, Members: clustertools.MemberStatuses(ns)}
	d := &Detail{}
	var first *agentv1.RedisSentinelState
	seen := map[string]uint32{}
	addrs := map[string]map[string]bool{}
	total, reachable := 0, 0
	for i, n := range ns {
		if !n.HasRole(RoleSentinel) {
			if !n.Facts.Online {
				clustertools.Unhealthy(out.Members, i, "offline")
			}
			continue
		}
		total++
		s := Sentinel{ServerID: n.ServerID.String(), ServerName: n.ServerName}
		o := obs[i]
		if o.Err != nil || o.State == nil {
			if o.Err != nil {
				s.Error = clustertools.Sanitize(o.Err.Error(), 200)
			}
			clustertools.Unhealthy(out.Members, i, "sentinel unreachable")
			d.Sentinels = append(d.Sentinels, s)
			continue
		}
		reachable++
		s.Reachable = true
		s.Masters = uint32(len(o.State.GetMasters()))
		if first == nil {
			first = o.State
			d.SourceServerID = n.ServerID.String()
		}
		for _, m := range o.State.GetMasters() {
			seen[m.GetName()]++
			if addrs[m.GetName()] == nil {
				addrs[m.GetName()] = map[string]bool{}
			}
			addrs[m.GetName()][fmt.Sprintf("%s:%d", m.GetIp(), m.GetPort())] = true
		}
		for _, want := range cfg.Masters {
			if !slices.ContainsFunc(o.State.GetMasters(), func(m *agentv1.RedisSentinelMaster) bool { return m.GetName() == want }) {
				clustertools.Unhealthy(out.Members, i, "does not monitor "+want)
			}
		}
		d.Sentinels = append(d.Sentinels, s)
	}
	if total == 0 {
		clustertools.Degrade(&out, clustertypes.StateUnknown, "no member with role sentinel")
		return out, d
	}
	if first == nil {
		clustertools.Degrade(&out, clustertypes.StateUnknown, "no sentinel answered")
		return out, d
	}
	if reachable < total {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d of %d sentinels unreachable", total-reachable, total))
	}
	if reachable < minSentinels {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("only %d sentinel(s) reachable, %d recommended", reachable, minSentinels))
	}
	for _, m := range first.GetMasters() {
		name := clustertools.Sanitize(m.GetName(), 64)
		dm := Master{Name: name, IP: clustertools.Sanitize(m.GetIp(), 64), Port: m.GetPort(), NumReplicas: m.GetNumReplicas(),
			NumOtherSentinels: m.GetNumOtherSentinels(), Quorum: m.GetQuorum(), QuorumOK: m.GetQuorumOk(),
			QuorumMessage: clustertools.Sanitize(m.GetQuorumMessage(), 200), OK: masterOK(m), SeenBySentinels: seen[m.GetName()]}
		for _, f := range m.GetFlags() {
			dm.Flags = append(dm.Flags, clustertools.Sanitize(f, 32))
		}
		d.Masters = append(d.Masters, dm)
		switch {
		case flagSet(m.GetFlags(), "o_down"):
			clustertools.Degrade(&out, clustertypes.StateCritical, fmt.Sprintf("master %s is objectively down", name))
		case flagSet(m.GetFlags(), "s_down") || flagSet(m.GetFlags(), "disconnected"):
			clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("master %s is subjectively down", name))
		}
		if !m.GetQuorumOk() {
			clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("master %s: sentinel quorum not reachable", name))
		}
		if m.GetNumReplicas() == 0 {
			clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("master %s has no replica", name))
		}
		if len(addrs[m.GetName()]) > 1 {
			clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("sentinels disagree about the address of master %s", name))
		}
	}
	for _, want := range cfg.Masters {
		if seen[want] == 0 {
			clustertools.Degrade(&out, clustertypes.StateCritical, fmt.Sprintf("master %s is not monitored", want))
		}
	}
	return out, d
}
