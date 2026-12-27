package firewall

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Backend names (FirewallState.backend, Config.Backend).
const (
	BackendAuto      = "auto"
	BackendNftables  = "nftables"
	BackendUFW       = "ufw"
	BackendFirewalld = "firewalld"
	BackendNone      = "none"
)

// Kubernetes distributions detected for the safety analysis.
const (
	DistroK3s  = "k3s"
	DistroRKE2 = "rke2"
)

// Rollback limits (FirewallApply.rollback_after_seconds).
const (
	MinRollbackSeconds     = 30
	MaxRollbackSeconds     = 600
	DefaultRollbackSeconds = 60
)

// DefaultNftablesPersistPath is where the managed nftables table is persisted
// atomically after apply/restore so rules survive a reboot (empty disables).
const DefaultNftablesPersistPath = "/etc/nftables.d/zenitdeck.nft"

// Config is the "firewall" section of agent.json. Whether the firewall
// actions are allowed at all is controlled by policy.firewall.
//
//	"firewall": {
//	  "backend": "auto",
//	  "default_rollback_seconds": 60,
//	  "command_timeout_seconds": 30,
//	  "raw_max_bytes": 262144,
//	  "firewalld_zone": "",
//	  "ssh_ports": [],
//	  "sshd_configs": ["/etc/ssh/sshd_config"],
//	  "kubernetes_ports": [{"port": 6443, "protocol": "tcp"}, ...],
//	  "kubernetes_detect": {"k3s": ["/usr/local/bin/k3s", ...], "rke2": [...]},
//	  "fallback_timer": true,
//	  "fallback_grace_seconds": 15,
//	  "agent_binary": "",
//	  "reconnect_delay_seconds": 2
//	}
type Config struct {
	// Backend is "auto" (detect), "nftables", "ufw", "firewalld" or "none".
	Backend string `json:"backend"`
	// DefaultRollbackSeconds is used when FirewallApply.rollback_after_seconds is 0.
	DefaultRollbackSeconds int `json:"default_rollback_seconds"`
	// CommandTimeoutSeconds bounds every external command.
	CommandTimeoutSeconds int `json:"command_timeout_seconds"`
	// RawMaxBytes caps FirewallState.raw.
	RawMaxBytes int `json:"raw_max_bytes"`
	// FirewalldZone is the zone the managed rich rules go to; "" uses the
	// default zone.
	FirewalldZone string `json:"firewalld_zone"`
	// SSHPorts overrides the detection of the SSH ports (sshd -T, sshd_configs).
	SSHPorts []int `json:"ssh_ports,omitempty"`
	// SSHDConfigs are read when "sshd -T" fails (Port directives, Include
	// is followed). Default port 22.
	SSHDConfigs []string `json:"sshd_configs"`
	// KubernetesPorts are checked when a Kubernetes distribution is
	// installed on the node.
	KubernetesPorts []PortSpec `json:"kubernetes_ports"`
	// KubernetesDetect maps a distribution ("k3s", "rke2") to paths whose
	// existence marks it as installed (binaries, unit files).
	KubernetesDetect map[string][]string `json:"kubernetes_detect"`
	// FallbackTimer schedules a transient systemd timer (systemd-run) that
	// runs "zenitdeck-agent firewall-rollback" shortly after the rollback
	// deadline, in case the agent itself hangs or crashed.
	FallbackTimer bool `json:"fallback_timer"`
	// FallbackGraceSeconds is added to the deadline for the fallback timer,
	// so the in-process timer normally wins.
	FallbackGraceSeconds int `json:"fallback_grace_seconds"`
	// AgentBinary is the agent executable started by the fallback timer;
	// "" uses the running executable.
	AgentBinary string `json:"agent_binary,omitempty"`
	// ReconnectDelaySeconds is the delay after an apply before the agent
	// re-establishes its control connection (if the connection code offers
	// a reconnect hook), so the confirmation arrives over a new connection.
	ReconnectDelaySeconds int `json:"reconnect_delay_seconds"`
	// NftablesPersistPath is the absolute path where applied nftables rules
	// are persisted atomically ("" disables persistence).
	NftablesPersistPath string `json:"nftables_persist_path,omitempty"`
}

// PortSpec is a port or port range with protocol and the distributions it
// applies to (empty = all).
type PortSpec struct {
	Port     int      `json:"port"`
	To       int      `json:"to,omitempty"`
	Protocol string   `json:"protocol"`
	Distros  []string `json:"distros,omitempty"`
}

