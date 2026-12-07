package kubedist

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Agent modes of the cluster agent (SECURITY.md 4.4).
const (
	AgentModeFull     = "full"
	AgentModeReadonly = "readonly"
)

// ClusterConfig is the type configuration of a k3s/RKE2 cluster
// (k8s_provisioning.spec, JSON schema schemas/<type>.json). Secrets (join
// tokens, S3 credentials) are never part of it.
type ClusterConfig struct {
	// Version is the release to install (must be allowed by the panel
	// configuration). After an upgrade it is the current version.
	Version string `json:"version"`
	// CNI: k3s flannel|none, RKE2 canal|calico|cilium|none.
	CNI string `json:"cni,omitempty"`
	// ClusterCIDR (pods) and ServiceCIDR.
	ClusterCIDR string `json:"cluster_cidr,omitempty"`
	ServiceCIDR string `json:"service_cidr,omitempty"`
	// ClusterDNS is the cluster DNS service IP (inside ServiceCIDR), optional.
	ClusterDNS string `json:"cluster_dns,omitempty"`
	// Ingress: k3s traefik|none, RKE2 ingress-nginx|none.
	Ingress string `json:"ingress,omitempty"`
	// StorageClass: k3s local-path|none, RKE2 none.
	StorageClass string `json:"storage_class,omitempty"`
	// TLSSANs are additional names/IPs in the API server certificate.
	TLSSANs []string `json:"tls_sans,omitempty"`
	// ServerURL is an optional fixed registration address (load balancer or
	// VIP), e.g. https://k8s.example.org:6443. Empty: the address of the first
	// control-plane server reported by the agent.
	ServerURL string `json:"server_url,omitempty"`
	// AgentMode of the cluster agent: full (default) or readonly.
	AgentMode string `json:"agent_mode,omitempty"`
	// SecretsEncryption enables encryption of Secrets at rest (default true;
	// RKE2 always encrypts).
	SecretsEncryption *bool `json:"secrets_encryption,omitempty"`
	// EtcdSnapshots configures the scheduled snapshots of the distribution
	// (cron, retention, optional S3 target; S3 credentials are secrets). The
	// panel syncs the resulting snapshots into etcd_snapshots.
	EtcdSnapshots *EtcdConfig `json:"etcd_snapshots,omitempty"`
}

// Default network ranges (identical for k3s and RKE2).
const (
	DefaultClusterCIDR = "10.42.0.0/16"
	DefaultServiceCIDR = "10.43.0.0/16"
	MaxTLSSANs         = 16
)

var (
	//go:embed schemas/k3s.json
	k3sSchema []byte
	//go:embed schemas/rke2.json
	rke2Schema []byte

	hostnameRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	// nodeNameRe: Kubernetes node names (DNS-1123 subdomain, kept short).
	nodeNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)
)

// Schema returns the JSON schema of the type configuration.
func (d Distribution) Schema() []byte {
	if d.Name == TypeRKE2 {
		return append([]byte(nil), rke2Schema...)
	}
	return append([]byte(nil), k3sSchema...)
}

// ParseConfig decodes a type configuration strictly (unknown fields are
// rejected).
func ParseConfig(raw json.RawMessage) (ClusterConfig, error) {
	var c ClusterConfig
	if len(bytes.TrimSpace(raw)) == 0 {
		return c, errors.New("cluster configuration is required")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("invalid cluster configuration: %w", err)
	}
	if dec.More() {
		return c, errors.New("invalid cluster configuration: trailing data")
	}
	return c, nil
}

