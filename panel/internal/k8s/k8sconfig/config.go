// Package k8sconfig is the "kubernetes" section of panel.json: import of
// existing clusters (cluster agent image, import token TTL, NetworkPolicy of
// the cluster agent), the Kubernetes tunnel, the kubeconfig proxy and the
// RBAC reconcile (docs/ARCHITECTURE.md 4.2, 5).
//
// It is a separate package (instead of a struct in panel/internal/config) so
// that the Kubernetes packages do not depend on the whole panel
// configuration; panel/internal/config embeds it as
//
//	Kubernetes k8sconfig.Config `json:"kubernetes"`
//
// and calls Defaults (before decoding) and Validate (after env overrides).
package k8sconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// Duration is a time.Duration encoded as a Go duration string ("15m").
type Duration struct{ time.Duration }

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"15m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// D is a shorthand for Duration{d}.
func D(d time.Duration) Duration { return Duration{d} }

// RateLimit is a token bucket per client (IPv4 address or IPv6 /64).
type RateLimit struct {
	Every   Duration `json:"every"`
	Burst   int      `json:"burst"`
	MaxKeys int      `json:"max_keys"`
}

// Resources are the requests/limits of the cluster agent container.
type Resources struct {
	RequestsCPU    string `json:"requests_cpu"`
	RequestsMemory string `json:"requests_memory"`
	LimitsCPU      string `json:"limits_cpu"`
	LimitsMemory   string `json:"limits_memory"`
}

// NetworkPolicy configures the egress-only NetworkPolicy of the cluster agent
// (SECURITY.md 4.4): DNS, the panel and the Kubernetes API server.
type NetworkPolicy struct {
	Enabled bool `json:"enabled"`
	// PanelCIDRs are the addresses of the panel as seen from the cluster.
	// Empty: any address (the rule is still limited to PanelPorts).
	PanelCIDRs []string `json:"panel_cidrs"`
	// PanelPorts default to the ports of public_url and agent.endpoint.
	PanelPorts []int `json:"panel_ports"`
	// APIServerCIDRs are the API server endpoints (after kube-proxy DNAT).
	// Empty: any address (limited to APIServerPorts).
	APIServerCIDRs []string `json:"apiserver_cidrs"`
	APIServerPorts []int    `json:"apiserver_ports"`
	// DNSNamespace and DNSPodLabels select the cluster DNS pods.
	DNSNamespace string            `json:"dns_namespace"`
	DNSPodLabels map[string]string `json:"dns_pod_labels"`
}

// Config is the "kubernetes" section.
type Config struct {
	// ClusterAgentImage is the cluster agent image, pinned by digest
	// ("registry/zenitdeck-cluster-agent@sha256:<64 hex>"). Imports are
	// refused while it is empty.
	ClusterAgentImage string `json:"cluster_agent_image"`
	// ImagePullSecret optionally names a Secret in zenitdeck-system the
	// Deployment references (to be created by the cluster admin).
	ImagePullSecret string    `json:"image_pull_secret"`
	AgentResources  Resources `json:"agent_resources"`
	// ReadonlyExtraAPIGroups are API groups (e.g. of CRDs) the readonly
	// ClusterRole of the agent may read in addition to the built-in groups.
	ReadonlyExtraAPIGroups []string      `json:"readonly_extra_api_groups"`
	NetworkPolicy          NetworkPolicy `json:"network_policy"`

	// ImportTokenTTL is the lifetime of import tokens (default 1 h).
	ImportTokenTTL Duration `json:"import_token_ttl"`
	// ImportRateLimit limits GET /import/<token>.yaml and registrations per client IP.
	ImportRateLimit RateLimit `json:"import_rate_limit"`

	// KubeconfigTokenTTL is the default lifetime of kubeconfig tokens
	// (default 8 h); KubeconfigTokenMaxTTL the longest a user may request.
	KubeconfigTokenTTL    Duration `json:"kubeconfig_token_ttl"`
	KubeconfigTokenMaxTTL Duration `json:"kubeconfig_token_max_ttl"`
	// MaxKubeconfigTokensPerUser bounds the open tokens of a user.
	MaxKubeconfigTokensPerUser int `json:"max_kubeconfig_tokens_per_user"`
	// KubeconfigCAFile optionally names a PEM file embedded as
	// certificate-authority-data in generated kubeconfigs (needed when the
	// panel's public certificate is issued by the internal CA).
	KubeconfigCAFile string `json:"kubeconfig_ca_file"`
	// TokenRetention keeps used/expired/revoked tokens before cleanup.
	TokenRetention Duration `json:"token_retention"`

	// ProxyAuthRateLimit limits failed kubeconfig proxy authentications per client IP.
	ProxyAuthRateLimit RateLimit `json:"proxy_auth_rate_limit"`
	// ProxyMaxStreamsPerUser bounds concurrent long-lived proxy requests
	// (watch, logs -f, exec, port-forward) per user.
	ProxyMaxStreamsPerUser int `json:"proxy_max_streams_per_user"`
	// ProxyMaxRequestBytes bounds proxied request bodies (kubectl apply).
	ProxyMaxRequestBytes int64 `json:"proxy_max_request_bytes"`
	// ProxyResponseHeaderTimeout bounds the wait for the API server's
	// response headers (not the duration of streams).
	ProxyResponseHeaderTimeout Duration `json:"proxy_response_header_timeout"`
	// ProxyRecheckInterval: open proxy streams re-check their token (revoked,
	// expired, user disabled or locked) at this interval and end otherwise.
	ProxyRecheckInterval Duration `json:"proxy_recheck_interval"`

	// TunnelHeaderTTL is the validity of a signed tunnel header (at most 60 s).
	TunnelHeaderTTL Duration `json:"tunnel_header_ttl"`
	// TunnelOpenTimeout bounds TunnelOpen -> TunnelHello.
	TunnelOpenTimeout Duration `json:"tunnel_open_timeout"`
	// MaxTunnelsPerCluster bounds concurrently open tunnels per cluster.
	MaxTunnelsPerCluster int `json:"max_tunnels_per_cluster"`
	// HeartbeatInterval is sent to cluster agents in Welcome; an agent is
	// disconnected after MissedHeartbeats intervals without message.
	HeartbeatInterval Duration `json:"heartbeat_interval"`
	MissedHeartbeats  int      `json:"missed_heartbeats"`
	// HelloTimeout bounds the wait for the first message of a control stream.
	HelloTimeout Duration `json:"hello_timeout"`

	// RBACReconcileInterval is the interval of the "k8s.rbac_reconcile" job
	// (drift correction of managed bindings); 0 disables it.
	RBACReconcileInterval Duration `json:"rbac_reconcile_interval"`
}

