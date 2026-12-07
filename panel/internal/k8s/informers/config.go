// Package informers is the per-cluster Kubernetes object cache of the panel
// (docs/ARCHITECTURE.md 5.2):
//
//   - Manager runs one dynamicinformer per (cluster, resource) with the
//     background identity (tunnel.Factory.BackgroundConfig, read only). An
//     informer is started when somebody subscribes (reference counted) and
//     stopped after Config.IdleTimeout without subscribers. Nodes,
//     namespaces, events and pods (Config.AlwaysOn) run permanently once a
//     cluster is started (health, alarms, error states).
//   - Discovery caches the API resources (CRDs included) per cluster.
//   - AccessChecker gates subscriptions: a SelfSubjectAccessReview
//     impersonated as the acting user (tunnel.Factory.UserConfig) for the
//     verbs list and watch on resource + namespace, cached briefly, so the
//     shared cache never hands objects to users Kubernetes RBAC would refuse.
//   - Secrets are never cached (Manager refuses them); secrets.go reads them
//     on demand impersonated and masks their values.
//
// The "kubernetes_informers" section of panel.json is Config.
package informers

import (
	"errors"
	"fmt"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

// Duration is the JSON duration type of the Kubernetes configuration ("5m").
type Duration = k8sconfig.Duration

// GVRConfig names a resource in the configuration.
type GVRConfig struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
}

// Config configures the cache. Meant to be embedded into the panel
// configuration as "kubernetes_informers": {...}.
type Config struct {
	// IdleTimeout stops an informer this long after its last subscriber left
	// (default 5m).
	IdleTimeout Duration `json:"idle_timeout"`
	// SweepInterval is how often idle informers are looked for (default 30s).
	SweepInterval Duration `json:"sweep_interval"`
	// SyncTimeout bounds the wait for the initial list of an informer when
	// subscribing (default 30s).
	SyncTimeout Duration `json:"sync_timeout"`
	// ResyncPeriod of the informers (0: no resync, the default).
	ResyncPeriod Duration `json:"resync_period"`
	// SubscriberBuffer is the event buffer per subscriber; a subscriber that
	// falls this far behind is dropped (default 1024).
	SubscriberBuffer int `json:"subscriber_buffer"`
	// MaxInformersPerCluster bounds the running informers of a cluster
	// (always-on included, default 64).
	MaxInformersPerCluster int `json:"max_informers_per_cluster"`
	// MaxSubscribers bounds all subscriptions of the panel (default 4096).
	MaxSubscribers int `json:"max_subscribers"`
	// AlwaysOn are started with the cluster and never stopped while the
	// cluster is (default: nodes, namespaces, events, pods). Secrets are
	// refused.
	AlwaysOn []GVRConfig `json:"always_on"`
	// DiscoveryTTL is the lifetime of cached discovery data (default 5m);
	// DiscoveryMinRefresh the minimal interval of forced refreshes, e.g. for
	// an unknown kind on apply (default 10s).
	DiscoveryTTL        Duration `json:"discovery_ttl"`
	DiscoveryMinRefresh Duration `json:"discovery_min_refresh"`
	// AccessCacheTTL is how long a SelfSubjectAccessReview result is reused
	// (default 30s, at most 5m); AccessCacheMaxEntries bounds the cache.
	AccessCacheTTL        Duration `json:"access_cache_ttl"`
	AccessCacheMaxEntries int      `json:"access_cache_max_entries"`
	// RequestTimeout bounds discovery and access review requests (default 15s).
	RequestTimeout Duration `json:"request_timeout"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		IdleTimeout:            k8sconfig.D(5 * time.Minute),
		SweepInterval:          k8sconfig.D(30 * time.Second),
		SyncTimeout:            k8sconfig.D(30 * time.Second),
		SubscriberBuffer:       1024,
		MaxInformersPerCluster: 64,
		MaxSubscribers:         4096,
		AlwaysOn: []GVRConfig{
			{Version: "v1", Resource: "nodes"},
			{Version: "v1", Resource: "namespaces"},
			{Version: "v1", Resource: "events"},
			{Version: "v1", Resource: "pods"},
		},
		DiscoveryTTL:          k8sconfig.D(5 * time.Minute),
		DiscoveryMinRefresh:   k8sconfig.D(10 * time.Second),
		AccessCacheTTL:        k8sconfig.D(30 * time.Second),
		AccessCacheMaxEntries: 10000,
		RequestTimeout:        k8sconfig.D(15 * time.Second),
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	durBetween := func(field string, d Duration, lo, hi time.Duration) {
		if d.Duration < lo || d.Duration > hi {
			errs = append(errs, fmt.Errorf("kubernetes_informers.%s must be between %s and %s", field, lo, hi))
		}
	}
	intBetween := func(field string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("kubernetes_informers.%s must be between %d and %d", field, lo, hi))
		}
	}
	durBetween("idle_timeout", c.IdleTimeout, 10*time.Second, 24*time.Hour)
	durBetween("sweep_interval", c.SweepInterval, time.Second, 10*time.Minute)
	durBetween("sync_timeout", c.SyncTimeout, time.Second, 10*time.Minute)
	if c.ResyncPeriod.Duration != 0 {
		durBetween("resync_period", c.ResyncPeriod, time.Minute, 24*time.Hour)
	}
	intBetween("subscriber_buffer", c.SubscriberBuffer, 16, 1<<20)
	intBetween("max_informers_per_cluster", c.MaxInformersPerCluster, len(c.AlwaysOn)+1, 1000)
	intBetween("max_subscribers", c.MaxSubscribers, 1, 1<<20)
	for i, g := range c.AlwaysOn {
		gvr := g.GVR()
		if err := ValidateGVR(gvr); err != nil {
			errs = append(errs, fmt.Errorf("kubernetes_informers.always_on[%d]: %w", i, err))
		} else if IsSecret(gvr) {
			errs = append(errs, fmt.Errorf("kubernetes_informers.always_on[%d]: secrets are never cached", i))
		}
	}
	durBetween("discovery_ttl", c.DiscoveryTTL, 10*time.Second, 24*time.Hour)
	durBetween("discovery_min_refresh", c.DiscoveryMinRefresh, time.Second, time.Hour)
	durBetween("access_cache_ttl", c.AccessCacheTTL, 0, 5*time.Minute)
	intBetween("access_cache_max_entries", c.AccessCacheMaxEntries, 1, 1<<22)
	durBetween("request_timeout", c.RequestTimeout, time.Second, 5*time.Minute)
	return errors.Join(errs...)
}
