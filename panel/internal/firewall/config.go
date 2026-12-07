package firewall

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is a JSON duration string ("60s").
type Duration = jobs.Duration

// Config is the "firewall" section of the panel configuration. Missing fields
// keep the DefaultConfig values.
type Config struct {
	// DefaultRollbackAfter is used when an apply request does not set
	// rollback_after_seconds (SECURITY.md 4.3: 60 s).
	DefaultRollbackAfter Duration `json:"default_rollback_after"`
	// MinRollbackAfter / MaxRollbackAfter bound rollback_after_seconds (the
	// agent accepts 30 s .. 600 s).
	MinRollbackAfter Duration `json:"min_rollback_after"`
	MaxRollbackAfter Duration `json:"max_rollback_after"`
	// ConfirmMargin is how long before the agent's rollback deadline the panel
	// stops trying to confirm (clock skew, network latency).
	ConfirmMargin Duration `json:"confirm_margin"`
	// DisconnectWait: without connection events, how long the panel waits to
	// see the old control stream gone before it assumes the agent reconnected.
	DisconnectWait Duration `json:"disconnect_wait"`
	// ReconnectPollInterval is how often IsConnected is polled while waiting
	// for the reconnect (fallback to connection events).
	ReconnectPollInterval Duration `json:"reconnect_poll_interval"`
	// ConfirmRetryInterval is the pause between failed confirmation attempts.
	ConfirmRetryInterval Duration `json:"confirm_retry_interval"`
	// RollbackDetectTimeout is how long after a missed confirmation the panel
	// waits for the agent to come back to verify its automatic rollback.
	RollbackDetectTimeout Duration `json:"rollback_detect_timeout"`
	// ObserveTimeout bounds a read-only agent action (get, plan).
	ObserveTimeout Duration `json:"observe_timeout"`
	// ApplyTimeout bounds the apply action itself.
	ApplyTimeout Duration `json:"apply_timeout"`

	// Ruleset limits (the agent enforces 500 rules, 15 port ranges and 32
	// addresses per field, comments of 64 characters).
	MaxRules            int `json:"max_rules"`
	MaxPortsPerRule     int `json:"max_ports_per_rule"`
	MaxAddressesPerRule int `json:"max_addresses_per_rule"`
	MaxCommentLength    int `json:"max_comment_length"`
	// MaxTemplates limits the number of templates.
	MaxTemplates int `json:"max_templates"`
	// MaxUnmanagedRules limits the unmanaged rule lines returned by GetFirewall.
	MaxUnmanagedRules int `json:"max_unmanaged_rules"`

	// SSHPorts are checked for lockout warnings (incoming TCP).
	SSHPorts []int `json:"ssh_ports"`
	// PanelPort is the TCP port agents connect to. 0 (default) = the port of
	// agent.endpoint of the panel configuration (WithAgentEndpoint).
	PanelPort int `json:"panel_port"`
	// PanelAddresses are the addresses (IP or CIDR) agents connect to. Empty:
	// unknown, any outgoing block of PanelPort is reported.
	PanelAddresses []string `json:"panel_addresses"`
	// KubernetesPorts are checked on Kubernetes nodes: "<port>[-<port>]/<tcp|udp>".
	KubernetesPorts []string `json:"kubernetes_ports"`
	// KubernetesCheck: "auto" (servers with one of KubernetesNodeLabels or a
	// Kubernetes warning of the agent), "always" or "never".
	KubernetesCheck string `json:"kubernetes_check"`
	// KubernetesNodeLabels: label keys that mark a server as Kubernetes node.
	KubernetesNodeLabels []string `json:"kubernetes_node_labels"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		DefaultRollbackAfter:  Duration{Duration: 60 * time.Second},
		MinRollbackAfter:      Duration{Duration: 30 * time.Second},
		MaxRollbackAfter:      Duration{Duration: 600 * time.Second},
		ConfirmMargin:         Duration{Duration: 10 * time.Second},
		DisconnectWait:        Duration{Duration: 5 * time.Second},
		ReconnectPollInterval: Duration{Duration: 500 * time.Millisecond},
		ConfirmRetryInterval:  Duration{Duration: time.Second},
		RollbackDetectTimeout: Duration{Duration: 3 * time.Minute},
		ObserveTimeout:        Duration{Duration: 30 * time.Second},
		ApplyTimeout:          Duration{Duration: 60 * time.Second},
		MaxRules:              200,
		MaxPortsPerRule:       15,
		MaxAddressesPerRule:   32,
		MaxCommentLength:      64,
		MaxTemplates:          200,
		MaxUnmanagedRules:     500,
		SSHPorts:              []int{22},
		KubernetesPorts: []string{
			"6443/tcp", "9345/tcp", "10250/tcp", "2379-2380/tcp",
			"8472/udp", "51820-51821/udp", "4789/udp", "179/tcp",
		},
		KubernetesCheck:      "auto",
		KubernetesNodeLabels: []string{"zenitdeck.io/kubernetes-node"},
	}
}

var (
	k8sPortRe  = regexp.MustCompile(`^([0-9]{1,5})(?:-([0-9]{1,5}))?/(tcp|udp)$`)
	labelKeyRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._/-]{0,61}[A-Za-z0-9])?$`)
)

