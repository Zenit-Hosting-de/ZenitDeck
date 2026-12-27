package containers

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
	"sigs.k8s.io/yaml"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ProtoCodec maps Requests to agent proto ContainerActions
// (proto/zenitdeck/agent/v1/containers.proto, ActionEnvelope field 80) and
// decodes the ActionResult fields 80-89.
//
// Not supported by the agent protocol (ErrUnsupported): OpRegistryDigest
// (the image update check reports such servers as skipped) and
// RemoveVolumes on container removal.
type ProtoCodec struct{}

var _ Codec = ProtoCodec{}

func setAction(a *agentv1.ContainerAction) func(*agentv1.ActionEnvelope) {
	return func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Containers{Containers: a} }
}

// Encode implements Codec.
func (ProtoCodec) Encode(r Request) (func(*agentv1.ActionEnvelope), error) {
	a := &agentv1.ContainerAction{}
	switch r.Op {
	case OpRuntime:
		a.Op = &agentv1.ContainerAction_Detect{Detect: &agentv1.ContainerDetect{}}
	case OpListContainers:
		a.Op = &agentv1.ContainerAction_ListContainers{ListContainers: &agentv1.ListContainers{All: r.All}}
	case OpInspectContainer:
		a.Op = &agentv1.ContainerAction_InspectContainer{InspectContainer: &agentv1.InspectContainer{Id: r.ContainerID}}
	case OpStartContainer, OpStopContainer, OpRestartContainer, OpRemoveContainer:
		if r.RemoveVolumes {
			return nil, fmt.Errorf("%w: removing a container's volumes", ErrUnsupported)
		}
		op := map[Op]agentv1.ContainerOperation{
			OpStartContainer: agentv1.ContainerOperation_CONTAINER_OPERATION_START, OpStopContainer: agentv1.ContainerOperation_CONTAINER_OPERATION_STOP,
			OpRestartContainer: agentv1.ContainerOperation_CONTAINER_OPERATION_RESTART, OpRemoveContainer: agentv1.ContainerOperation_CONTAINER_OPERATION_REMOVE,
		}[r.Op]
		a.Op = &agentv1.ContainerAction_Control{Control: &agentv1.ControlContainer{Id: r.ContainerID, Op: op, Force: r.Force, TimeoutSeconds: r.TimeoutSeconds}}
	case OpListImages:
		a.Op = &agentv1.ContainerAction_ListImages{ListImages: &agentv1.ListImages{}}
	case OpPullImage:
		a.Op = &agentv1.ContainerAction_PullImage{PullImage: &agentv1.PullImage{Ref: r.ImageRef}}
	case OpRemoveImage:
		a.Op = &agentv1.ContainerAction_RemoveImage{RemoveImage: &agentv1.RemoveImage{Ref: r.ImageID, Force: r.Force}}
	case OpPruneImages:
		a.Op = &agentv1.ContainerAction_PruneImages{PruneImages: &agentv1.PruneImages{DanglingOnly: !r.All}}
	case OpListVolumes:
		a.Op = &agentv1.ContainerAction_ListVolumes{ListVolumes: &agentv1.ListContainerVolumes{}}
	case OpListNetworks:
		a.Op = &agentv1.ContainerAction_ListNetworks{ListNetworks: &agentv1.ListContainerNetworks{}}
	case OpStats:
		q := &agentv1.ContainerStatsQuery{}
		if r.ContainerID != "" {
			q.Ids = []string{r.ContainerID}
		}
		a.Op = &agentv1.ContainerAction_Stats{Stats: q}
	case OpComposeUp:
		// The agent enforces its compose policy on exactly the signed bytes
		// and expects JSON (a YAML subset compose reads unchanged).
		js, err := yaml.YAMLToJSON([]byte(r.ComposeYAML))
		if err != nil {
			return nil, invalidf("compose file is not valid YAML: %s", truncate(err.Error(), 300))
		}
		up := &agentv1.ComposeUp{Project: r.Project, ComposeYaml: string(js), Pull: r.Pull}
		for _, k := range sortedEnvKeys(r.Env) {
			up.Env = append(up.Env, &agentv1.ComposeEnvEntry{Name: k, Value: r.Env[k]})
		}
		a.Op = &agentv1.ContainerAction_ComposeUp{ComposeUp: up}
	case OpComposeDown:
		// remove_files: the definition lives in the panel; do not leave the
		// stack's .env (secrets) on the server after a stop.
		a.Op = &agentv1.ContainerAction_ComposeDown{ComposeDown: &agentv1.ComposeDown{Project: r.Project, RemoveVolumes: r.RemoveVolumes, RemoveFiles: true}}
	case OpComposePs:
		a.Op = &agentv1.ContainerAction_ComposePs{ComposePs: &agentv1.ComposePs{Project: r.Project}}
	case OpRegistryDigest:
		return nil, fmt.Errorf("%w: registry digest lookup", ErrUnsupported)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupported, r.Op)
	}
	return setAction(a), nil
}

func sortedEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func tsTime(t *timestamppb.Timestamp) time.Time {
	if t == nil || !t.IsValid() {
		return time.Time{}
	}
	return t.AsTime()
}

func wrongResult(r Request, res *agentv1.ActionResult) error {
	return fmt.Errorf("unexpected result %T for %s", res.GetResult(), r.Op)
}

// Decode implements Codec.
func (ProtoCodec) Decode(r Request, res *agentv1.ActionResult) (Response, error) {
	var out Response
	switch r.Op {
	case OpRuntime:
		x := res.GetContainerRuntime()
		if x == nil {
			return out, wrongResult(r, res)
		}
		out.Runtime = RuntimeInfo{Version: x.GetVersion(), APIVersion: x.GetApiVersion(), Rootless: x.GetRootless(),
			ComposeAvailable: x.GetComposeAvailable(), ComposeVersion: x.GetComposeVersion(), OS: x.GetOs(), Arch: x.GetArch()}
		if x.GetAvailable() {
			out.Runtime.Kind = x.GetRuntime()
		}
	case OpListContainers:
		x := res.GetContainerList()
		if x == nil {
			return out, wrongResult(r, res)
		}
		for _, c := range x.GetContainers() {
			out.Containers = append(out.Containers, containerFromProto(c))
		}
	case OpInspectContainer, OpStartContainer, OpStopContainer, OpRestartContainer, OpRemoveContainer:
		x := res.GetContainerDetails()
		if x == nil {
			return out, wrongResult(r, res)
		}
		out.Details = detailsFromProto(x)
		out.Container = out.Details.Container
	case OpListImages:
		x := res.GetImageList()
		if x == nil {
			return out, wrongResult(r, res)
		}
		for _, i := range x.GetImages() {
			out.Images = append(out.Images, Image{ID: i.GetId(), RepoTags: i.GetRepoTags(), RepoDigests: i.GetRepoDigests(),
				Size: i.GetSizeBytes(), Created: tsTime(i.GetCreated()), Containers: int32(max(-1, min(i.GetContainers(), 1<<31-1))), Dangling: i.GetDangling()})
		}
	case OpPullImage, OpRemoveImage, OpPruneImages:
		x := res.GetImageOperation()
		if x == nil {
			return out, wrongResult(r, res)
		}
		out.Output = x.GetStatus()
		out.Removal = ImageRemoval{Deleted: x.GetDeleted(), Untagged: x.GetUntagged()}
		out.Prune = PruneResult{Deleted: x.GetDeleted(), ReclaimedBytes: int64(min(x.GetSpaceReclaimedBytes(), 1<<63-1))}
		if r.Op == OpPullImage {
			ref := x.GetRef()
			if ref == "" {
				ref = r.ImageRef
			}
			out.Image = Image{RepoTags: []string{ref}, Containers: -1}
			if d := x.GetDigest(); d != "" {
				repo := ref
				if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
					repo = repo[:i]
				}
				out.Image.RepoDigests = []string{repo + "@" + d}
			}
		}
	case OpListVolumes:
		x := res.GetContainerVolumes()
		if x == nil {
			return out, wrongResult(r, res)
		}
		for _, v := range x.GetVolumes() {
			out.Volumes = append(out.Volumes, Volume{Name: v.GetName(), Driver: v.GetDriver(), Mountpoint: v.GetMountpoint(),
				Labels: v.GetLabels(), Created: tsTime(v.GetCreated()), Size: -1, RefCount: -1})
		}
	case OpListNetworks:
		x := res.GetContainerNetworks()
		if x == nil {
			return out, wrongResult(r, res)
		}
		for _, n := range x.GetNetworks() {
			out.Networks = append(out.Networks, Network{ID: n.GetId(), Name: n.GetName(), Driver: n.GetDriver(), Scope: n.GetScope(),
				Internal: n.GetInternal(), Labels: n.GetLabels(), Containers: -1})
		}
	case OpStats:
		x := res.GetContainerStats()
		if x == nil {
			return out, wrongResult(r, res)
		}
		for _, s := range x.GetStats() {
			out.Stats = append(out.Stats, Stats{ContainerID: s.GetId(), Name: strings.TrimPrefix(s.GetName(), "/"), CPUPercent: s.GetCpuPercent(),
				MemoryUsage: s.GetMemoryUsageBytes(), MemoryLimit: s.GetMemoryLimitBytes(), NetRx: s.GetNetworkRxBytes(), NetTx: s.GetNetworkTxBytes(),
				BlockRead: s.GetBlockReadBytes(), BlockWrite: s.GetBlockWriteBytes(), PIDs: uint32(min(s.GetPids(), 1<<32-1))})
		}
	case OpComposeUp, OpComposeDown, OpComposePs:
		x := res.GetComposeResult()
		if x == nil {
			return out, wrongResult(r, res)
		}
		out.Output = stripNUL(x.GetOutput())
		if x.GetOutputTruncated() {
			out.Output += "\n[output truncated]"
		}
		for _, s := range x.GetServices() {
			out.Containers = append(out.Containers, Container{ID: stripNUL(s.GetContainerId()), Name: stripNUL(strings.TrimPrefix(s.GetContainerName(), "/")),
				Image: stripNUL(s.GetImage()), State: stripNUL(s.GetState()), Status: stripNUL(s.GetStatus()), ComposeProject: stripNUL(x.GetProject()), ComposeService: stripNUL(s.GetService())})
		}
	default:
		return out, fmt.Errorf("%w: %s", ErrUnsupported, r.Op)
	}
	return out, nil
}

