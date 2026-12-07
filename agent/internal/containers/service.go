package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Compose labels set by docker compose / podman compose.
const (
	LabelComposeProject    = "com.docker.compose.project"
	LabelComposeService    = "com.docker.compose.service"
	LabelComposeWorkingDir = "com.docker.compose.project.working_dir"
)

// ErrProtected is returned for operations on protected containers.
var ErrProtected = errors.New("container is protected by the agent policy")

// Service executes container actions.
type Service struct {
	cfg    Config
	engine *Engine
	runner Runner
	log    *slog.Logger

	mu      sync.Mutex
	runtime string // detected runtime (docker/podman), "" until known
}

// New validates cfg (zero values take defaults) and returns a Service. A nil
// runner uses ExecRunner; a nil logger discards logs.
func New(cfg Config, runner Runner, log *slog.Logger) (*Service, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Service{cfg: cfg, engine: NewEngine(cfg.SocketPath), runner: runner, log: log}
	if cfg.Runtime != RuntimeAuto {
		s.runtime = cfg.Runtime
	}
	return s, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

func (s *Service) reqCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(s.cfg.RequestTimeoutSeconds)*time.Second)
}

// --- detection -------------------------------------------------------------

type versionResp struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	Os         string `json:"Os"`
	Arch       string `json:"Arch"`
	Components []struct {
		Name    string `json:"Name"`
		Version string `json:"Version"`
	} `json:"Components"`
}

type infoResp struct {
	Containers        int      `json:"Containers"`
	ContainersRunning int      `json:"ContainersRunning"`
	Images            int      `json:"Images"`
	Driver            string   `json:"Driver"`
	SecurityOptions   []string `json:"SecurityOptions"`
}

// Detect reports the runtime. An unreachable engine is not an error: the
// result has available = false and the reason in error.
func (s *Service) Detect(ctx context.Context) (*agentv1.ContainerRuntimeInfo, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	out := &agentv1.ContainerRuntimeInfo{SocketPath: s.cfg.SocketPath}
	var v versionResp
	if err := s.engine.getJSON(ctx, "/version", nil, &v); err != nil {
		out.Error = err.Error()
		return out, nil
	}
	rt := RuntimeDocker
	for _, c := range v.Components {
		if strings.Contains(strings.ToLower(c.Name), "podman") {
			rt = RuntimePodman
		}
	}
	if s.cfg.Runtime != RuntimeAuto {
		rt = s.cfg.Runtime
	}
	s.mu.Lock()
	s.runtime = rt
	s.mu.Unlock()
	out.Runtime, out.Available, out.Version, out.ApiVersion, out.Os, out.Arch = rt, true, v.Version, v.APIVersion, v.Os, v.Arch
	var info infoResp
	if err := s.engine.getJSON(ctx, "/info", nil, &info); err == nil {
		out.ContainersTotal, out.ContainersRunning, out.Images = u32(info.Containers), u32(info.ContainersRunning), u32(info.Images)
		out.StorageDriver = info.Driver
		for _, o := range info.SecurityOptions {
			if strings.Contains(o, "rootless") {
				out.Rootless = true
			}
		}
	}
	cv, err := s.runner.Run(ctx, append(s.cfg.composeCommand(rt), "version", "--short"), s.composeEnv(rt), "", 4096)
	if err != nil {
		out.Error = "compose: " + err.Error()
	} else {
		out.ComposeAvailable = true
		out.ComposeVersion = strings.TrimSpace(cv.Output)
	}
	return out, nil
}

// currentRuntime returns the configured or detected runtime (docker if
// nothing is known yet).
func (s *Service) currentRuntime(ctx context.Context) string {
	s.mu.Lock()
	rt := s.runtime
	s.mu.Unlock()
	if rt != "" {
		return rt
	}
	if info, _ := s.Detect(ctx); info != nil && info.Runtime != "" {
		return info.Runtime
	}
	return RuntimeDocker
}

// --- containers ------------------------------------------------------------