// PortSpec is a port range of one protocol.
type PortSpec struct {
	Protocol Protocol
	Range    PortRange
}

// ParsePortSpec parses "2379-2380/tcp".
func ParsePortSpec(s string) (PortSpec, error) {
	m := k8sPortRe.FindStringSubmatch(s)
	if m == nil {
		return PortSpec{}, fmt.Errorf("invalid port spec %q (want <port>[-<port>]/<tcp|udp>)", s)
	}
	from, _ := strconv.Atoi(m[1])
	to := from
	if m[2] != "" {
		to, _ = strconv.Atoi(m[2])
	}
	if from < 1 || to > 65535 || to < from || to-from > 64 {
		return PortSpec{}, fmt.Errorf("invalid port spec %q", s)
	}
	r := PortRange{From: uint16(from)}
	if to != from {
		r.To = uint16(to)
	}
	return PortSpec{Protocol: Protocol(m[3]), Range: r}, nil
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	dur := func(name string, d Duration, lo, hi time.Duration) {
		if d.Duration < lo || d.Duration > hi {
			errs = append(errs, fmt.Errorf("firewall.%s must be between %s and %s", name, lo, hi))
		}
	}
	dur("min_rollback_after", c.MinRollbackAfter, 30*time.Second, 600*time.Second)
	dur("max_rollback_after", c.MaxRollbackAfter, 30*time.Second, 600*time.Second)
	if c.MaxRollbackAfter.Duration < c.MinRollbackAfter.Duration {
		errs = append(errs, errors.New("firewall.max_rollback_after must not be smaller than min_rollback_after"))
	}
	if c.DefaultRollbackAfter.Duration < c.MinRollbackAfter.Duration || c.DefaultRollbackAfter.Duration > c.MaxRollbackAfter.Duration {
		errs = append(errs, errors.New("firewall.default_rollback_after must be between min_rollback_after and max_rollback_after"))
	}
	if c.DefaultRollbackAfter.Duration%time.Second != 0 || c.MinRollbackAfter.Duration%time.Second != 0 || c.MaxRollbackAfter.Duration%time.Second != 0 {
		errs = append(errs, errors.New("firewall rollback durations must be whole seconds"))
	}
	dur("confirm_margin", c.ConfirmMargin, time.Second, 5*time.Minute)
	if c.ConfirmMargin.Duration*2 > c.MinRollbackAfter.Duration {
		errs = append(errs, errors.New("firewall.confirm_margin must be at most half of min_rollback_after"))
	}
	dur("disconnect_wait", c.DisconnectWait, 100*time.Millisecond, time.Minute)
	dur("reconnect_poll_interval", c.ReconnectPollInterval, 50*time.Millisecond, 10*time.Second)
	dur("confirm_retry_interval", c.ConfirmRetryInterval, 50*time.Millisecond, 30*time.Second)
	dur("rollback_detect_timeout", c.RollbackDetectTimeout, 10*time.Second, time.Hour)
	dur("observe_timeout", c.ObserveTimeout, time.Second, 5*time.Minute)
	dur("apply_timeout", c.ApplyTimeout, 5*time.Second, 10*time.Minute)
	intRange := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("firewall.%s must be between %d and %d", name, lo, hi))
		}
	}
	intRange("max_rules", c.MaxRules, 1, 500)
	intRange("max_ports_per_rule", c.MaxPortsPerRule, 1, 15)
	intRange("max_addresses_per_rule", c.MaxAddressesPerRule, 1, 32)
	intRange("max_comment_length", c.MaxCommentLength, 0, 64)
	intRange("max_templates", c.MaxTemplates, 1, 10000)
	intRange("max_unmanaged_rules", c.MaxUnmanagedRules, 0, 10000)
	if len(c.SSHPorts) > 16 {
		errs = append(errs, errors.New("firewall.ssh_ports: at most 16 ports"))
	}
	for _, p := range c.SSHPorts {
		if p < 1 || p > 65535 {
			errs = append(errs, fmt.Errorf("firewall.ssh_ports: invalid port %d", p))
		}
	}
	intRange("panel_port", c.PanelPort, 0, 65535)
	if len(c.PanelAddresses) > 32 {
		errs = append(errs, errors.New("firewall.panel_addresses: at most 32 entries"))
	}
	for _, a := range c.PanelAddresses {
		if _, err := parseAddr(a, true); err != nil {
			errs = append(errs, fmt.Errorf("firewall.panel_addresses: %w", err))
		}
	}
	if len(c.KubernetesPorts) > 64 {
		errs = append(errs, errors.New("firewall.kubernetes_ports: at most 64 entries"))
	}
	for _, s := range c.KubernetesPorts {
		if _, err := ParsePortSpec(s); err != nil {
			errs = append(errs, fmt.Errorf("firewall.kubernetes_ports: %w", err))
		}
	}
	switch c.KubernetesCheck {
	case "auto", "always", "never":
	default:
		errs = append(errs, errors.New(`firewall.kubernetes_check must be "auto", "always" or "never"`))
	}
	for _, k := range c.KubernetesNodeLabels {
		if !labelKeyRe.MatchString(k) {
			errs = append(errs, fmt.Errorf("firewall.kubernetes_node_labels: invalid label key %q", truncate(k, 64)))
		}
	}
	return errors.Join(errs...)
}

