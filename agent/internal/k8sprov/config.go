package k8sprov

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Distribution names (config keys, artifact names).
const (
	DistroK3s  = "k3s"
	DistroRKE2 = "rke2"
)

// Config is the "kubernetes" section of agent.json. Whether the Kubernetes
// actions are allowed at all is controlled by policy.kubernetes
// (capability "kubernetes").
//
//	"kubernetes": {
//	  "k3s":  {"artifact_base_url": "https://github.com/k3s-io/k3s/releases/download/{version}", "allowed_versions": ["v1."], ...},
//	  "rke2": {"artifact_base_url": "https://github.com/rancher/rke2/releases/download/{version}", ...},
//	  "state_dir": "/var/lib/zenitdeck/k8sprov",
//	  "ca_bundle": "",
//	  "download_timeout_seconds": 1800,
//	  "max_artifact_bytes": 2147483648,
//	  ...
//	}
type Config struct {
	K3s  DistroConfig `json:"k3s"`
	RKE2 DistroConfig `json:"rke2"`
	// StateDir holds downloads and temporary manifests.
	StateDir string `json:"state_dir"`
	// CABundle is an optional PEM file with additional CAs for the artifact
	// mirror (e.g. a panel mirror with an internal CA).
	CABundle string `json:"ca_bundle,omitempty"`
	// DownloadTimeoutSeconds bounds one artifact download.
	DownloadTimeoutSeconds int `json:"download_timeout_seconds"`
	// MaxArtifactBytes bounds one downloaded artifact (airgap images are large).
	MaxArtifactBytes int64 `json:"max_artifact_bytes"`
	// CommandTimeoutSeconds bounds short commands (systemctl, --version, kubectl).
	CommandTimeoutSeconds int `json:"command_timeout_seconds"`
	// StartTimeoutSeconds bounds "systemctl restart" of the distribution
	// unit (Type=notify returns once the node is up).
	StartTimeoutSeconds int `json:"start_timeout_seconds"`
	// SnapshotTimeoutSeconds bounds etcd-snapshot save/list.
	SnapshotTimeoutSeconds int `json:"snapshot_timeout_seconds"`
	// RestoreTimeoutSeconds bounds the cluster reset of a restore.
	RestoreTimeoutSeconds int `json:"restore_timeout_seconds"`
	// MaxManifestBytes bounds ApplyBootstrapManifest.yaml.
	MaxManifestBytes int `json:"max_manifest_bytes"`
	// SupportedOS lists os-release IDs (ID or ID_LIKE) that pass the os
	// check; others produce a warning.
	SupportedOS []string `json:"supported_os"`
	// MinKernel is the minimum kernel version (major.minor); older kernels
	// produce a warning.
	MinKernel string `json:"min_kernel"`
	// Resources required per role.
	Server Resources `json:"server"`
	Agent  Resources `json:"agent"`
	// CgroupControllers must be available (cgroup v2).
	CgroupControllers []string `json:"cgroup_controllers"`
	// SwapFails makes enabled swap a failed (instead of warning) check.
	SwapFails bool `json:"swap_fails"`
	// TimeSyncFails makes an unsynchronized clock a failed check.
	TimeSyncFails bool `json:"time_sync_fails"`
	// CleanupInterfaces are deleted on uninstall if present (CNI interfaces).
	CleanupInterfaces []string `json:"cleanup_interfaces"`
}

// Resources are the minimum resources of a role.
type Resources struct {
	MinCPU       int `json:"min_cpu"`
	MinMemoryMiB int `json:"min_memory_mib"`
	MinDiskMiB   int `json:"min_disk_mib"`
}

