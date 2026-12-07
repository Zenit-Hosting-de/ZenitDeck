package kubedist

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
)

// Preflight check names (panel side; agent side names come from the agent).
const (
	CheckControlPlaneCount = "control_plane_count"
	CheckEtcdQuorum        = "etcd_quorum"
	CheckClusterSize       = "cluster_size"
	CheckAgentOnline       = "agent_online"
	CheckMaintenance       = "maintenance"
	CheckOS                = "os_supported"
	CheckArch              = "arch_supported"
	CheckResources         = "resources"
	CheckMembership        = "kubernetes_membership"
	CheckAgentPreflight    = "agent_preflight"
)

// maxAgentChecks bounds the checks taken from one agent answer.
const maxAgentChecks = 32

// Preflight implements clustertypes.Provider (ARCHITECTURE 8.1 step 2): panel
// side checks plus KubernetesAction.Preflight on every reachable member,
// aggregated into one report. Invalid input (configuration, members) is an
// error; failed checks are reported, not returned as error.
func (p *Provider) Preflight(ctx context.Context, spec clustertypes.Spec, members []clustertypes.Member) (clustertypes.PreflightReport, error) {
	if err := p.checkType(spec.Type); err != nil {
		return clustertypes.PreflightReport{}, err
	}
	cfg, err := p.Config(spec.Config, false)
	if err != nil {
		return clustertypes.PreflightReport{}, err
	}
	nodes, err := NodesFromMembers(members)
	if err != nil {
		return clustertypes.PreflightReport{}, err
	}
	return p.PreflightNodes(ctx, cfg, members, nodes, 0), nil
}

// PreflightNodes runs the checks for nodes (from NodesFromMembers(members),
// same order). existingCPs is the number of control-plane servers already in
// the cluster (join), 0 for a new cluster.
func (p *Provider) PreflightNodes(ctx context.Context, cfg ClusterConfig, members []clustertypes.Member, nodes []Node, existingCPs int) clustertypes.PreflightReport {
	var r clustertypes.PreflightReport
	add := func(c clustertypes.PreflightCheck) { r.Checks = append(r.Checks, c) }
	cps, _ := split(nodes)
	if existingCPs == 0 {
		add(clustertypes.PreflightCheck{Name: CheckControlPlaneCount, OK: len(cps) > 0, Blocking: true,
			Message: fmt.Sprintf("%d control-plane server(s)", len(cps))})
	}
	total := existingCPs + len(cps)
	add(clustertypes.PreflightCheck{Name: CheckEtcdQuorum, OK: total <= 1 || total%2 == 1,
		Message: fmt.Sprintf("%d control-plane server(s); an odd number is recommended", total)})
	add(clustertypes.PreflightCheck{Name: CheckClusterSize, OK: len(nodes) <= p.opts.MaxNodes, Blocking: true,
		Message: fmt.Sprintf("%d of at most %d nodes", len(nodes), p.opts.MaxNodes)})

	var memberships map[uuid.UUID]uuid.UUID
	var memErr error
	if p.d.Memberships != nil {
		ids := make([]uuid.UUID, len(nodes))
		for i, n := range nodes {
			ids[i] = n.ServerID
		}
		memberships, memErr = p.d.Memberships.ServerMemberships(ctx, ids)
	}

	agentChecks := p.agentPreflight(ctx, cfg, nodes)
	for i, n := range nodes {
		f := members[i].Facts
		sid := n.ServerID.String()
		online := f.Online && p.d.Agent.Connected(n.ServerID)
		add(clustertypes.PreflightCheck{Name: CheckAgentOnline, ServerID: sid, OK: online, Blocking: true,
			Message: map[bool]string{true: "agent connected", false: "agent not connected"}[online]})
		add(clustertypes.PreflightCheck{Name: CheckMaintenance, ServerID: sid, OK: !f.InMaintenance,
			Message: map[bool]string{true: "server is in maintenance", false: "not in maintenance"}[f.InMaintenance]})
		add(p.osCheck(sid, f))
		add(p.archCheck(sid, f))
		add(p.resourceCheck(sid, n.Role, f))
		switch {
		case memErr != nil:
			add(clustertypes.PreflightCheck{Name: CheckMembership, ServerID: sid, OK: false, Blocking: true,
				Message: "memberships could not be checked"})
		case memberships != nil:
			_, member := memberships[n.ServerID]
			add(clustertypes.PreflightCheck{Name: CheckMembership, ServerID: sid, OK: !member, Blocking: true,
				Message: map[bool]string{true: "server is already a Kubernetes node", false: "server is not a Kubernetes node"}[member]})
		}
		r.Checks = append(r.Checks, agentChecks[i]...)
	}
	return r
}