// Limits returns the ruleset limits.
func (c Config) Limits() Limits {
	return Limits{MaxRules: c.MaxRules, MaxPorts: c.MaxPortsPerRule, MaxAddresses: c.MaxAddressesPerRule, MaxComment: c.MaxCommentLength}
}

// analysis returns the static part of the lockout analysis context.
func (c Config) analysis(kubernetes bool) Analysis {
	a := Analysis{PanelPort: uint16(c.PanelPort), Kubernetes: kubernetes}
	for _, p := range c.SSHPorts {
		a.SSHPorts = append(a.SSHPorts, uint16(p))
	}
	for _, s := range c.PanelAddresses {
		if p, err := parseAddr(s, true); err == nil {
			a.PanelPrefixes = append(a.PanelPrefixes, p)
		}
	}
	for _, s := range c.KubernetesPorts {
		if ps, err := ParsePortSpec(s); err == nil {
			a.KubernetesPorts = append(a.KubernetesPorts, ps)
		}
	}
	return a
}

// RollbackAfter validates a requested rollback_after in seconds (0 = default).
func (c Config) RollbackAfter(seconds uint32) (time.Duration, error) {
	if seconds == 0 {
		return c.DefaultRollbackAfter.Duration, nil
	}
	d := time.Duration(seconds) * time.Second
	if d < c.MinRollbackAfter.Duration || d > c.MaxRollbackAfter.Duration {
		return 0, fmt.Errorf("rollback_after_seconds must be between %d and %d",
			int(c.MinRollbackAfter.Seconds()), int(c.MaxRollbackAfter.Seconds()))
	}
	return d, nil
}

// WithAgentEndpoint fills PanelPort (if 0) and PanelAddresses (if empty and
// the endpoint host is an IP literal) from agent.endpoint ("host:port").
func (c Config) WithAgentEndpoint(endpoint string) (Config, error) {
	if c.PanelPort == 0 {
		p, err := PanelPortFromEndpoint(endpoint)
		if err != nil {
			return c, fmt.Errorf("firewall.panel_port: %w", err)
		}
		c.PanelPort = p
	}
	if len(c.PanelAddresses) == 0 {
		if a, ok := PanelAddressFromEndpoint(endpoint); ok {
			c.PanelAddresses = []string{a}
		}
	}
	return c, nil
}

// PanelPortFromEndpoint extracts the port of an agent endpoint ("host:port").
func PanelPortFromEndpoint(endpoint string) (int, error) {
	i := strings.LastIndex(endpoint, ":")
	if i < 0 {
		return 0, fmt.Errorf("endpoint %q has no port", endpoint)
	}
	p, err := strconv.Atoi(endpoint[i+1:])
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("endpoint %q has an invalid port", endpoint)
	}
	return p, nil
}

// PanelAddressFromEndpoint returns the endpoint host as panel address if it is
// an IP literal (DNS names are not resolved: the agent may see other addresses).
func PanelAddressFromEndpoint(endpoint string) (string, bool) {
	i := strings.LastIndex(endpoint, ":")
	if i < 0 {
		return "", false
	}
	host := strings.TrimSuffix(strings.TrimPrefix(endpoint[:i], "["), "]")
	a, err := netip.ParseAddr(host)
	if err != nil {
		return "", false
	}
	return a.Unmap().String(), true
}