// DistroConfig configures one distribution.
type DistroConfig struct {
	// ArtifactBaseURL is the https URL of the release directory; "{version}"
	// is replaced with the path-escaped version (v1.31.4%2Bk3s1). Point it at
	// a panel mirror to avoid direct internet access.
	ArtifactBaseURL string `json:"artifact_base_url"`
	// AllowedVersions are exact versions or prefixes ending in "."
	// ("v1.31."). A version must match one entry. Empty denies all.
	AllowedVersions []string `json:"allowed_versions"`
	// PinnedSHA256 optionally pins artifact checksums independently of the
	// mirror: key "<version>/<file>" (e.g. "v1.31.4+k3s1/k3s"), value hex.
	PinnedSHA256 map[string]string `json:"pinned_sha256,omitempty"`
	// RequirePins rejects artifacts without a pin.
	RequirePins bool `json:"require_pins,omitempty"`
	// InstallDir is the prefix for bin/ and share/ (default /usr/local).
	InstallDir string `json:"install_dir"`
	// ConfigDir holds config.yaml and the admin kubeconfig.
	ConfigDir string `json:"config_dir"`
	// DataDir is the distribution's data directory.
	DataDir string `json:"data_dir"`
	// UnitDir receives the systemd units.
	UnitDir string `json:"unit_dir"`
	// Disable is the allowlist for KubernetesNodeConfig.disable.
	Disable []string `json:"disable"`
	// CNI is the allowlist for KubernetesNodeConfig.cni.
	CNI []string `json:"cni"`
	// FlannelBackends is the allowlist for flannel_backend (k3s).
	FlannelBackends []string `json:"flannel_backends,omitempty"`
	// ServerPorts and AgentPorts are checked by Preflight when the action
	// names no ports.
	ServerPorts []PortSpec `json:"server_ports"`
	AgentPorts  []PortSpec `json:"agent_ports"`
	// RemovePaths are deleted on uninstall in addition to binaries, units,
	// ConfigDir and DataDir.
	RemovePaths []string `json:"remove_paths"`
}

// PortSpec is a port or inclusive port range.
type PortSpec struct {
	Port     int    `json:"port"`
	To       int    `json:"to,omitempty"`
	Protocol string `json:"protocol"`
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	common := []string{"/var/lib/kubelet", "/run/k3s", "/var/lib/cni", "/run/flannel"}
	return Config{
		K3s: DistroConfig{
			ArtifactBaseURL: "https://github.com/k3s-io/k3s/releases/download/{version}",
			AllowedVersions: []string{"v1."},
			InstallDir:      "/usr/local",
			ConfigDir:       "/etc/rancher/k3s",
			DataDir:         "/var/lib/rancher/k3s",
			UnitDir:         "/etc/systemd/system",
			Disable:         []string{"coredns", "servicelb", "traefik", "local-storage", "metrics-server", "runtimes"},
			CNI:             []string{"flannel", "none"},
			FlannelBackends: []string{"vxlan", "host-gw", "wireguard-native"},
			ServerPorts: []PortSpec{
				{Port: 6443, Protocol: "tcp"}, {Port: 10250, Protocol: "tcp"},
				{Port: 2379, To: 2380, Protocol: "tcp"}, {Port: 8472, Protocol: "udp"},
			},
			AgentPorts:  []PortSpec{{Port: 10250, Protocol: "tcp"}, {Port: 8472, Protocol: "udp"}},
			RemovePaths: common,
		},
		RKE2: DistroConfig{
			ArtifactBaseURL: "https://github.com/rancher/rke2/releases/download/{version}",
			AllowedVersions: []string{"v1."},
			InstallDir:      "/usr/local",
			ConfigDir:       "/etc/rancher/rke2",
			DataDir:         "/var/lib/rancher/rke2",
			UnitDir:         "/etc/systemd/system",
			Disable: []string{"rke2-coredns", "rke2-ingress-nginx", "rke2-metrics-server", "rke2-snapshot-controller",
				"rke2-snapshot-controller-crd", "rke2-snapshot-validation-webhook", "rke2-runtimeclasses", "rke2-traefik"},
			CNI: []string{"canal", "calico", "cilium", "flannel", "none"},
			ServerPorts: []PortSpec{
				{Port: 6443, Protocol: "tcp"}, {Port: 9345, Protocol: "tcp"}, {Port: 10250, Protocol: "tcp"},
				{Port: 2379, To: 2381, Protocol: "tcp"}, {Port: 8472, Protocol: "udp"},
			},
			AgentPorts:  []PortSpec{{Port: 10250, Protocol: "tcp"}, {Port: 8472, Protocol: "udp"}},
			RemovePaths: append(append([]string(nil), common...), "/var/lib/rancher/rke2-images"),
		},
		StateDir:               "/var/lib/zenitdeck/k8sprov",
		DownloadTimeoutSeconds: 1800,
		MaxArtifactBytes:       2 << 30,
		CommandTimeoutSeconds:  60,
		StartTimeoutSeconds:    900,
		SnapshotTimeoutSeconds: 600,
		RestoreTimeoutSeconds:  1800,
		MaxManifestBytes:       1 << 20,
		SupportedOS: []string{"ubuntu", "debian", "rhel", "centos", "rocky", "almalinux", "ol", "fedora",
			"sles", "opensuse-leap", "suse"},
		MinKernel:         "4.15",
		Server:            Resources{MinCPU: 2, MinMemoryMiB: 2048, MinDiskMiB: 10240},
		Agent:             Resources{MinCPU: 1, MinMemoryMiB: 512, MinDiskMiB: 5120},
		CgroupControllers: []string{"cpu", "memory", "pids"},
		SwapFails:         true,
		TimeSyncFails:     true,
		CleanupInterfaces: []string{"cni0", "flannel.1", "flannel-v6.1", "flannel-wg", "flannel-wg-v6",
			"kube-ipvs0", "cilium_host", "cilium_net", "cilium_vxlan", "vxlan.calico", "vxlan-v6.calico"},
	}
}

