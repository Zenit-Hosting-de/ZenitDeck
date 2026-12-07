package proxmox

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

// Detail is the type specific status (ClusterPluginService PveStatus).
type Detail struct {
	ClusterName       string
	Quorate           bool
	ExpectedVotes     uint32
	TotalVotes        uint32
	Quorum            uint32
	ToleratedFailures uint32
	Nodes             []NodeState
	SourceServerID    string
}

// NodeState is one Proxmox node.
type NodeState struct {
	Name    string
	NodeID  uint32
	Online  bool
	Address string
	Votes   uint32
	// ServerID of the linked member ("" if the node is not a member).
	ServerID string
}

func mustID(s string) uuid.UUID {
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
	st, src, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, ns, p.status)
	if err != nil {
		return clustertools.Report{Status: noAnswer(ns, errs), ObservedAt: now}, nil
	}
	return clustertools.Report{Status: MapStatus(cfg, ns, st), Detail: MapDetail(ns, st, src), ObservedAt: now}, nil
}

// noAnswer is the status when no member could be asked.
func noAnswer(ns []clustertools.Node, errs []string) clustertypes.Status {
	st := clustertypes.Status{State: clustertypes.StateUnknown, Members: clustertools.MemberStatuses(ns)}
	online := 0
	for i, n := range ns {
		if n.Facts.Online {
			online++
		}
		clustertools.Unhealthy(st.Members, i, "status unavailable")
	}
	if online == 0 {
		st.State = clustertypes.StateCritical
		st.Reasons = append(st.Reasons, "no member is online")
	}
	st.Reasons = append(st.Reasons, "no member answered: "+strings.Join(errs, "; "))
	return st
}

// MapDetail converts the agent status into the detail.
func MapDetail(ns []clustertools.Node, st *agentv1.PveClusterStatus, src clustertools.Node) *Detail {
	byName := clustertools.ByName(ns)
	d := &Detail{ClusterName: clustertools.Sanitize(st.GetClusterName(), 64), Quorate: st.GetQuorate(), ExpectedVotes: st.GetExpectedVotes(),
		TotalVotes: st.GetTotalVotes(), Quorum: st.GetQuorum(), ToleratedFailures: st.GetTolerableVoteLoss(), SourceServerID: src.ServerID.String()}
	for _, n := range st.GetNodes() {
		ns := NodeState{Name: clustertools.Sanitize(n.GetName(), 64), NodeID: n.GetNodeId(), Online: n.GetOnline(),
			Address: clustertools.Sanitize(n.GetAddress(), 64), Votes: n.GetVotes()}
		if m, ok := byName[strings.ToLower(n.GetName())]; ok {
			ns.ServerID = m.ServerID.String()
		}
		d.Nodes = append(d.Nodes, ns)
	}
	return d
}

// MapStatus maps the agent status to the common status model:
//   - not clustered or not quorate: critical
//   - nodes offline, no failure tolerance left, members that are no
//     Proxmox node or a different cluster name: degraded
func MapStatus(cfg Config, ns []clustertools.Node, st *agentv1.PveClusterStatus) clustertypes.Status {
	out := clustertypes.Status{State: clustertypes.StateHealthy, Members: clustertools.MemberStatuses(ns)}
	if !st.GetClustered() {
		clustertools.Degrade(&out, clustertypes.StateCritical, "the answering node is not part of a Proxmox VE cluster")
		for i := range ns {
			clustertools.Unhealthy(out.Members, i, "not clustered")
		}
		return out
	}
	if !st.GetQuorate() {
		clustertools.Degrade(&out, clustertypes.StateCritical,
			fmt.Sprintf("cluster is not quorate (%d of %d votes, %d needed)", st.GetTotalVotes(), st.GetExpectedVotes(), st.GetQuorum()))
	}
	if cfg.ClusterName != "" && !strings.EqualFold(cfg.ClusterName, st.GetClusterName()) {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("cluster name %q differs from the configured %q",
			clustertools.Sanitize(st.GetClusterName(), 32), cfg.ClusterName))
	}
	nodes := map[string]*agentv1.PveNode{}
	offline := 0
	for _, n := range st.GetNodes() {
		nodes[strings.ToLower(n.GetName())] = n
		if !n.GetOnline() {
			offline++
		}
	}
	if offline > 0 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d of %d nodes offline", offline, len(st.GetNodes())))
	}
	if st.GetQuorate() && st.GetTolerableVoteLoss() == 0 && len(st.GetNodes()) > 1 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, "no failure tolerance: losing one more vote breaks quorum")
	}
	missing := 0
	for i, n := range ns {
		pn, ok := nodes[strings.ToLower(n.Name)]
		switch {
		case !ok:
			missing++
			clustertools.Unhealthy(out.Members, i, "not a node of the cluster")
		case !pn.GetOnline():
			clustertools.Unhealthy(out.Members, i, "node offline")
		}
	}
	if missing > 0 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d member(s) are not nodes of the cluster", missing))
	}
	return out
}
