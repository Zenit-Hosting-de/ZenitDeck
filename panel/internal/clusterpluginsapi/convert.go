package clusterpluginsapi

import (
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/ceph"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/hakeepalived"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/hapatroni"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/haredis"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/proxmox"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func stateToProto(s clustertypes.State) apiv1.PluginHealthState {
	switch s {
	case clustertypes.StateHealthy:
		return apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_HEALTHY
	case clustertypes.StateDegraded:
		return apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_DEGRADED
	case clustertypes.StateCritical:
		return apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_CRITICAL
	case clustertypes.StateEmpty:
		return apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_EMPTY
	case clustertypes.StateUnknown:
		return apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_UNKNOWN
	}
	return apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_UNSPECIFIED
}

// reportToProto converts a plugin report.
func reportToProto(c clustertypes.Cluster, r clustertools.Report) *apiv1.PluginStatus {
	names := map[string]string{}
	for _, m := range c.Members {
		names[m.ServerID] = m.Facts.Name
	}
	out := &apiv1.PluginStatus{ClusterId: c.ID, ClusterName: c.Name, ClusterType: c.Type, State: stateToProto(r.Status.State),
		Reasons: r.Status.Reasons}
	if !r.ObservedAt.IsZero() {
		out.ObservedAt = timestamppb.New(r.ObservedAt)
	}
	for _, m := range r.Status.Members {
		out.Members = append(out.Members, &apiv1.PluginMemberStatus{ServerId: m.ServerID, ServerName: names[m.ServerID], Healthy: m.Healthy,
			Reasons: m.Reasons})
	}
	switch d := r.Detail.(type) {
	case *proxmox.Detail:
		out.Detail = &apiv1.PluginStatus_Pve{Pve: pveToProto(d)}
	case *ceph.Detail:
		out.Detail = &apiv1.PluginStatus_Ceph{Ceph: cephToProto(d)}
	case *hakeepalived.Detail:
		out.Detail = &apiv1.PluginStatus_Keepalived{Keepalived: keepalivedToProto(d)}
	case *hapatroni.Detail:
		out.Detail = &apiv1.PluginStatus_Patroni{Patroni: patroniToProto(d)}
	case *haredis.Detail:
		out.Detail = &apiv1.PluginStatus_Redis{Redis: redisToProto(d)}
	}
	return out
}

func pveToProto(d *proxmox.Detail) *apiv1.PveStatus {
	out := &apiv1.PveStatus{ClusterName: d.ClusterName, Quorate: d.Quorate, ExpectedVotes: d.ExpectedVotes, TotalVotes: d.TotalVotes,
		Quorum: d.Quorum, SourceServerId: d.SourceServerID, ToleratedFailures: d.ToleratedFailures}
	for _, n := range d.Nodes {
		out.Nodes = append(out.Nodes, &apiv1.PveNode{Name: n.Name, NodeId: n.NodeID, Online: n.Online, Ip: n.Address, Votes: n.Votes, ServerId: n.ServerID})
	}
	return out
}

// CephOsdToProto converts one OSD.
func CephOsdToProto(o ceph.OSD) *apiv1.CephOsd {
	return &apiv1.CephOsd{Id: o.ID, Name: o.Name, Host: o.Host, Up: o.Up, In: o.In, Reweight: o.Reweight, CrushWeight: o.CrushWeight,
		DeviceClass: o.DeviceClass, ServerId: o.ServerID}
}

func cephToProto(d *ceph.Detail) *apiv1.CephStatus {
	out := &apiv1.CephStatus{Fsid: d.FSID, Health: d.Health, Mons: d.Mons, QuorumNames: d.QuorumNames, OsdsTotal: d.OSDsTotal, OsdsUp: d.OSDsUp,
		OsdsIn: d.OSDsIn, PgsTotal: d.PGsTotal, BytesUsed: d.BytesUsed, BytesAvail: d.BytesAvail, BytesTotal: d.BytesTotal, SourceServerId: d.SourceServerID}
	for _, c := range d.Checks {
		out.Checks = append(out.Checks, &apiv1.CephHealthCheck{Code: c.Code, Severity: c.Severity, Summary: c.Summary})
	}
	for _, s := range d.PGStates {
		out.PgStates = append(out.PgStates, &apiv1.CephPgState{State: s.State, Count: s.Count})
	}
	for _, o := range d.OSDs {
		out.Osds = append(out.Osds, CephOsdToProto(o))
	}
	return out
}

func keepalivedToProto(d *hakeepalived.Detail) *apiv1.KeepalivedStatus {
	out := &apiv1.KeepalivedStatus{}
	for _, v := range d.VIPs {
		out.Vips = append(out.Vips, &apiv1.KeepalivedVip{Instance: v.Instance, VirtualRouterId: v.VirtualRouterID, Interface: v.Interface,
			Address: v.Address, HolderServerIds: v.Holders})
	}
	for _, m := range d.Members {
		out.Members = append(out.Members, &apiv1.KeepalivedMember{ServerId: m.ServerID, ServerName: m.ServerName, Reachable: m.Reachable,
			ServiceActive: m.ServiceActive, Priority: m.Priority, HeldVips: m.HeldVIPs, Error: m.Error})
	}
	return out
}

func patroniToProto(d *hapatroni.Detail) *apiv1.PatroniStatus {
	out := &apiv1.PatroniStatus{Scope: d.Scope, Leader: d.Leader, Paused: d.Paused, SourceServerId: d.SourceServerID}
	for _, m := range d.Members {
		out.Members = append(out.Members, &apiv1.PatroniMember{Name: m.Name, Role: m.Role, State: m.State, Host: m.Host, Port: m.Port,
			Timeline: m.Timeline, LagBytes: m.LagBytes, ServerId: m.ServerID})
	}
	return out
}

func redisToProto(d *haredis.Detail) *apiv1.RedisSentinelStatus {
	out := &apiv1.RedisSentinelStatus{SourceServerId: d.SourceServerID}
	for _, m := range d.Masters {
		out.Masters = append(out.Masters, &apiv1.RedisMaster{Name: m.Name, Ip: m.IP, Port: m.Port, Flags: m.Flags, NumReplicas: m.NumReplicas,
			NumOtherSentinels: m.NumOtherSentinels, Quorum: m.Quorum, QuorumOk: m.QuorumOK, QuorumMessage: m.QuorumMessage, Ok: m.OK,
			SeenBySentinels: m.SeenBySentinels})
	}
	for _, s := range d.Sentinels {
		out.Sentinels = append(out.Sentinels, &apiv1.RedisSentinelMember{ServerId: s.ServerID, ServerName: s.ServerName, Reachable: s.Reachable,
			Error: s.Error, Masters: s.Masters})
	}
	return out
}
