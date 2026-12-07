package ceph

import (
	"context"
	"fmt"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// OsdOp is an operation on one OSD (ClusterPluginService.CephOsdAction).
type OsdOp string

// OSD operations.
const (
	OsdOut   OsdOp = "out"
	OsdIn    OsdOp = "in"
	OsdPurge OsdOp = "purge"
)

// OsdResult is the outcome of an OSD operation.
type OsdResult struct {
	OSD OSD
	// ServerID is the member the action ran on.
	ServerID string
	Output   string
}

// findOSD reads the OSD tree on the first answering admin member.
func (p *Provider) findOSD(ctx context.Context, ns []clustertools.Node, id uint32) (*agentv1.CephOsd, clustertools.Node, error) {
	tree, src, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, adminFirst(ns), p.osdTree)
	if err != nil {
		return nil, src, fmt.Errorf("%w: cannot read the OSD tree (%s)", clustertools.ErrPrecondition, strings.Join(errs, "; "))
	}
	for _, o := range tree.GetOsds() {
		if o.GetId() == id {
			return o, src, nil
		}
	}
	return nil, src, fmt.Errorf("%w: %s does not exist", clustertools.ErrNotFound, osdName(id))
}

// OsdAction marks an OSD out or in, or purges it. Purge requires the OSD to
// be out and "safe-to-destroy"; the daemon is stopped on its host (which must
// be a connected member unless the OSD is already down). The caller checks
// the confirmation and the second factor (SECURITY.md 4.6); the agent checks
// the safety again.
func (p *Provider) OsdAction(ctx context.Context, c clustertypes.Cluster, id uint32, op OsdOp, meta clustertools.RunMeta) (OsdResult, error) {
	_, ns, err := p.cluster(c)
	if err != nil {
		return OsdResult{}, err
	}
	if int64(id) > int64(p.cfg.Ceph.MaxOSDID) {
		return OsdResult{}, fmt.Errorf("%w: osd id out of range", clustertools.ErrInvalid)
	}
	o, src, err := p.findOSD(ctx, ns, id)
	if err != nil {
		return OsdResult{}, err
	}
	d := MapDetail(ns, &agentv1.CephClusterStatus{}, &agentv1.CephOsdTree{Osds: []*agentv1.CephOsd{o}}, src)
	res := OsdResult{OSD: d.OSDs[0], ServerID: src.ServerID.String()}
	var a *agentv1.ClusterToolAction
	target := src
	switch op {
	case OsdOut:
		if !o.GetIn() {
			return res, fmt.Errorf("%w: %s is already out", clustertools.ErrPrecondition, osdName(id))
		}
		a = &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdOut{CephOsdOut: &agentv1.CephOsdOut{Id: id}}}
	case OsdIn:
		if o.GetIn() {
			return res, fmt.Errorf("%w: %s is already in", clustertools.ErrPrecondition, osdName(id))
		}
		a = &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdIn{CephOsdIn: &agentv1.CephOsdIn{Id: id}}}
	case OsdPurge:
		if o.GetIn() {
			return res, fmt.Errorf("%w: mark %s out first and wait until the data has been moved", clustertools.ErrPrecondition, osdName(id))
		}
		sres, err := p.run.Status(ctx, src.ServerID, &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdSafeToDestroy{
			CephOsdSafeToDestroy: &agentv1.CephOsdSafeToDestroy{Id: id}}})
		if err != nil {
			return res, fmt.Errorf("%w: safe-to-destroy check failed: %s", clustertools.ErrPrecondition, clustertools.Sanitize(err.Error(), 200))
		}
		if !sres.GetCephOsdSafety().GetSafeToDestroy() {
			return res, fmt.Errorf("%w: %s is not safe to destroy yet: %s", clustertools.ErrPrecondition, osdName(id),
				clustertools.Sanitize(sres.GetCephOsdSafety().GetReason(), 200))
		}
		purge := &agentv1.CephOsdPurge{Id: id, Confirm: osdName(id)}
		host, ok := clustertools.ByName(ns)[strings.ToLower(o.GetHost())]
		switch {
		case ok && p.run.Agent.Connected(host.ServerID):
			target, purge.StopDaemon = host, true
		case o.GetStatus() == "up":
			return res, fmt.Errorf("%w: %s is still up and its host %q is not a connected member; stop the daemon first",
				clustertools.ErrPrecondition, osdName(id), clustertools.Sanitize(o.GetHost(), 64))
		}
		a = &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: purge}}
	default:
		return res, fmt.Errorf("%w: unknown OSD operation", clustertools.ErrInvalid)
	}
	timeout := p.cfg.ActionTimeout
	if op == OsdPurge {
		timeout = p.cfg.Ceph.PurgeTimeout
	}
	r, err := p.run.Tool(ctx, target.ServerID, a, timeout, meta)
	res.ServerID = target.ServerID.String()
	if err != nil {
		return res, err
	}
	res.Output = clustertools.Sanitize(r.GetClusterToolCommand().GetOutput(), 2000)
	return res, nil
}