// Distro returns the configuration of distribution name.
func (c *Config) Distro(name string) (*DistroConfig, bool) {
	switch name {
	case DistroK3s:
		return &c.K3s, true
	case DistroRKE2:
		return &c.RKE2, true
	}
	return nil, false
}

// Hard limits of the configuration.
const (
	MaxManifestBytesLimit = 8 << 20
	maxTimeoutSeconds     = 24 * 3600
)

var (
	ifaceRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
	hexSumRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionPr = regexp.MustCompile(`^v[0-9]+(\.[0-9]+){0,2}\.$`)
	componRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)
)

// removablePrefixes bound RemovePaths, ConfigDir and DataDir: uninstall
// never deletes anything outside these trees.
var removablePrefixes = []string{"/etc/rancher/", "/var/lib/rancher/", "/var/lib/kubelet", "/run/k3s", "/var/lib/cni", "/run/flannel"}

func removable(p string) bool {
	for _, pre := range removablePrefixes {
		if strings.HasSuffix(pre, "/") {
			// Only entries below the shared parent, never the parent itself.
			if strings.HasPrefix(p, pre) && len(p) > len(pre) {
				return true
			}
			continue
		}
		if p == pre || strings.HasPrefix(p, pre+"/") {
			return true
		}
	}
	return false
}

func absClean(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" }

// Validate checks the configuration (field names relative to "kubernetes").
func (c Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf("kubernetes."+format, a...)) }
	for _, name := range []string{DistroK3s, DistroRKE2} {
		d, _ := c.Distro(name)
		if err := d.validate(name); err != nil {
			errs = append(errs, err)
		}
	}
	if !absClean(c.StateDir) {
		add("state_dir: must be an absolute clean path")
	}
	if c.CABundle != "" && !absClean(c.CABundle) {
		add("ca_bundle: must be an absolute clean path")
	}
	for _, t := range []struct {
		name string
		v    int
	}{
		{"download_timeout_seconds", c.DownloadTimeoutSeconds},
		{"command_timeout_seconds", c.CommandTimeoutSeconds},
		{"start_timeout_seconds", c.StartTimeoutSeconds},
		{"snapshot_timeout_seconds", c.SnapshotTimeoutSeconds},
		{"restore_timeout_seconds", c.RestoreTimeoutSeconds},
	} {
		if t.v < 1 || t.v > maxTimeoutSeconds {
			add("%s: must be between 1 and %d", t.name, maxTimeoutSeconds)
		}
	}
	if c.MaxArtifactBytes < 1<<20 || c.MaxArtifactBytes > 16<<30 {
		add("max_artifact_bytes: must be between 1 MiB and 16 GiB")
	}
	if c.MaxManifestBytes < 1 || c.MaxManifestBytes > MaxManifestBytesLimit {
		add("max_manifest_bytes: must be between 1 and %d", MaxManifestBytesLimit)
	}
	if _, _, ok := parseMajorMinor(c.MinKernel); !ok && c.MinKernel != "" {
		add("min_kernel: must be major.minor")
	}
	for _, r := range []struct {
		name string
		r    Resources
	}{{"server", c.Server}, {"agent", c.Agent}} {
		if r.r.MinCPU < 0 || r.r.MinMemoryMiB < 0 || r.r.MinDiskMiB < 0 {
			add("%s: resource minimums must not be negative", r.name)
		}
	}
	for _, ctl := range c.CgroupControllers {
		if !componRe.MatchString(ctl) {
			add("cgroup_controllers: invalid controller %q", ctl)
		}
	}
	for _, i := range c.CleanupInterfaces {
		if !ifaceRe.MatchString(i) || i == "." || i == ".." || i == "lo" {
			add("cleanup_interfaces: invalid interface %q", i)
		}
	}
	return errors.Join(errs...)
}