func (p *Provider) osCheck(sid string, f clustertypes.ServerFacts) clustertypes.PreflightCheck {
	c := clustertypes.PreflightCheck{Name: CheckOS, ServerID: sid, OK: true, Blocking: true}
	osid := strings.ToLower(f.OS)
	switch {
	case len(p.opts.SupportedOS) == 0:
		c.Message = "no OS restriction configured"
	case osid == "":
		c.OK, c.Message = false, "operating system unknown (no inventory yet)"
	case !slices.Contains(p.opts.SupportedOS, osid):
		c.OK, c.Message = false, fmt.Sprintf("%s is not supported (supported: %s)", truncate(f.OS, 32), strings.Join(p.opts.SupportedOS, ", "))
	default:
		c.Message = truncate(f.OS, 32) + " is supported"
	}
	return c
}

// archAliases maps kernel architecture names to Go/Kubernetes names.
var archAliases = map[string]string{"x86_64": "amd64", "aarch64": "arm64"}

func (p *Provider) archCheck(sid string, f clustertypes.ServerFacts) clustertypes.PreflightCheck {
	c := clustertypes.PreflightCheck{Name: CheckArch, ServerID: sid, OK: true, Blocking: true}
	arch := strings.ToLower(f.Arch)
	if a, ok := archAliases[arch]; ok {
		arch = a
	}
	switch {
	case len(p.opts.SupportedArch) == 0:
		c.Message = "no architecture restriction configured"
	case arch == "":
		c.OK, c.Message = false, "architecture unknown (no inventory yet)"
	case !slices.Contains(p.opts.SupportedArch, arch):
		c.OK, c.Message = false, fmt.Sprintf("%s is not supported", truncate(f.Arch, 16))
	default:
		c.Message = arch
	}
	return c
}

func (p *Provider) resourceCheck(sid, role string, f clustertypes.ServerFacts) clustertypes.PreflightCheck {
	minCPU, minMiB := p.opts.MinWorkerCPU, p.opts.MinWorkerMemoryMiB
	if role == RoleControlPlane {
		minCPU, minMiB = p.opts.MinControlPlaneCPU, p.opts.MinControlPlaneMemoryMiB
	}
	mib := int(f.MemoryBytes >> 20)
	ok := f.CPUCount >= minCPU && mib >= minMiB
	return clustertypes.PreflightCheck{Name: CheckResources, ServerID: sid, OK: ok, Blocking: role == RoleControlPlane,
		Message: fmt.Sprintf("%d CPU / %d MiB (minimum for %s: %d CPU / %d MiB)", f.CPUCount, mib, role, minCPU, minMiB)}
}

// agentPreflight runs OpPreflight on all connected nodes in parallel
// (bounded). The result is indexed like nodes.
func (p *Provider) agentPreflight(ctx context.Context, cfg ClusterConfig, nodes []Node) [][]clustertypes.PreflightCheck {
	out := make([][]clustertypes.PreflightCheck, len(nodes))
	sem := make(chan struct{}, p.opts.PreflightConcurrency)
	var wg sync.WaitGroup
	for i, n := range nodes {
		if !p.d.Agent.Connected(n.ServerID) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = p.agentPreflightOne(ctx, cfg, n)
		}()
	}
	wg.Wait()
	return out
}

func (p *Provider) agentPreflightOne(ctx context.Context, cfg ClusterConfig, n Node) []clustertypes.PreflightCheck {
	sid := n.ServerID.String()
	op := NodeOp{Kind: OpPreflight, Distribution: p.dist.Name, Version: cfg.Version, Role: n.Role, NodeName: n.NodeName,
		Ports: p.dist.Ports(n.Role)}
	if err := op.Validate(); err != nil {
		return []clustertypes.PreflightCheck{{Name: CheckAgentPreflight, ServerID: sid, Blocking: true, Message: err.Error()}}
	}
	cctx, cancel := context.WithTimeout(ctx, p.opts.PreflightTimeout)
	defer cancel()
	res, err := p.d.Agent.Run(cctx, n.ServerID, op, RunMeta{})
	if err != nil {
		return []clustertypes.PreflightCheck{{Name: CheckAgentPreflight, ServerID: sid, Blocking: true,
			Message: "agent preflight failed: " + sanitizeText(err.Error(), 200)}}
	}
	if len(res.Preflight) == 0 {
		return []clustertypes.PreflightCheck{{Name: CheckAgentPreflight, ServerID: sid, Blocking: true,
			Message: "agent returned no preflight checks"}}
	}
	checks := make([]clustertypes.PreflightCheck, 0, min(len(res.Preflight), maxAgentChecks))
	// The agent decides the severity: FAILED blocks, WARNING does not.
	for _, it := range res.Preflight[:min(len(res.Preflight), maxAgentChecks)] {
		checks = append(checks, clustertypes.PreflightCheck{Name: "agent." + sanitizeText(it.Name, 48), ServerID: sid,
			OK: it.Status == CheckStatusOK, Blocking: it.Status != CheckStatusOK && it.Status != CheckStatusWarning,
			Message: sanitizeText(it.Message, 300)})
	}
	return checks
}
