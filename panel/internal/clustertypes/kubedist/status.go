package kubedist

import (
	"context"
	"fmt"
	"sync"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

// Status implements clustertypes.Provider: OpNodeStatus on every member with
// a connected agent (bounded parallelism). A member is healthy when its node
// is Ready (LocalStatus.Ready). healthy = all members healthy; degraded =
// some member unhealthy or unreachable; critical = no control-plane member
// healthy.
func (p *Provider) Status(ctx context.Context, c clustertypes.Cluster) (clustertypes.Status, error) {
	if len(c.Members) == 0 {
		return clustertypes.Status{State: clustertypes.StateEmpty}, nil
	}
	_, nodes, err := p.clusterNodes(c, false)
	if err != nil {
		return clustertypes.Status{}, err
	}
	members := make([]clustertypes.MemberStatus, len(nodes))
	sem := make(chan struct{}, p.opts.PreflightConcurrency)
	var wg sync.WaitGroup
	for i, n := range nodes {
		members[i] = clustertypes.MemberStatus{ServerID: n.ServerID.String()}
		if !p.d.Agent.Connected(n.ServerID) {
			members[i].Reasons = []string{"agent not connected"}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, p.opts.StatusTimeout)
			defer cancel()
			res, err := p.d.Agent.Run(cctx, n.ServerID, NodeOp{Kind: OpNodeStatus, Distribution: p.dist.Name}, RunMeta{})
			switch {
			case err != nil:
				members[i].Reasons = []string{"node status failed: " + sanitizeText(err.Error(), 200)}
			case res.Status == nil || !res.Status.Installed:
				members[i].Reasons = []string{p.dist.Name + " not installed"}
			case !res.Status.Ready(n.Role):
				r := "unit " + sanitizeText(res.Status.UnitState, 32)
				if n.Role == RoleControlPlane && !res.Status.APIReady {
					r += ", API server not ready"
				}
				members[i].Reasons = []string{r}
			default:
				members[i].Healthy = true
			}
		}()
	}
	wg.Wait()
	st := clustertypes.Status{State: clustertypes.StateHealthy, Members: members}
	cpHealthy, unhealthy := 0, 0
	for i, n := range nodes {
		switch {
		case !members[i].Healthy:
			unhealthy++
		case n.Role == RoleControlPlane:
			cpHealthy++
		}
	}
	if unhealthy > 0 {
		st.State = clustertypes.StateDegraded
		st.Reasons = append(st.Reasons, fmt.Sprintf("%d of %d node(s) not Ready", unhealthy, len(nodes)))
	}
	if cpHealthy == 0 {
		st.State = clustertypes.StateCritical
		st.Reasons = append(st.Reasons, "no control-plane node Ready")
	}
	return st, nil
}
