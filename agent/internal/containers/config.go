// Package containers manages Docker / Podman on standalone servers (Phase 3
// step 1): containers, images, networks, volumes and Compose stacks.
//
// The agent talks to the Docker Engine API (or Podman's Docker-compatible
// API) over the local unix socket with net/http; it never shells out to the
// docker CLI except for "docker compose" / "podman compose", which run with
// argument arrays inside the agent-managed project directory
// (<compose_dir>/<project>). Every parameter is validated strictly
// (docs/SECURITY.md 4.3), containers on the protected list cannot be
// changed, and Compose documents are checked against a configurable policy
// (no privileged containers, host namespaces, docker socket or host mounts
// by default).
package containers

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Runtime names.
const (
	RuntimeAuto   = "auto"
	RuntimeDocker = "docker"
	RuntimePodman = "podman"
)

// Defaults.
const (
	DefaultSocketPath            = "/var/run/docker.sock"
	DefaultComposeDir            = "/var/lib/zenitdeck/compose"
	DefaultMaxComposeBytes       = 256 << 10
	DefaultMaxEnvEntries         = 128
	DefaultRequestTimeoutSeconds = 30
	DefaultPullTimeoutSeconds    = 1800
	DefaultComposeTimeoutSeconds = 1800
	DefaultStopTimeoutSeconds    = 10
	DefaultMaxOutputBytes        = 64 << 10
	DefaultMaxListItems          = 5000
	DefaultProtectedLabel        = "de.zenit-hosting.zenitdeck.protected"
	DefaultEventsMaxPerMinute    = 120
	DefaultEventsRetrySeconds    = 30

	MaxTimeoutSeconds = 600
	MaxEnvValueBytes  = 4096
	MaxStatsIDs       = 64
	MaxLogTail        = 100000
	MaxExecArgs       = 64
	MaxExecArgBytes   = 4096
)

// Config is the "containers" section of the agent configuration
// (agent.json "containers"). Zero values take the defaults (WithDefaults).
type Config struct {
	// Runtime is "auto" (default: detected from the engine's /version),
	// "docker" or "podman".
	Runtime string `json:"runtime,omitempty"`
	// SocketPath is the engine API unix socket. Podman (rootful):
	// /run/podman/podman.sock.
	SocketPath string `json:"socket_path,omitempty"`
	// ComposeCommand is the argument array that starts compose, e.g.
	// ["docker", "compose"] or ["podman", "compose"]. Empty: derived from the
	// runtime. The first element must be an absolute path or a bare command
	// name resolved via PATH.
	ComposeCommand []string `json:"compose_command,omitempty"`
	// ComposeDir is the managed project directory (mode 0700).
	ComposeDir string `json:"compose_dir,omitempty"`
	// MaxComposeBytes limits the size of a compose document.
	MaxComposeBytes int `json:"max_compose_bytes,omitempty"`
	// MaxEnvEntries limits the .env entries of a project.
	MaxEnvEntries int `json:"max_env_entries,omitempty"`
	// RequestTimeoutSeconds bounds ordinary engine API calls.
	RequestTimeoutSeconds int `json:"request_timeout_seconds,omitempty"`
	// PullTimeoutSeconds bounds image pulls.
	PullTimeoutSeconds int `json:"pull_timeout_seconds,omitempty"`
	// ComposeTimeoutSeconds bounds compose up/down.
	ComposeTimeoutSeconds int `json:"compose_timeout_seconds,omitempty"`
	// StopTimeoutSeconds is the stop/restart grace period when the action
	// does not set one.
	StopTimeoutSeconds int `json:"stop_timeout_seconds,omitempty"`
	// MaxOutputBytes truncates compose output returned to the panel.
	MaxOutputBytes int `json:"max_output_bytes,omitempty"`
	// MaxListItems caps list results.
	MaxListItems int `json:"max_list_items,omitempty"`
	// Protected lists containers that cannot be stopped, restarted, removed
	// or exec'd into through the panel.
	Protected ProtectedConfig `json:"protected"`
	// ComposePolicy restricts what a compose document may request.
	ComposePolicy ComposePolicy `json:"compose_policy"`
	// Events configures the forwarding of engine container events to the
	// panel (restart-loop alerts).
	Events EventsConfig `json:"events"`
}

// EventsConfig configures the engine event watcher (WatchEvents). Engine
// actions in Actions are reported as agent events "container_<action>" with
// the attributes container_id, container_name, image and (for die)
// exit_code.
type EventsConfig struct {
	// Disabled switches the watcher off.
	Disabled bool `json:"disabled,omitempty"`
	// Actions are the engine container actions reported. Default:
	// ["die", "restart", "oom"].
	Actions []string `json:"actions,omitempty"`
	// MaxPerMinute bounds the events sent per minute; further events in the
	// same minute are dropped and counted (default 120).
	MaxPerMinute int `json:"max_per_minute,omitempty"`
	// RetrySeconds is the pause before the watcher reconnects to the
	// engine after an error or when no engine is running (default 30).
	RetrySeconds int `json:"retry_seconds,omitempty"`
}

