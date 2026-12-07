package ceph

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

// Detail is the type specific status (ClusterPluginService CephStatus).
type Detail struct {
	FSID        string
	Health      string
	Checks      []HealthCheck
	Mons        uint32
	QuorumNames []string
	OSDsTotal   uint32
	OSDsUp      uint32
	OSDsIn      uint32
	PGsTotal    uint64
	PGStates    []PGState
	BytesUsed   uint64
	BytesAvail  uint64
	BytesTotal  uint64
	OSDs        []OSD
	// OSDTreeError is set when the OSD tree could not be read.
	OSDTreeError   string
	SourceServerID string
}

// HealthCheck is one Ceph health check.
type HealthCheck struct {
	Code, Severity, Summary string
}

// PGState counts PGs in a state.
type PGState struct {
	State string
	Count uint64
}

// OSD is one OSD.
type OSD struct {
	ID          uint32
	Name        string
	Host        string
	Up          bool
	In          bool
	Reweight    float64
	CrushWeight float64
	DeviceClass string
	// ServerID of the member hosting the OSD ("" if unknown).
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
	st, src, errs, err := clustertools.FirstAnswer(ctx, p.run.Agent, adminFirst(ns), p.cephStatus)
	if err != nil {
		out := clustertypes.Status{State: clustertypes.StateUnknown, Members: clustertools.MemberStatuses(ns),
			Reasons: []string{"no member answered: " + strings.Join(errs, "; ")}}
		for i := range ns {
			clustertools.Unhealthy(out.Members, i, "status unavailable")
		}
		return clustertools.Report{Status: out, ObservedAt: now}, nil
	}
	tree, terr := p.osdTree(ctx, src)
	d := MapDetail(ns, st, tree, src)
	if terr != nil {
		d.OSDTreeError = clustertools.Sanitize(terr.Error(), 200)
	}
	return clustertools.Report{Status: MapStatus(cfg, ns, st, tree), Detail: d, ObservedAt: now}, nil
}

// MapDetail converts the agent results into the detail (tree may be nil).
func MapDetail(ns []clustertools.Node, st *agentv1.CephClusterStatus, tree *agentv1.CephOsdTree, src clustertools.Node) *Detail {
	d := &Detail{FSID: clustertools.Sanitize(st.GetFsid(), 40), Health: clustertools.Sanitize(st.GetHealth(), 16), Mons: st.GetNumMons(),
		OSDsTotal: st.GetNumOsds(), OSDsUp: st.GetNumUpOsds(), OSDsIn: st.GetNumInOsds(), PGsTotal: uint64(st.GetNumPgs()),
		BytesUsed: st.GetBytesUsed(), BytesAvail: st.GetBytesAvail(), BytesTotal: st.GetBytesTotal(), SourceServerID: src.ServerID.String()}
	for _, q := range st.GetQuorumNames() {
		d.QuorumNames = append(d.QuorumNames, clustertools.Sanitize(q, 64))
	}
	for _, c := range st.GetChecks() {
		if c.GetMuted() {
			continue
		}
		d.Checks = append(d.Checks, HealthCheck{Code: clustertools.Sanitize(c.GetCode(), 64), Severity: clustertools.Sanitize(c.GetSeverity(), 16),
			Summary: clustertools.Sanitize(c.GetSummary(), 300)})
	}
	for _, s := range st.GetPgStates() {
		d.PGStates = append(d.PGStates, PGState{State: clustertools.Sanitize(s.GetState(), 128), Count: uint64(s.GetCount())})
	}
	byName := clustertools.ByName(ns)
	for _, o := range tree.GetOsds() {
		osd := OSD{ID: o.GetId(), Name: osdName(o.GetId()), Host: clustertools.Sanitize(o.GetHost(), 64), Up: o.GetStatus() == "up",
			In: o.GetIn(), Reweight: o.GetReweight(), CrushWeight: o.GetCrushWeight(), DeviceClass: clustertools.Sanitize(o.GetDeviceClass(), 32)}
		if n, ok := byName[strings.ToLower(o.GetHost())]; ok {
			osd.ServerID = n.ServerID.String()
		}
		d.OSDs = append(d.OSDs, osd)
	}
	slices.SortFunc(d.OSDs, func(a, b OSD) int { return int(a.ID) - int(b.ID) })
	return d
}

// MapStatus maps the agent results to the common status model:
//   - HEALTH_ERR: critical; HEALTH_WARN: degraded (checks as reasons)
//   - no mgr, monitors out of quorum, OSDs down, other fsid: degraded
//   - member unhealthy: offline, an OSD on it down, monitor not in quorum
func MapStatus(cfg Config, ns []clustertools.Node, st *agentv1.CephClusterStatus, tree *agentv1.CephOsdTree) clustertypes.Status {
	out := clustertypes.Status{State: clustertypes.StateHealthy, Members: clustertools.MemberStatuses(ns)}
	switch st.GetHealth() {
	case "HEALTH_OK":
	case "HEALTH_WARN":
		clustertools.Degrade(&out, clustertypes.StateDegraded, "HEALTH_WARN")
	case "HEALTH_ERR":
		clustertools.Degrade(&out, clustertypes.StateCritical, "HEALTH_ERR")
	default:
		clustertools.Degrade(&out, clustertypes.StateDegraded, "unknown health "+clustertools.Sanitize(st.GetHealth(), 16))
	}
	for _, c := range st.GetChecks() {
		if !c.GetMuted() {
			out.Reasons = append(out.Reasons, clustertools.Sanitize(c.GetCode()+": "+c.GetSummary(), 300))
		}
	}
	if cfg.FSID != "" && !strings.EqualFold(cfg.FSID, st.GetFsid()) {
		clustertools.Degrade(&out, clustertypes.StateCritical, fmt.Sprintf("fsid %s differs from the configured %s",
			clustertools.Sanitize(st.GetFsid(), 40), cfg.FSID))
	}
	if !st.GetMgrAvailable() {
		clustertools.Degrade(&out, clustertypes.StateDegraded, "no active mgr")
	}
	if q := uint32(len(st.GetQuorumNames())); q < st.GetNumMons() {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d of %d monitors in quorum", q, st.GetNumMons()))
	}
	if down := st.GetNumOsds() - min(st.GetNumUpOsds(), st.GetNumOsds()); down > 0 {
		clustertools.Degrade(&out, clustertypes.StateDegraded, fmt.Sprintf("%d of %d OSDs down", down, st.GetNumOsds()))
	}
	quorum := map[string]bool{}
	for _, q := range st.GetQuorumNames() {
		quorum[strings.ToLower(q)] = true
	}
	downByHost := map[string][]string{}
	for _, o := range tree.GetOsds() {
		if o.GetStatus() != "up" {
			h := strings.ToLower(o.GetHost())
			downByHost[h] = append(downByHost[h], osdName(o.GetId()))
		}
	}
	for i, n := range ns {
		if !n.Facts.Online {
			clustertools.Unhealthy(out.Members, i, "offline")
		}
		if d := downByHost[strings.ToLower(n.Name)]; len(d) > 0 {
			clustertools.Unhealthy(out.Members, i, strings.Join(d, ", ")+" down")
		}
		if n.HasRole(RoleMon) && len(quorum) > 0 && !quorum[strings.ToLower(n.Name)] {
			clustertools.Unhealthy(out.Members, i, "monitor not in quorum")
		}
	}
	return out
}