func containerFromProto(c *agentv1.Container) Container {
	out := Container{ID: c.GetId(), Image: c.GetImage(), ImageID: c.GetImageId(), State: c.GetState(), Status: c.GetStatus(),
		Created: tsTime(c.GetCreated()), Labels: c.GetLabels(), ComposeProject: c.GetComposeProject(), ComposeService: c.GetComposeService()}
	if n := c.GetNames(); len(n) > 0 {
		out.Name = strings.TrimPrefix(n[0], "/")
	}
	for _, p := range c.GetPorts() {
		out.Ports = append(out.Ports, Port{IP: p.GetIp(), PrivatePort: p.GetPrivatePort(), PublicPort: p.GetPublicPort(), Protocol: p.GetProtocol()})
	}
	return out
}

func detailsFromProto(d *agentv1.ContainerDetails) ContainerDetails {
	out := ContainerDetails{Container: containerFromProto(d.GetContainer()), Env: d.GetEnvNames(), Networks: d.GetNetworks(),
		RestartPolicy: d.GetRestartPolicy(), Privileged: d.GetPrivileged(), Health: d.GetHealth(), StartedAt: tsTime(d.GetStartedAt()),
		FinishedAt: tsTime(d.GetFinishedAt()), ExitCode: d.GetExitCode()}
	out.Container.RestartCount = d.GetRestartCount()
	if cmd := d.GetContainer().GetCommand(); cmd != "" {
		out.Command = []string{cmd}
	}
	for _, m := range d.GetMounts() {
		src := m.GetSource()
		if src == "" {
			src = m.GetName()
		}
		out.Mounts = append(out.Mounts, Mount{Type: m.GetType(), Source: src, Destination: m.GetDestination(), ReadOnly: !m.GetReadWrite()})
	}
	return out
}

// StreamAction returns the ContainerLogs / ContainerExec action that
// authorizes a container data stream.
func StreamAction(exec bool, containerID string, tail uint32, timestamps bool, cmd []string, user string, cols, rows uint32) func(*agentv1.ActionEnvelope) {
	a := &agentv1.ContainerAction{}
	if exec {
		a.Op = &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: containerID, Cmd: cmd, Tty: true, User: user, Cols: cols, Rows: rows}}
	} else {
		a.Op = &agentv1.ContainerAction_Logs{Logs: &agentv1.ContainerLogs{Id: containerID, Follow: true, Tail: tail, Timestamps: timestamps}}
	}
	return setAction(a)
}