// DefaultEventActions are the engine container actions reported by default.
var DefaultEventActions = []string{"die", "restart", "oom"}

// ProtectedConfig identifies protected containers.
type ProtectedConfig struct {
	// Names are container names (without leading "/"); glob patterns
	// (path.Match) are allowed. Default: ["zenitdeck-agent*"].
	Names []string `json:"names,omitempty"`
	// Labels: a container carrying any of these labels is protected; the
	// entry is "key" (any value) or "key=value". Default:
	// ["de.zenit-hosting.zenitdeck.protected=true"].
	Labels []string `json:"labels,omitempty"`
	// ComposeProjects are compose projects whose containers are protected
	// and which cannot be taken down or redeployed.
	ComposeProjects []string `json:"compose_projects,omitempty"`
}

// ComposePolicy restricts compose documents (ComposeUp). Every field
// defaults to the restrictive setting.
type ComposePolicy struct {
	AllowPrivileged bool `json:"allow_privileged,omitempty"`
	// AllowHostNetwork permits network_mode: host.
	AllowHostNetwork bool `json:"allow_host_network,omitempty"`
	// AllowHostNamespaces permits pid/ipc/uts/userns_mode/cgroup: host.
	AllowHostNamespaces bool `json:"allow_host_namespaces,omitempty"`
	// AllowDevices permits devices, device_cgroup_rules and gpus.
	AllowDevices bool `json:"allow_devices,omitempty"`
	// AllowBuild permits build: sections (builds run as root on the host).
	AllowBuild bool `json:"allow_build,omitempty"`
	// AllowedCapabilities are capabilities a service may cap_add (e.g.
	// "NET_ADMIN"); "ALL" is never allowed unless listed explicitly.
	AllowedCapabilities []string `json:"allowed_capabilities,omitempty"`
	// AllowedSecurityOpts are exact security_opt values a service may set
	// (e.g. "no-new-privileges:true", which is always allowed).
	AllowedSecurityOpts []string `json:"allowed_security_opts,omitempty"`
	// AllowedBindRoots are absolute host directories below which bind
	// mounts are allowed. Relative binds inside the project directory are
	// always allowed. Default: none.
	AllowedBindRoots []string `json:"allowed_bind_roots,omitempty"`
	// DeniedHostPaths can never be bind-mounted, nor any of their parents
	// or children (overrides AllowedBindRoots). The engine socket is always
	// denied. Default: DefaultDeniedHostPaths.
	DeniedHostPaths []string `json:"denied_host_paths,omitempty"`
}

// DefaultDeniedHostPaths are the host paths no compose bind mount may touch.
var DefaultDeniedHostPaths = []string{
	"/var/run/docker.sock", "/run/docker.sock", "/run/podman", "/run/containerd",
	"/run/user", "/var/lib/docker", "/var/lib/containers", "/var/lib/zenitdeck",
	"/etc", "/root", "/boot", "/proc", "/sys", "/dev", "/usr", "/bin", "/sbin", "/lib",
}

// WithDefaults fills zero values with defaults.
func (c Config) WithDefaults() Config {
	if c.Runtime == "" {
		c.Runtime = RuntimeAuto
	}
	if c.SocketPath == "" {
		c.SocketPath = DefaultSocketPath
	}
	if c.ComposeDir == "" {
		c.ComposeDir = DefaultComposeDir
	}
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&c.MaxComposeBytes, DefaultMaxComposeBytes)
	def(&c.MaxEnvEntries, DefaultMaxEnvEntries)
	def(&c.RequestTimeoutSeconds, DefaultRequestTimeoutSeconds)
	def(&c.PullTimeoutSeconds, DefaultPullTimeoutSeconds)
	def(&c.ComposeTimeoutSeconds, DefaultComposeTimeoutSeconds)
	def(&c.StopTimeoutSeconds, DefaultStopTimeoutSeconds)
	def(&c.MaxOutputBytes, DefaultMaxOutputBytes)
	def(&c.MaxListItems, DefaultMaxListItems)
	if c.Protected.Names == nil {
		c.Protected.Names = []string{"zenitdeck-agent*"}
	}
	if c.Protected.Labels == nil {
		c.Protected.Labels = []string{DefaultProtectedLabel + "=true"}
	}
	if c.Events.Actions == nil {
		c.Events.Actions = append([]string(nil), DefaultEventActions...)
	}
	def(&c.Events.MaxPerMinute, DefaultEventsMaxPerMinute)
	def(&c.Events.RetrySeconds, DefaultEventsRetrySeconds)
	if c.ComposePolicy.DeniedHostPaths == nil {
		c.ComposePolicy.DeniedHostPaths = append([]string(nil), DefaultDeniedHostPaths...)
	}
	return c
}