// Normalize validates the configuration strictly (SECURITY.md 4.3: every
// value ends up as an argument of the installer on the node) and applies the
// defaults. allowed are the versions of the panel configuration.
func (d Distribution) Normalize(c ClusterConfig, allowed []string) (ClusterConfig, error) {
	if _, err := d.ParseVersion(c.Version); err != nil {
		return c, err
	}
	if !slices.Contains(allowed, c.Version) {
		return c, fmt.Errorf("version %s is not allowed by the panel configuration", c.Version)
	}
	var err error
	if c.CNI, err = oneOf("cni", c.CNI, d.CNIs); err != nil {
		return c, err
	}
	if c.Ingress, err = oneOf("ingress", c.Ingress, d.Ingresses); err != nil {
		return c, err
	}
	if c.StorageClass, err = oneOf("storage_class", c.StorageClass, d.StorageClasses); err != nil {
		return c, err
	}
	if c.AgentMode, err = oneOf("agent_mode", c.AgentMode, []string{AgentModeFull, AgentModeReadonly}); err != nil {
		return c, err
	}
	if c.SecretsEncryption == nil {
		t := true
		c.SecretsEncryption = &t
	}
	if c.ClusterCIDR == "" {
		c.ClusterCIDR = DefaultClusterCIDR
	}
	if c.ServiceCIDR == "" {
		c.ServiceCIDR = DefaultServiceCIDR
	}
	pods, err := parseCIDR("cluster_cidr", c.ClusterCIDR, 8, 22)
	if err != nil {
		return c, err
	}
	svcs, err := parseCIDR("service_cidr", c.ServiceCIDR, 12, 24)
	if err != nil {
		return c, err
	}
	if pods.Overlaps(svcs) {
		return c, errors.New("cluster_cidr and service_cidr overlap")
	}
	c.ClusterCIDR, c.ServiceCIDR = pods.String(), svcs.String()
	if c.ClusterDNS != "" {
		ip, err := netip.ParseAddr(c.ClusterDNS)
		if err != nil || ip.Zone() != "" || !svcs.Contains(ip) || ip == svcs.Addr() {
			return c, errors.New("cluster_dns must be an IP address inside service_cidr")
		}
		c.ClusterDNS = ip.String()
	}
	if len(c.TLSSANs) > MaxTLSSANs {
		return c, fmt.Errorf("at most %d tls_sans", MaxTLSSANs)
	}
	sans := make([]string, 0, len(c.TLSSANs))
	for _, s := range c.TLSSANs {
		n, err := normalizeHost(s)
		if err != nil {
			return c, fmt.Errorf("tls_sans: %w", err)
		}
		if !slices.Contains(sans, n) {
			sans = append(sans, n)
		}
	}
	c.TLSSANs = sans
	if c.ServerURL != "" {
		if c.ServerURL, err = NormalizeServerURL(c.ServerURL); err != nil {
			return c, err
		}
	}
	if c.EtcdSnapshots != nil {
		e := *c.EtcdSnapshots // do not modify the caller's value
		if e.S3 != nil {
			s3 := *e.S3
			e.S3 = &s3
		}
		c.EtcdSnapshots = &e
		if err := e.Validate(); err != nil {
			return c, fmt.Errorf("etcd_snapshots: %w", err)
		}
		if e.S3 != nil {
			ep, _ := normalizeHostPort(e.S3.Endpoint)
			e.S3.Endpoint = ep
		}
		e.Schedule = strings.Join(strings.Fields(e.Schedule), " ")
	}
	return c, nil
}

// ValidateConfig parses, normalizes and re-encodes a configuration.
func (d Distribution) ValidateConfig(raw json.RawMessage, allowed []string) (ClusterConfig, json.RawMessage, error) {
	c, err := ParseConfig(raw)
	if err != nil {
		return c, nil, err
	}
	if c, err = d.Normalize(c, allowed); err != nil {
		return c, nil, err
	}
	out, err := json.Marshal(c)
	return c, out, err
}

func oneOf(field, v string, allowed []string) (string, error) {
	if v == "" {
		return allowed[0], nil
	}
	if !slices.Contains(allowed, v) {
		return "", fmt.Errorf("%s must be one of %s", field, strings.Join(allowed, ", "))
	}
	return v, nil
}

func parseCIDR(field, s string, minBits4, maxBits4 int) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return p, fmt.Errorf("%s: invalid CIDR", field)
	}
	if p != p.Masked() {
		return p, fmt.Errorf("%s: host bits must be zero", field)
	}
	if p.Addr().Is4() {
		if p.Bits() < minBits4 || p.Bits() > maxBits4 {
			return p, fmt.Errorf("%s: IPv4 prefix length must be between /%d and /%d", field, minBits4, maxBits4)
		}
	} else if p.Bits() < 48 || p.Bits() > 112 {
		return p, fmt.Errorf("%s: IPv6 prefix length must be between /48 and /112", field)
	}
	return p, nil
}