type containerSummary struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	ImageID string            `json:"ImageID"`
	Command string            `json:"Command"`
	Created int64             `json:"Created"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Labels  map[string]string `json:"Labels"`
	Ports   []struct {
		IP          string `json:"IP"`
		PrivatePort uint32 `json:"PrivatePort"`
		PublicPort  uint32 `json:"PublicPort"`
		Type        string `json:"Type"`
	} `json:"Ports"`
}

func (s *Service) listRaw(ctx context.Context, all bool, filters map[string][]string) ([]containerSummary, error) {
	q := url.Values{}
	if all {
		q.Set("all", "1")
	}
	if len(filters) > 0 {
		b, _ := json.Marshal(filters)
		q.Set("filters", string(b))
	}
	var raw []containerSummary
	if err := s.engine.getJSON(ctx, "/containers/json", q, &raw); err != nil {
		return nil, err
	}
	if len(raw) > s.cfg.MaxListItems {
		raw = raw[:s.cfg.MaxListItems]
	}
	return raw, nil
}

func (s *Service) toContainer(c containerSummary) *agentv1.Container {
	names := make([]string, 0, len(c.Names))
	for _, n := range c.Names {
		names = append(names, strings.TrimPrefix(n, "/"))
	}
	out := &agentv1.Container{
		Id: c.ID, Names: names, Image: c.Image, ImageId: c.ImageID, Command: truncate(c.Command, 1024),
		State: c.State, Status: c.Status, Labels: c.Labels,
		ComposeProject: c.Labels[LabelComposeProject], ComposeService: c.Labels[LabelComposeService],
	}
	if c.Created > 0 {
		out.Created = timestamppb.New(time.Unix(c.Created, 0))
	}
	for _, p := range c.Ports {
		out.Ports = append(out.Ports, &agentv1.ContainerPort{Ip: p.IP, PrivatePort: p.PrivatePort, PublicPort: p.PublicPort, Protocol: p.Type})
	}
	out.Protected = s.isProtected(names, c.Labels)
	return out
}

// ListContainers lists containers.
func (s *Service) ListContainers(ctx context.Context, all bool) (*agentv1.ContainerList, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	raw, err := s.listRaw(ctx, all, nil)
	if err != nil {
		return nil, err
	}
	out := &agentv1.ContainerList{}
	for _, c := range raw {
		out.Containers = append(out.Containers, s.toContainer(c))
	}
	return out, nil
}

type containerInspect struct {
	ID           string `json:"Id"`
	Name         string `json:"Name"`
	Created      string `json:"Created"`
	Image        string `json:"Image"`
	RestartCount uint32 `json:"RestartCount"`
	State        struct {
		Status     string `json:"Status"`
		ExitCode   int32  `json:"ExitCode"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
		Env    []string          `json:"Env"`
		Tty    bool              `json:"Tty"`
		Cmd    []string          `json:"Cmd"`
	} `json:"Config"`
	HostConfig struct {
		Privileged    bool   `json:"Privileged"`
		NetworkMode   string `json:"NetworkMode"`
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]json.RawMessage `json:"Networks"`
	} `json:"NetworkSettings"`
}

func (s *Service) inspectRaw(ctx context.Context, id string) (*containerInspect, error) {
	var ci containerInspect
	if err := s.engine.getJSON(ctx, "/containers/"+url.PathEscape(id)+"/json", nil, &ci); err != nil {
		return nil, err
	}
	return &ci, nil
}

func (s *Service) toDetails(ci *containerInspect) *agentv1.ContainerDetails {
	name := strings.TrimPrefix(ci.Name, "/")
	c := &agentv1.Container{
		Id: ci.ID, Names: []string{name}, Image: ci.Config.Image, ImageId: ci.Image,
		Command: truncate(strings.Join(ci.Config.Cmd, " "), 1024), State: ci.State.Status,
		Status: ci.State.Status, Labels: ci.Config.Labels,
		ComposeProject: ci.Config.Labels[LabelComposeProject], ComposeService: ci.Config.Labels[LabelComposeService],
		Created: parseTime(ci.Created),
	}
	c.Protected = s.isProtected(c.Names, c.Labels)
	d := &agentv1.ContainerDetails{
		Container: c, RestartCount: ci.RestartCount, StartedAt: parseTime(ci.State.StartedAt),
		FinishedAt: parseTime(ci.State.FinishedAt), ExitCode: ci.State.ExitCode,
		Privileged: ci.HostConfig.Privileged, NetworkMode: ci.HostConfig.NetworkMode,
		RestartPolicy: ci.HostConfig.RestartPolicy.Name, Tty: ci.Config.Tty,
	}
	if ci.State.Health != nil {
		d.Health = ci.State.Health.Status
	}
	for _, m := range ci.Mounts {
		d.Mounts = append(d.Mounts, &agentv1.ContainerMount{Type: m.Type, Name: m.Name, Source: m.Source, Destination: m.Destination, ReadWrite: m.RW})
	}
	for n := range ci.NetworkSettings.Networks {
		d.Networks = append(d.Networks, n)
	}
	slices.Sort(d.Networks)
	for _, e := range ci.Config.Env {
		n, _, _ := strings.Cut(e, "=")
		d.EnvNames = append(d.EnvNames, n) // never the value
	}
	return d
}

// InspectContainer returns details (without environment values).
func (s *Service) InspectContainer(ctx context.Context, id string) (*agentv1.ContainerDetails, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	ci, err := s.inspectRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.toDetails(ci), nil
}

// checkNotProtected inspects id and refuses protected containers. It returns
// the inspect data.
func (s *Service) checkNotProtected(ctx context.Context, id string) (*containerInspect, error) {
	ci, err := s.inspectRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.isProtected([]string{strings.TrimPrefix(ci.Name, "/")}, ci.Config.Labels) {
		return nil, fmt.Errorf("%s: %w", strings.TrimPrefix(ci.Name, "/"), ErrProtected)
	}
	return ci, nil
}

