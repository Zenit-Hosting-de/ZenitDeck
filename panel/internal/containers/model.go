package containers

import "time"

// RuntimeInfo describes the container runtime of a server.
type RuntimeInfo struct {
	Kind             string // "docker", "podman" or "" (none)
	Version          string
	APIVersion       string
	Rootless         bool
	ComposeAvailable bool
	ComposeVersion   string
	OS, Arch         string
}

// Port is a published port.
type Port struct {
	IP          string
	PrivatePort uint32
	PublicPort  uint32
	Protocol    string
}

// Mount is a container mount.
type Mount struct {
	Type        string
	Source      string
	Destination string
	ReadOnly    bool
}

// Container is a container in a list.
type Container struct {
	ID             string
	Name           string
	Image          string
	ImageID        string
	State          string
	Status         string
	Created        time.Time
	Ports          []Port
	Labels         map[string]string
	ComposeProject string
	ComposeService string
	RestartCount   uint32
}

// ContainerDetails is the result of InspectContainer. Env holds the raw
// environment as reported by the agent ("KEY=value"); the API only returns
// the keys (EnvKeys).
type ContainerDetails struct {
	Container     Container
	Command       []string
	Entrypoint    []string
	Env           []string
	Mounts        []Mount
	Networks      []string
	RestartPolicy string
	Privileged    bool
	Health        string
	StartedAt     time.Time
	FinishedAt    time.Time
	ExitCode      int32
	User          string
	WorkingDir    string
	Hostname      string
}

// Image is a local image.
type Image struct {
	ID          string
	RepoTags    []string
	RepoDigests []string
	Size        int64
	Created     time.Time
	Containers  int32
	Dangling    bool
}

// ImageRemoval is the result of RemoveImage.
type ImageRemoval struct {
	Deleted  []string
	Untagged []string
}

// PruneResult is the result of PruneImages.
type PruneResult struct {
	Deleted        []string
	ReclaimedBytes int64
}

// Volume is a container volume.
type Volume struct {
	Name       string
	Driver     string
	Mountpoint string
	Labels     map[string]string
	Created    time.Time
	Size       int64
	RefCount   int32
}

// Network is a container network.
type Network struct {
	ID         string
	Name       string
	Driver     string
	Scope      string
	Internal   bool
	Subnets    []string
	Labels     map[string]string
	Containers int32
}

// Stats are the resource usage of a container.
type Stats struct {
	ContainerID  string
	Name         string
	CPUPercent   float64
	MemoryUsage  uint64
	MemoryLimit  uint64
	NetRx, NetTx uint64
	BlockRead    uint64
	BlockWrite   uint64
	PIDs         uint32
}

// Compose labels set by docker compose / podman-compose.
const (
	LabelComposeProject = "com.docker.compose.project"
	LabelComposeService = "com.docker.compose.service"
)

// FillComposeLabels sets ComposeProject/ComposeService from the labels when the
// agent did not.
func (c *Container) FillComposeLabels() {
	if c.ComposeProject == "" {
		c.ComposeProject = c.Labels[LabelComposeProject]
	}
	if c.ComposeService == "" {
		c.ComposeService = c.Labels[LabelComposeService]
	}
}