// Default returns the defaults.
func Default() Config {
	return Config{
		AgentResources: Resources{RequestsCPU: "50m", RequestsMemory: "64Mi", LimitsCPU: "500m", LimitsMemory: "256Mi"},
		NetworkPolicy: NetworkPolicy{
			Enabled:        true,
			APIServerPorts: []int{443, 6443},
			DNSNamespace:   "kube-system",
			DNSPodLabels:   map[string]string{"k8s-app": "kube-dns"},
		},
		ImportTokenTTL:             D(time.Hour),
		ImportRateLimit:            RateLimit{Every: D(6 * time.Second), Burst: 20, MaxKeys: 100_000},
		KubeconfigTokenTTL:         D(8 * time.Hour),
		KubeconfigTokenMaxTTL:      D(7 * 24 * time.Hour),
		MaxKubeconfigTokensPerUser: 50,
		TokenRetention:             D(7 * 24 * time.Hour),
		ProxyAuthRateLimit:         RateLimit{Every: D(time.Second), Burst: 30, MaxKeys: 100_000},
		ProxyMaxStreamsPerUser:     32,
		ProxyMaxRequestBytes:       16 << 20,
		ProxyResponseHeaderTimeout: D(2 * time.Minute),
		ProxyRecheckInterval:       D(time.Minute),
		TunnelHeaderTTL:            D(30 * time.Second),
		TunnelOpenTimeout:          D(10 * time.Second),
		MaxTunnelsPerCluster:       256,
		HeartbeatInterval:          D(15 * time.Second),
		MissedHeartbeats:           3,
		HelloTimeout:               D(10 * time.Second),
		RBACReconcileInterval:      D(10 * time.Minute),
	}
}

var (
	imageDigestRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9._/:-]{0,253}[a-z0-9])?@sha256:[0-9a-f]{64}$`)
	dnsLabelRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	subdomainRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	quantityRe    = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(m|k|M|G|T|Ki|Mi|Gi|Ti)?$`)
	labelKeyRe    = regexp.MustCompile(`^([a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?/)?[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)
	labelValueRe  = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?)?$`)
)

// ValidImage reports whether s is an image reference pinned by digest.
func ValidImage(s string) bool { return imageDigestRe.MatchString(s) }