// normalizeHost accepts a DNS name or an IP address.
func normalizeHost(s string) (string, error) {
	if ip, err := netip.ParseAddr(s); err == nil && ip.Zone() == "" {
		return ip.String(), nil
	}
	n := strings.ToLower(s)
	if len(n) == 0 || len(n) > 253 || !hostnameRe.MatchString(n) {
		return "", fmt.Errorf("invalid host name or IP %q", truncate(s, 64))
	}
	return n, nil
}

// NormalizeServerURL validates a registration address: https, host (DNS or
// IP) and port, nothing else.
func NormalizeServerURL(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("server_url must be https://<host>:<port>")
	}
	host, err := normalizeHost(u.Hostname())
	if err != nil {
		return "", fmt.Errorf("server_url: %w", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("server_url must contain a port")
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host + ":" + strconv.Itoa(port), nil
}

// NodeName derives the Kubernetes node name from a server name.
func NodeName(serverName string) (string, error) {
	n := strings.ToLower(serverName)
	if !nodeNameRe.MatchString(n) {
		return "", fmt.Errorf("server name %q is not a valid Kubernetes node name (lower case letters, digits, '-', '.'; max 63)", truncate(serverName, 64))
	}
	return n, nil
}

// Options configure a provider (from the "provisioning" section of the panel
// configuration, see panel/internal/provisioning.Config).
type Options struct {
	// Versions are the releases that may be installed (nothing is hard-wired:
	// an empty list disables creating clusters of this distribution).
	Versions []string
	// ArtifactMirrorURL is passed to the agent installer (empty = upstream).
	ArtifactMirrorURL string
	// SupportedOS are inventory os_id values (e.g. "ubuntu", "debian", "rocky").
	SupportedOS []string
	// SupportedArch are inventory architectures ("amd64", "arm64").
	SupportedArch []string
	// Minimum resources per role.
	MinControlPlaneCPU       int
	MinControlPlaneMemoryMiB int
	MinWorkerCPU             int
	MinWorkerMemoryMiB       int
	// MaxNodes bounds the size of a cluster.
	MaxNodes int
	// PreflightTimeout bounds the preflight action per member;
	// PreflightConcurrency the number of parallel preflight actions.
	PreflightTimeout     time.Duration
	PreflightConcurrency int
	// StatusTimeout bounds the NodeStatus action of Status.
	StatusTimeout time.Duration
	// Step timeouts stored in the plan.
	InstallTimeout   time.Duration
	UpgradeTimeout   time.Duration
	NodeReadyTimeout time.Duration
	SnapshotTimeout  time.Duration
	RestoreTimeout   time.Duration
	BootstrapTimeout time.Duration
	UninstallTimeout time.Duration
	ActionTimeout    time.Duration
}

// Validate checks the options.
func (o Options) Validate(d Distribution) error {
	var errs []error
	for _, v := range o.Versions {
		if _, err := d.ParseVersion(v); err != nil {
			errs = append(errs, err)
		}
	}
	if o.ArtifactMirrorURL != "" {
		u, err := url.Parse(o.ArtifactMirrorURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, errors.New("artifact_mirror_url must be an https URL without credentials, query or fragment"))
		}
	}
	if o.MaxNodes < 1 || o.MaxNodes > 1000 {
		errs = append(errs, errors.New("max_nodes must be between 1 and 1000"))
	}
	if o.PreflightConcurrency < 1 || o.PreflightConcurrency > 256 {
		errs = append(errs, errors.New("preflight_concurrency must be between 1 and 256"))
	}
	for name, t := range map[string]time.Duration{"preflight": o.PreflightTimeout, "status": o.StatusTimeout,
		"install": o.InstallTimeout, "upgrade": o.UpgradeTimeout, "node_ready": o.NodeReadyTimeout, "snapshot": o.SnapshotTimeout,
		"restore": o.RestoreTimeout, "bootstrap": o.BootstrapTimeout, "uninstall": o.UninstallTimeout, "action": o.ActionTimeout} {
		if t < time.Second || t > 24*time.Hour {
			errs = append(errs, fmt.Errorf("timeout %s must be between 1s and 24h", name))
		}
	}
	if o.MinControlPlaneCPU < 0 || o.MinWorkerCPU < 0 || o.MinControlPlaneMemoryMiB < 0 || o.MinWorkerMemoryMiB < 0 {
		errs = append(errs, errors.New("minimum resources must not be negative"))
	}
	return errors.Join(errs...)
}

func sanitizeText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}
