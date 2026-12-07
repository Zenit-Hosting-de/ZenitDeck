package containersapi

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func runtimeToProto(r containers.RuntimeInfo) *apiv1.ContainerRuntimeInfo {
	return &apiv1.ContainerRuntimeInfo{Kind: r.Kind, Version: r.Version, ApiVersion: r.APIVersion, Rootless: r.Rootless,
		ComposeAvailable: r.ComposeAvailable, ComposeVersion: r.ComposeVersion, Os: r.OS, Arch: r.Arch}
}

func containerToProto(c containers.Container) *apiv1.Container {
	out := &apiv1.Container{Id: c.ID, Name: c.Name, Image: c.Image, ImageId: c.ImageID, State: c.State, Status: c.Status,
		CreatedAt: ts(c.Created), Labels: c.Labels, ComposeProject: c.ComposeProject, ComposeService: c.ComposeService,
		RestartCount: c.RestartCount}
	for _, p := range c.Ports {
		out.Ports = append(out.Ports, &apiv1.ContainerPort{Ip: p.IP, PrivatePort: p.PrivatePort, PublicPort: p.PublicPort, Protocol: p.Protocol})
	}
	return out
}

func containersToProto(cs []containers.Container) []*apiv1.Container {
	out := make([]*apiv1.Container, len(cs))
	for i, c := range cs {
		out[i] = containerToProto(c)
	}
	return out
}

// detailsToProto converts inspect details; environment values are redacted.
func detailsToProto(d containers.ContainerDetails) *apiv1.ContainerDetails {
	out := &apiv1.ContainerDetails{Container: containerToProto(d.Container), Command: d.Command, Entrypoint: d.Entrypoint,
		EnvKeys: containers.RedactEnv(d.Env), Networks: d.Networks, RestartPolicy: d.RestartPolicy, Privileged: d.Privileged,
		Health: d.Health, StartedAt: ts(d.StartedAt), FinishedAt: ts(d.FinishedAt), ExitCode: d.ExitCode, User: d.User,
		WorkingDir: d.WorkingDir, Hostname: d.Hostname}
	for _, m := range d.Mounts {
		out.Mounts = append(out.Mounts, &apiv1.ContainerMount{Type: m.Type, Source: m.Source, Destination: m.Destination, ReadOnly: m.ReadOnly})
	}
	return out
}

func imageToProto(i containers.Image) *apiv1.ContainerImage {
	return &apiv1.ContainerImage{Id: i.ID, RepoTags: i.RepoTags, RepoDigests: i.RepoDigests, SizeBytes: i.Size,
		CreatedAt: ts(i.Created), Containers: i.Containers, Dangling: i.Dangling}
}

func volumeToProto(v containers.Volume) *apiv1.ContainerVolume {
	return &apiv1.ContainerVolume{Name: v.Name, Driver: v.Driver, Mountpoint: v.Mountpoint, Labels: v.Labels,
		CreatedAt: ts(v.Created), SizeBytes: v.Size, RefCount: v.RefCount}
}

func networkToProto(n containers.Network) *apiv1.ContainerNetwork {
	return &apiv1.ContainerNetwork{Id: n.ID, Name: n.Name, Driver: n.Driver, Scope: n.Scope, Internal: n.Internal,
		Subnets: n.Subnets, Labels: n.Labels, Containers: n.Containers}
}

func statsToProto(s containers.Stats) *apiv1.ContainerStats {
	return &apiv1.ContainerStats{ContainerId: s.ContainerID, Name: s.Name, CpuPercent: s.CPUPercent,
		MemoryUsageBytes: s.MemoryUsage, MemoryLimitBytes: s.MemoryLimit, NetRxBytes: s.NetRx, NetTxBytes: s.NetTx,
		BlockReadBytes: s.BlockRead, BlockWriteBytes: s.BlockWrite, Pids: s.PIDs}
}

func stackToProto(st containers.Stack) *apiv1.ComposeStack {
	out := &apiv1.ComposeStack{Id: st.ID.String(), Name: st.Name, Description: st.Description, ComposeYaml: st.ComposeYaml,
		EnvKeys: st.EnvKeys, Privileged: st.Privileged, PrivilegedReasons: st.Reasons, Version: st.Version,
		CreatedBy: st.CreatedBy, UpdatedBy: st.UpdatedBy, CreatedAt: ts(st.CreatedAt), UpdatedAt: ts(st.UpdatedAt)}
	for _, id := range st.TargetServerIds {
		out.TargetServerIds = append(out.TargetServerIds, id.String())
	}
	return out
}

func deploymentToProto(d sqlc.ComposeDeployment, stackName string) *apiv1.ComposeDeployment {
	out := &apiv1.ComposeDeployment{Id: d.ID.String(), StackId: d.StackID.String(), StackName: stackName,
		ServerId: d.ServerID.String(), State: d.State, StackVersion: d.StackVersion, Error: d.Error,
		LastDeployedAt: tsPtr(d.LastDeployedAt), DeployedBy: d.DeployedBy, UpdatedAt: ts(d.UpdatedAt)}
	if d.JobID.Valid {
		out.JobId = d.JobID.UUID.String()
	}
	return out
}

func deploymentRowToProto(r sqlc.ListComposeDeploymentsRow) *apiv1.ComposeDeployment {
	return deploymentToProto(sqlc.ComposeDeployment{ID: r.ID, StackID: r.StackID, ServerID: r.ServerID, State: r.State,
		StackVersion: r.StackVersion, JobID: r.JobID, Error: r.Error, LastDeployedAt: r.LastDeployedAt, DeployedBy: r.DeployedBy,
		DeployedByUserID: r.DeployedByUserID, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, r.StackName)
}