// Validate checks the section. An empty ClusterAgentImage is allowed (imports
// are refused until it is set).
func (c Config) Validate() error {
	var errs []error
	add := func(field string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("kubernetes.%s: %w", field, err))
		}
	}
	durBetween := func(field string, d Duration, lo, hi time.Duration) {
		if d.Duration < lo || d.Duration > hi {
			add(field, fmt.Errorf("must be between %s and %s", lo, hi))
		}
	}
	intBetween := func(field string, v, lo, hi int) {
		if v < lo || v > hi {
			add(field, fmt.Errorf("must be between %d and %d", lo, hi))
		}
	}
	if c.ClusterAgentImage != "" && !ValidImage(c.ClusterAgentImage) {
		add("cluster_agent_image", errors.New(`must be pinned by digest ("<registry>/<repo>@sha256:<64 hex>")`))
	}
	if c.ImagePullSecret != "" && !subdomainRe.MatchString(c.ImagePullSecret) {
		add("image_pull_secret", errors.New("invalid Secret name"))
	}
	for name, q := range map[string]string{
		"requests_cpu": c.AgentResources.RequestsCPU, "requests_memory": c.AgentResources.RequestsMemory,
		"limits_cpu": c.AgentResources.LimitsCPU, "limits_memory": c.AgentResources.LimitsMemory,
	} {
		if q != "" && !quantityRe.MatchString(q) {
			add("agent_resources."+name, fmt.Errorf("invalid quantity %q", q))
		}
	}
	for _, g := range c.ReadonlyExtraAPIGroups {
		if !subdomainRe.MatchString(g) || !strings.Contains(g, ".") {
			add("readonly_extra_api_groups", fmt.Errorf("invalid API group %q", g))
		}
	}
	np := c.NetworkPolicy
	for _, s := range append(append([]string{}, np.PanelCIDRs...), np.APIServerCIDRs...) {
		if _, err := netip.ParsePrefix(s); err != nil {
			add("network_policy", fmt.Errorf("invalid CIDR %q", s))
		}
	}
	for _, p := range append(append([]int{}, np.PanelPorts...), np.APIServerPorts...) {
		if p < 1 || p > 65535 {
			add("network_policy", fmt.Errorf("invalid port %d", p))
		}
	}
	if np.Enabled {
		if len(np.APIServerPorts) == 0 {
			add("network_policy.apiserver_ports", errors.New("must not be empty"))
		}
		if !dnsLabelRe.MatchString(np.DNSNamespace) {
			add("network_policy.dns_namespace", errors.New("invalid namespace"))
		}
		if len(np.DNSPodLabels) == 0 {
			add("network_policy.dns_pod_labels", errors.New("must not be empty"))
		}
		for k, v := range np.DNSPodLabels {
			if !labelKeyRe.MatchString(k) || !labelValueRe.MatchString(v) {
				add("network_policy.dns_pod_labels", fmt.Errorf("invalid label %q=%q", k, v))
			}
		}
	}
	durBetween("import_token_ttl", c.ImportTokenTTL, time.Minute, 24*time.Hour)
	durBetween("kubeconfig_token_ttl", c.KubeconfigTokenTTL, time.Minute, c.KubeconfigTokenMaxTTL.Duration)
	durBetween("kubeconfig_token_max_ttl", c.KubeconfigTokenMaxTTL, time.Minute, 90*24*time.Hour)
	intBetween("max_kubeconfig_tokens_per_user", c.MaxKubeconfigTokensPerUser, 1, 10_000)
	durBetween("token_retention", c.TokenRetention, 0, 365*24*time.Hour)
	for name, rl := range map[string]RateLimit{"import_rate_limit": c.ImportRateLimit, "proxy_auth_rate_limit": c.ProxyAuthRateLimit} {
		if rl.Every.Duration <= 0 || rl.Burst < 1 || rl.MaxKeys < 0 {
			add(name, errors.New("every and burst must be positive"))
		}
	}
	intBetween("proxy_max_streams_per_user", c.ProxyMaxStreamsPerUser, 1, 10_000)
	if c.ProxyMaxRequestBytes < 1<<10 || c.ProxyMaxRequestBytes > 1<<30 {
		add("proxy_max_request_bytes", errors.New("must be between 1 KiB and 1 GiB"))
	}
	durBetween("proxy_response_header_timeout", c.ProxyResponseHeaderTimeout, time.Second, time.Hour)
	durBetween("proxy_recheck_interval", c.ProxyRecheckInterval, time.Second, time.Hour)
	durBetween("tunnel_header_ttl", c.TunnelHeaderTTL, 5*time.Second, 60*time.Second)
	durBetween("tunnel_open_timeout", c.TunnelOpenTimeout, time.Second, 5*time.Minute)
	intBetween("max_tunnels_per_cluster", c.MaxTunnelsPerCluster, 1, 100_000)
	durBetween("heartbeat_interval", c.HeartbeatInterval, time.Second, 10*time.Minute)
	intBetween("missed_heartbeats", c.MissedHeartbeats, 1, 100)
	durBetween("hello_timeout", c.HelloTimeout, time.Second, 5*time.Minute)
	durBetween("rbac_reconcile_interval", c.RBACReconcileInterval, 0, 7*24*time.Hour)
	if c.RBACReconcileInterval.Duration > 0 && c.RBACReconcileInterval.Duration < time.Minute {
		add("rbac_reconcile_interval", errors.New("must be 0 (off) or at least 1m"))
	}
	return errors.Join(errs...)
}