var (
	commandNameRe = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	commandArgRe  = regexp.MustCompile(`^[A-Za-z0-9._=/:+-]{1,256}$`)
	labelKeyRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,253}$`)
	capabilityRe  = regexp.MustCompile(`^[A-Z_]{1,64}$`)
	eventActionRe = regexp.MustCompile(`^[a-z_]{1,32}$`)
)

// Validate checks the configuration (after WithDefaults).
func (c Config) Validate() error {
	var errs []error
	add := func(field string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", field, err))
		}
	}
	switch c.Runtime {
	case RuntimeAuto, RuntimeDocker, RuntimePodman:
	default:
		add("runtime", fmt.Errorf("unknown runtime %q (auto, docker, podman)", c.Runtime))
	}
	add("socket_path", absClean(c.SocketPath))
	add("compose_dir", absClean(c.ComposeDir))
	if c.ComposeDir == "/" {
		add("compose_dir", errors.New("must not be /"))
	}
	for i, a := range c.ComposeCommand {
		switch {
		case i == 0 && filepath.IsAbs(a):
			add("compose_command[0]", absClean(a))
		case i == 0:
			if !commandNameRe.MatchString(a) {
				add("compose_command[0]", fmt.Errorf("invalid command %q", a))
			}
		case !commandArgRe.MatchString(a):
			add(fmt.Sprintf("compose_command[%d]", i), fmt.Errorf("invalid argument %q", a))
		}
	}
	rng := func(field string, v, lo, hi int) {
		if v < lo || v > hi {
			add(field, fmt.Errorf("must be between %d and %d", lo, hi))
		}
	}
	rng("max_compose_bytes", c.MaxComposeBytes, 1024, 4<<20)
	rng("max_env_entries", c.MaxEnvEntries, 1, 4096)
	rng("request_timeout_seconds", c.RequestTimeoutSeconds, 1, 600)
	rng("pull_timeout_seconds", c.PullTimeoutSeconds, 10, 86400)
	rng("compose_timeout_seconds", c.ComposeTimeoutSeconds, 10, 86400)
	rng("stop_timeout_seconds", c.StopTimeoutSeconds, 1, MaxTimeoutSeconds)
	rng("max_output_bytes", c.MaxOutputBytes, 1024, 16<<20)
	rng("max_list_items", c.MaxListItems, 1, 100000)
	for i, n := range c.Protected.Names {
		if _, err := path.Match(n, ""); err != nil || n == "" || len(n) > 128 {
			add(fmt.Sprintf("protected.names[%d]", i), fmt.Errorf("invalid pattern %q", n))
		}
	}
	for i, l := range c.Protected.Labels {
		k, _, _ := strings.Cut(l, "=")
		if !labelKeyRe.MatchString(k) || len(l) > 512 {
			add(fmt.Sprintf("protected.labels[%d]", i), fmt.Errorf("invalid label %q", l))
		}
	}
	for i, p := range c.Protected.ComposeProjects {
		add(fmt.Sprintf("protected.compose_projects[%d]", i), ValidateProject(p))
	}
	for i, cp := range c.ComposePolicy.AllowedCapabilities {
		if !capabilityRe.MatchString(strings.TrimPrefix(strings.ToUpper(cp), "CAP_")) {
			add(fmt.Sprintf("compose_policy.allowed_capabilities[%d]", i), fmt.Errorf("invalid capability %q", cp))
		}
	}
	for i, s := range c.ComposePolicy.AllowedSecurityOpts {
		if s == "" || len(s) > 256 || strings.ContainsAny(s, "\x00\n") {
			add(fmt.Sprintf("compose_policy.allowed_security_opts[%d]", i), fmt.Errorf("invalid value %q", s))
		}
	}
	for i, r := range c.ComposePolicy.AllowedBindRoots {
		add(fmt.Sprintf("compose_policy.allowed_bind_roots[%d]", i), absClean(r))
		if r == "/" {
			add(fmt.Sprintf("compose_policy.allowed_bind_roots[%d]", i), errors.New("must not be /"))
		}
	}
	for i, r := range c.ComposePolicy.DeniedHostPaths {
		add(fmt.Sprintf("compose_policy.denied_host_paths[%d]", i), absClean(r))
	}
	for i, a := range c.Events.Actions {
		if !eventActionRe.MatchString(a) {
			add(fmt.Sprintf("events.actions[%d]", i), fmt.Errorf("invalid action %q", a))
		}
	}
	rng("events.max_per_minute", c.Events.MaxPerMinute, 1, 10000)
	rng("events.retry_seconds", c.Events.RetrySeconds, 1, 3600)
	return errors.Join(errs...)
}

func absClean(p string) error {
	if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsAny(p, "\x00\n") {
		return fmt.Errorf("%q must be an absolute, clean path", p)
	}
	return nil
}

// composeCommand returns the compose argument array for runtime.
func (c Config) composeCommand(runtime string) []string {
	if len(c.ComposeCommand) > 0 {
		return append([]string(nil), c.ComposeCommand...)
	}
	if runtime == RuntimePodman {
		return []string{"podman", "compose"}
	}
	return []string{"docker", "compose"}
}