func (d *DistroConfig) validate(name string) error {
	var errs []error
	add := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("kubernetes."+name+"."+format, a...))
	}
	if err := validateBaseURL(d.ArtifactBaseURL); err != nil {
		add("artifact_base_url: %v", err)
	}
	for _, v := range d.AllowedVersions {
		if !versionPr.MatchString(v) {
			if _, err := ParseVersion(name, v); err != nil {
				add("allowed_versions: %q is neither a version nor a prefix like \"v1.31.\"", v)
			}
		}
	}
	keys := make([]string, 0, len(d.PinnedSHA256))
	for k := range d.PinnedSHA256 {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ver, file, ok := strings.Cut(k, "/")
		if _, err := ParseVersion(name, ver); err != nil || !ok || !artifactNameRe.MatchString(file) {
			add("pinned_sha256: invalid key %q (want <version>/<file>)", k)
		}
		if !hexSumRe.MatchString(d.PinnedSHA256[k]) {
			add("pinned_sha256: %q: value must be 64 lowercase hex digits", k)
		}
	}
	for field, p := range map[string]string{"install_dir": d.InstallDir, "unit_dir": d.UnitDir} {
		if !absClean(p) {
			add("%s: must be an absolute clean path", field)
		}
	}
	for field, p := range map[string]string{"config_dir": d.ConfigDir, "data_dir": d.DataDir} {
		if !absClean(p) || !removable(p) {
			add("%s: must be an absolute clean path below %v", field, removablePrefixes)
		}
	}
	for _, p := range d.RemovePaths {
		if !absClean(p) || !removable(p) {
			add("remove_paths: %q must be an absolute clean path below %v", p, removablePrefixes)
		}
	}
	for _, list := range []struct {
		field string
		v     []string
	}{{"disable", d.Disable}, {"cni", d.CNI}, {"flannel_backends", d.FlannelBackends}} {
		for _, s := range list.v {
			if !componRe.MatchString(s) {
				add("%s: invalid entry %q", list.field, s)
			}
		}
	}
	for _, ps := range append(append([]PortSpec(nil), d.ServerPorts...), d.AgentPorts...) {
		if ps.Port < 1 || ps.Port > 65535 || (ps.To != 0 && (ps.To < ps.Port || ps.To > 65535 || ps.To-ps.Port > 64)) ||
			(ps.Protocol != "tcp" && ps.Protocol != "udp") {
			add("ports: invalid port spec %+v", ps)
		}
	}
	return errors.Join(errs...)
}

func validateBaseURL(s string) error {
	if !strings.Contains(s, "{version}") {
		return errors.New(`must contain "{version}"`)
	}
	u, err := url.Parse(strings.ReplaceAll(s, "{version}", "v0"))
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.Host == "" {
		return errors.New("must be an absolute https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must not contain credentials, query or fragment")
	}
	return nil
}

// versionAllowed reports whether version matches AllowedVersions.
func (d *DistroConfig) versionAllowed(version string) bool {
	for _, a := range d.AllowedVersions {
		if a == version || (strings.HasSuffix(a, ".") && strings.HasPrefix(version, a)) {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