// ControlContainer starts, stops, restarts or removes a container.
func (s *Service) ControlContainer(ctx context.Context, c *agentv1.ControlContainer) (*agentv1.ContainerDetails, error) {
	timeout := int(c.GetTimeoutSeconds())
	if timeout == 0 {
		timeout = s.cfg.StopTimeoutSeconds
	}
	rctx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.RequestTimeoutSeconds+timeout)*time.Second)
	defer cancel()
	ci, err := s.checkNotProtected(rctx, c.GetId())
	if err != nil {
		return nil, err
	}
	id := url.PathEscape(ci.ID)
	q := url.Values{}
	switch c.GetOp() {
	case agentv1.ContainerOperation_CONTAINER_OPERATION_START:
		err = s.engine.callJSON(rctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == 304 { // already started
			err = nil
		}
	case agentv1.ContainerOperation_CONTAINER_OPERATION_STOP:
		q.Set("t", fmt.Sprint(timeout))
		err = s.engine.callJSON(rctx, "POST", "/containers/"+id+"/stop", q, nil, nil)
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == 304 {
			err = nil
		}
	case agentv1.ContainerOperation_CONTAINER_OPERATION_RESTART:
		q.Set("t", fmt.Sprint(timeout))
		err = s.engine.callJSON(rctx, "POST", "/containers/"+id+"/restart", q, nil, nil)
	case agentv1.ContainerOperation_CONTAINER_OPERATION_REMOVE:
		if c.GetForce() {
			q.Set("force", "1")
		}
		if err = s.engine.callJSON(rctx, "DELETE", "/containers/"+id, q, nil, nil); err == nil {
			d := s.toDetails(ci)
			d.Removed = true
			return d, nil
		}
	default:
		return nil, fmt.Errorf("unsupported container operation %v", c.GetOp())
	}
	if err != nil {
		return nil, err
	}
	ci, err = s.inspectRaw(rctx, ci.ID)
	if err != nil {
		return nil, err
	}
	return s.toDetails(ci), nil
}

// isProtected matches names and labels against the protected list.
func (s *Service) isProtected(names []string, labels map[string]string) bool {
	for _, n := range names {
		for _, p := range s.cfg.Protected.Names {
			if ok, _ := path.Match(p, n); ok {
				return true
			}
		}
	}
	for _, l := range s.cfg.Protected.Labels {
		k, v, hasV := strings.Cut(l, "=")
		if lv, ok := labels[k]; ok && (!hasV || lv == v) {
			return true
		}
	}
	if p := labels[LabelComposeProject]; p != "" && s.projectProtected(p) {
		return true
	}
	return false
}

func (s *Service) projectProtected(p string) bool {
	return slices.Contains(s.cfg.Protected.ComposeProjects, p)
}

// --- networks, volumes -------------------------------------------------------

// ListNetworks lists networks.
func (s *Service) ListNetworks(ctx context.Context) (*agentv1.ContainerNetworkList, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	var raw []struct {
		ID       string            `json:"Id"`
		Name     string            `json:"Name"`
		Driver   string            `json:"Driver"`
		Scope    string            `json:"Scope"`
		Internal bool              `json:"Internal"`
		Labels   map[string]string `json:"Labels"`
	}
	if err := s.engine.getJSON(ctx, "/networks", nil, &raw); err != nil {
		return nil, err
	}
	out := &agentv1.ContainerNetworkList{}
	for i, n := range raw {
		if i >= s.cfg.MaxListItems {
			break
		}
		out.Networks = append(out.Networks, &agentv1.ContainerNetwork{Id: n.ID, Name: n.Name, Driver: n.Driver, Scope: n.Scope, Internal: n.Internal, Labels: n.Labels})
	}
	return out, nil
}

// ListVolumes lists volumes.
func (s *Service) ListVolumes(ctx context.Context) (*agentv1.ContainerVolumeList, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	var raw struct {
		Volumes []struct {
			Name       string            `json:"Name"`
			Driver     string            `json:"Driver"`
			Mountpoint string            `json:"Mountpoint"`
			Scope      string            `json:"Scope"`
			Labels     map[string]string `json:"Labels"`
			CreatedAt  string            `json:"CreatedAt"`
		} `json:"Volumes"`
	}
	if err := s.engine.getJSON(ctx, "/volumes", nil, &raw); err != nil {
		return nil, err
	}
	out := &agentv1.ContainerVolumeList{}
	for i, v := range raw.Volumes {
		if i >= s.cfg.MaxListItems {
			break
		}
		out.Volumes = append(out.Volumes, &agentv1.ContainerVolume{Name: v.Name, Driver: v.Driver, Mountpoint: v.Mountpoint, Scope: v.Scope, Labels: v.Labels, Created: parseTime(v.CreatedAt)})
	}
	return out, nil
}

// --- helpers -----------------------------------------------------------------

func parseTime(s string) *timestamppb.Timestamp {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() || t.Year() <= 1 {
		return nil
	}
	return timestamppb.New(t)
}

func u32(i int) uint32 {
	if i < 0 {
		return 0
	}
	return uint32(i)
}
