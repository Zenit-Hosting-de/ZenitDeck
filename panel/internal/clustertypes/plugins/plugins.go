// Package plugins creates the Phase 3 cluster type providers (proxmox, ceph,
// ha-keepalived, ha-patroni, ha-redis-sentinel), registers them in a
// clustertypes.Registry and exposes the operations of ClusterPluginService
// (panel/internal/clusterpluginsapi) that are not part of
// clustertypes.Provider. Wiring: docs/cluster-plugins.md.
package plugins

import (
	"context"
	"errors"
	"fmt"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/ceph"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/hakeepalived"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/hapatroni"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/haredis"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/proxmox"
)

// Types are the plugin cluster types.
var Types = []string{proxmox.Type, ceph.Type, hakeepalived.Type, hapatroni.Type, haredis.Type}

// Providers holds the plugin providers.
type Providers struct {
	Proxmox    *proxmox.Provider
	Ceph       *ceph.Provider
	Keepalived *hakeepalived.Provider
	Patroni    *hapatroni.Provider
	Redis      *haredis.Provider
}

// New creates all providers.
func New(cfg clustertools.Config, agent clustertools.Agent) (*Providers, error) {
	var (
		p   Providers
		err error
	)
	if p.Proxmox, err = proxmox.New(cfg, agent); err != nil {
		return nil, err
	}
	if p.Ceph, err = ceph.New(cfg, agent); err != nil {
		return nil, err
	}
	if p.Keepalived, err = hakeepalived.New(cfg, agent); err != nil {
		return nil, err
	}
	if p.Patroni, err = hapatroni.New(cfg, agent); err != nil {
		return nil, err
	}
	if p.Redis, err = haredis.New(cfg, agent); err != nil {
		return nil, err
	}
	return &p, nil
}

// All returns the providers in a stable order.
func (p *Providers) All() []clustertools.Reporter {
	return []clustertools.Reporter{p.Proxmox, p.Ceph, p.Keepalived, p.Patroni, p.Redis}
}

// Register adds all providers to the registry.
func (p *Providers) Register(r *clustertypes.Registry) error {
	for _, pr := range p.All() {
		if err := r.Register(pr); err != nil {
			return fmt.Errorf("register %s: %w", pr.Type(), err)
		}
	}
	return nil
}

// Reporter returns the provider of a plugin type.
func (p *Providers) Reporter(typ string) (clustertools.Reporter, bool) {
	for _, pr := range p.All() {
		if pr.Type() == typ {
			return pr, true
		}
	}
	return nil, false
}

// ErrNotPlugin is returned by Report for cluster types without a plugin.
var ErrNotPlugin = errors.New("the cluster type has no plugin status")

// Report returns the plugin status of a cluster (ErrNotPlugin for other types).
func (p *Providers) Report(ctx context.Context, c clustertypes.Cluster) (clustertools.Report, error) {
	r, ok := p.Reporter(c.Type)
	if !ok {
		return clustertools.Report{}, ErrNotPlugin
	}
	return r.Report(ctx, c)
}

// CephOsd runs an OSD operation (out, in, purge).
func (p *Providers) CephOsd(ctx context.Context, c clustertypes.Cluster, id uint32, op ceph.OsdOp, meta clustertools.RunMeta) (ceph.OsdResult, error) {
	return p.Ceph.OsdAction(ctx, c, id, op, meta)
}

// PatroniSwitchover runs a switchover or failover.
func (p *Providers) PatroniSwitchover(ctx context.Context, c clustertypes.Cluster, candidate string, failover bool, meta clustertools.RunMeta) (hapatroni.SwitchoverResult, error) {
	return p.Patroni.Switchover(ctx, c, candidate, failover, meta)
}

// RedisFailover forces a Sentinel failover.
func (p *Providers) RedisFailover(ctx context.Context, c clustertypes.Cluster, master string, meta clustertools.RunMeta) (haredis.FailoverResult, error) {
	return p.Redis.Failover(ctx, c, master, meta)
}

// MemberOp is a membership change executed through a plan.
type MemberOp string

// Membership operations of BuildMembers.
const (
	MemberJoin   MemberOp = "join"
	MemberRemove MemberOp = "remove"
)

// memberPlanner is implemented by every plugin provider.
type memberPlanner interface {
	BuildJoin(ctx context.Context, c clustertypes.Cluster, add []clustertypes.Member) (clustertools.Plan, error)
	BuildRemove(ctx context.Context, c clustertypes.Cluster, remove []clustertypes.Member) (clustertools.Plan, error)
}

var (
	_ memberPlanner = (*proxmox.Provider)(nil)
	_ memberPlanner = (*ceph.Provider)(nil)
	_ memberPlanner = (*hakeepalived.Provider)(nil)
	_ memberPlanner = (*hapatroni.Provider)(nil)
	_ memberPlanner = (*haredis.Provider)(nil)
)

// BuildMembers returns the neutral plan that joins members to a plugin
// cluster or removes them (ErrNotPlugin for other cluster types). The plan
// runs with clustertools.Executor.
func (p *Providers) BuildMembers(ctx context.Context, c clustertypes.Cluster, op MemberOp, members []clustertypes.Member) (clustertools.Plan, error) {
	r, ok := p.Reporter(c.Type)
	if !ok {
		return clustertools.Plan{}, ErrNotPlugin
	}
	mp, ok := r.(memberPlanner)
	if !ok {
		return clustertools.Plan{}, ErrNotPlugin
	}
	switch op {
	case MemberJoin:
		return mp.BuildJoin(ctx, c, members)
	case MemberRemove:
		return mp.BuildRemove(ctx, c, members)
	}
	return clustertools.Plan{}, fmt.Errorf("%w: unknown membership operation %q", clustertools.ErrInvalid, op)
}