func (p PortSpec) String() string {
	if p.To > p.Port {
		return fmt.Sprintf("%d-%d/%s", p.Port, p.To, p.Protocol)
	}
	return fmt.Sprintf("%d/%s", p.Port, p.Protocol)
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		Backend:                BackendAuto,
		DefaultRollbackSeconds: DefaultRollbackSeconds,
		CommandTimeoutSeconds:  30,
		RawMaxBytes:            256 << 10,
		SSHDConfigs:            []string{"/etc/ssh/sshd_config"},
		KubernetesPorts: []PortSpec{
			{Port: 6443, Protocol: "tcp"},
			{Port: 9345, Protocol: "tcp", Distros: []string{DistroRKE2}},
			{Port: 10250, Protocol: "tcp"},
			{Port: 2379, To: 2380, Protocol: "tcp"},
			{Port: 8472, Protocol: "udp"},
			{Port: 51820, To: 51821, Protocol: "udp"},
			{Port: 4789, Protocol: "udp"},
			{Port: 179, Protocol: "tcp"},
		},
		KubernetesDetect: map[string][]string{
			DistroK3s: {
				"/usr/local/bin/k3s", "/usr/bin/k3s",
				"/etc/systemd/system/k3s.service", "/etc/systemd/system/k3s-agent.service",
			},
			DistroRKE2: {
				"/usr/local/bin/rke2", "/usr/bin/rke2", "/opt/rke2/bin/rke2",
				"/usr/local/lib/systemd/system/rke2-server.service", "/usr/local/lib/systemd/system/rke2-agent.service",
				"/usr/lib/systemd/system/rke2-server.service", "/usr/lib/systemd/system/rke2-agent.service",
				"/etc/systemd/system/rke2-server.service", "/etc/systemd/system/rke2-agent.service",
			},
		},
		FallbackTimer:         true,
		FallbackGraceSeconds:  15,
		ReconnectDelaySeconds: 2,
		NftablesPersistPath:   DefaultNftablesPersistPath,
	}
}

var zoneRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,17}$`)

// Validate checks the configuration (field names relative to "firewall").
func (c Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf("firewall."+format, a...)) }
	switch c.Backend {
	case BackendAuto, BackendNftables, BackendUFW, BackendFirewalld, BackendNone:
	default:
		add("backend: unknown backend %q (auto, nftables, ufw, firewalld, none)", c.Backend)
	}
	if c.DefaultRollbackSeconds < MinRollbackSeconds || c.DefaultRollbackSeconds > MaxRollbackSeconds {
		add("default_rollback_seconds: must be between %d and %d", MinRollbackSeconds, MaxRollbackSeconds)
	}
	if c.CommandTimeoutSeconds < 1 || c.CommandTimeoutSeconds > 600 {
		add("command_timeout_seconds: must be between 1 and 600")
	}
	if c.RawMaxBytes < 0 || c.RawMaxBytes > 4<<20 {
		add("raw_max_bytes: must be between 0 and 4194304")
	}
	if c.FirewalldZone != "" && !zoneRe.MatchString(c.FirewalldZone) {
		add("firewalld_zone: invalid zone name %q", c.FirewalldZone)
	}
	for i, p := range c.SSHPorts {
		if p < 1 || p > 65535 {
			add("ssh_ports[%d]: invalid port %d", i, p)
		}
	}
	absPath := func(field, p string) {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			add("%s: %q must be an absolute, clean path", field, p)
		}
	}
	for i, p := range c.SSHDConfigs {
		absPath(fmt.Sprintf("sshd_configs[%d]", i), p)
	}
	for i, p := range c.KubernetesPorts {
		if p.Port < 1 || p.Port > 65535 || (p.To != 0 && (p.To < p.Port || p.To > 65535)) {
			add("kubernetes_ports[%d]: invalid port range %d-%d", i, p.Port, p.To)
		}
		if p.Protocol != "tcp" && p.Protocol != "udp" {
			add("kubernetes_ports[%d]: protocol must be tcp or udp", i)
		}
		for _, d := range p.Distros {
			if d != DistroK3s && d != DistroRKE2 {
				add("kubernetes_ports[%d]: unknown distribution %q", i, d)
			}
		}
	}
	keys := make([]string, 0, len(c.KubernetesDetect))
	for k := range c.KubernetesDetect {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k != DistroK3s && k != DistroRKE2 {
			add("kubernetes_detect: unknown distribution %q", k)
		}
		for i, p := range c.KubernetesDetect[k] {
			absPath(fmt.Sprintf("kubernetes_detect.%s[%d]", k, i), p)
		}
	}
	if c.FallbackGraceSeconds < 0 || c.FallbackGraceSeconds > 600 {
		add("fallback_grace_seconds: must be between 0 and 600")
	}
	if c.AgentBinary != "" {
		absPath("agent_binary", c.AgentBinary)
	}
	if c.ReconnectDelaySeconds < 0 || c.ReconnectDelaySeconds > 60 {
		add("reconnect_delay_seconds: must be between 0 and 60")
	}
	if c.NftablesPersistPath != "" {
		absPath("nftables_persist_path", c.NftablesPersistPath)
	}
	return errors.Join(errs...)
}

// commentTag is the prefix of the native comment/log tag of managed rules.
const commentTag = "zenitdeck:"

// baseTag marks the fixed base rules of the managed nftables table.
const baseTag = commentTag + "base"

func tagFor(id, comment string) string {
	if comment == "" {
		return commentTag + id
	}
	return commentTag + id + " " + comment
}

// parseTag splits a native comment "zenitdeck:<id>[ <comment>]".
func parseTag(s string) (id, comment string, ok bool) {
	rest, found := strings.CutPrefix(s, commentTag)
	if !found {
		return "", "", false
	}
	id, comment, _ = strings.Cut(rest, " ")
	if !ruleIDRe.MatchString(id) {
		return "", "", false
	}
	return id, comment, true
}
