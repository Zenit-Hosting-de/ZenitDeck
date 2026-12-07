package nodes

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

// Duration is a duration encoded as Go duration string ("10m").
type Duration = k8sconfig.Duration

// Config is the "kubernetes_nodes" section of panel.json (wiring: embed it in
// panel/internal/config as `KubernetesNodes nodes.Config
// `json:"kubernetes_nodes"`, call Defaults before decoding and Validate
// after env overrides).
type Config struct {
	// DrainTimeout is the default overall timeout of a drain (default 10m).
	DrainTimeout Duration `json:"drain_timeout"`
	// MaxDrainTimeout bounds a requested timeout (default 2h).
	MaxDrainTimeout Duration `json:"max_drain_timeout"`
	// EvictionRetryInterval is the pause before an eviction refused by a
	// PodDisruptionBudget (HTTP 429) is tried again (default 5s).
	EvictionRetryInterval Duration `json:"eviction_retry_interval"`
	// PollInterval is how often evicted pods are checked for deletion
	// (default 2s).
	PollInterval Duration `json:"poll_interval"`
	// RequestTimeout bounds single API requests (list, patch; default 20s).
	RequestTimeout Duration `json:"request_timeout"`
	// ProtectedLabelDomains: label keys whose prefix is one of these domains
	// or a subdomain cannot be changed (default kubernetes.io, k8s.io).
	ProtectedLabelDomains []string `json:"protected_label_domains"`
	// AllowedLabelDomains are exceptions of ProtectedLabelDomains (default
	// node-role.kubernetes.io).
	AllowedLabelDomains []string `json:"allowed_label_domains"`
	// ProtectedTaintDomains: taints with such key prefixes are managed by
	// Kubernetes (node.kubernetes.io/not-ready, ...) and kept as they are
	// (default kubernetes.io, k8s.io).
	ProtectedTaintDomains []string `json:"protected_taint_domains"`
	// MaxLabelChanges bounds set + remove of one request (default 64).
	MaxLabelChanges int `json:"max_label_changes"`
	// MaxTaints bounds the user taints of a node (default 32).
	MaxTaints int `json:"max_taints"`
	// MaxPods bounds the pods listed per node (default 1000).
	MaxPods int `json:"max_pods"`
	// Workflow configures the cordon/drain steps of cluster workflows
	// (upgrade/remove of k3s and RKE2 clusters, StepExecutor).
	Workflow WorkflowConfig `json:"workflow"`
}

// WorkflowConfig are the drain options of automated workflows.
type WorkflowConfig struct {
	// DeleteEmptyDirData lets workflow drains evict pods with emptyDir
	// volumes (default false: such pods stop the workflow).
	DeleteEmptyDirData bool `json:"delete_emptydir_data"`
	// Force lets workflow drains delete pods without controller.
	Force bool `json:"force"`
	// DrainTimeout of a workflow drain step (default 15m).
	DrainTimeout Duration `json:"drain_timeout"`
	// NodeReadyTimeout of wait-node-ready operations (default 10m).
	NodeReadyTimeout Duration `json:"node_ready_timeout"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	var c Config
	c.Defaults()
	return c
}

// Defaults sets the default values (call before decoding).
func (c *Config) Defaults() {
	*c = Config{
		DrainTimeout:          k8sconfig.D(10 * time.Minute),
		MaxDrainTimeout:       k8sconfig.D(2 * time.Hour),
		EvictionRetryInterval: k8sconfig.D(5 * time.Second),
		PollInterval:          k8sconfig.D(2 * time.Second),
		RequestTimeout:        k8sconfig.D(20 * time.Second),
		ProtectedLabelDomains: []string{"kubernetes.io", "k8s.io"},
		AllowedLabelDomains:   []string{"node-role.kubernetes.io"},
		ProtectedTaintDomains: []string{"kubernetes.io", "k8s.io"},
		MaxLabelChanges:       64,
		MaxTaints:             32,
		MaxPods:               1000,
		Workflow: WorkflowConfig{
			DrainTimeout:     k8sconfig.D(15 * time.Minute),
			NodeReadyTimeout: k8sconfig.D(10 * time.Minute),
		},
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	between := func(name string, d Duration, lo, hi time.Duration) {
		if d.Duration < lo || d.Duration > hi {
			errs = append(errs, fmt.Errorf("kubernetes_nodes.%s must be between %s and %s", name, lo, hi))
		}
	}
	between("max_drain_timeout", c.MaxDrainTimeout, time.Minute, 24*time.Hour)
	between("drain_timeout", c.DrainTimeout, 10*time.Second, c.MaxDrainTimeout.Duration)
	between("eviction_retry_interval", c.EvictionRetryInterval, 100*time.Millisecond, time.Minute)
	between("poll_interval", c.PollInterval, 100*time.Millisecond, time.Minute)
	between("request_timeout", c.RequestTimeout, time.Second, 5*time.Minute)
	between("workflow.drain_timeout", c.Workflow.DrainTimeout, 10*time.Second, c.MaxDrainTimeout.Duration)
	between("workflow.node_ready_timeout", c.Workflow.NodeReadyTimeout, 10*time.Second, 2*time.Hour)
	for name, l := range map[string][]string{"protected_label_domains": c.ProtectedLabelDomains,
		"allowed_label_domains": c.AllowedLabelDomains, "protected_taint_domains": c.ProtectedTaintDomains} {
		for _, d := range l {
			if !dnsSubdomainRe.MatchString(d) || strings.ToLower(d) != d {
				errs = append(errs, fmt.Errorf("kubernetes_nodes.%s: invalid domain %q", name, d))
			}
		}
	}
	if c.MaxLabelChanges < 1 || c.MaxLabelChanges > 1000 {
		errs = append(errs, errors.New("kubernetes_nodes.max_label_changes must be between 1 and 1000"))
	}
	if c.MaxTaints < 1 || c.MaxTaints > 256 {
		errs = append(errs, errors.New("kubernetes_nodes.max_taints must be between 1 and 256"))
	}
	if c.MaxPods < 10 || c.MaxPods > 100000 {
		errs = append(errs, errors.New("kubernetes_nodes.max_pods must be between 10 and 100000"))
	}
	return errors.Join(errs...)
}
