// Package k8smonitor collects the health of the managed Kubernetes clusters
// periodically through the cluster tunnel with the read-only background
// identity (tunnel.Factory.BackgroundConfig): API server reachability, node
// readiness and pressure, pod failure states (CrashLoopBackOff,
// ImagePullBackOff, pending too long), the warning event rate, pending
// PersistentVolumeClaims, control-plane CA/serving certificate expiry
// (heuristics for kubeadm, k3s and RKE2, as far as readable) and node/pod
// resource usage from metrics.k8s.io (optional: missing metrics-server only
// marks metrics unavailable). Health is classified per cluster (Classify),
// kept in memory, persisted in k8s_cluster_health and streamed to watchers;
// usage samples go to the k8s_metrics hypertable. The monitor is also the
// alerts.K8sSource of the Kubernetes alert rules.
package k8smonitor

import (
	"errors"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

// Duration is a JSON duration ("1m").
type Duration = k8sconfig.Duration

// Config is the "k8s_monitoring" section of panel.json.
type Config struct {
	// Enabled starts the periodic collection.
	Enabled bool `json:"enabled"`
	// Interval between collections (default 1m).
	Interval Duration `json:"interval"`
	// CollectTimeout bounds one cluster collection (default 30s).
	CollectTimeout Duration `json:"collect_timeout"`
	// Concurrency is the number of clusters collected in parallel (default 4).
	Concurrency int `json:"concurrency"`
	// StaleAfter: older health counts as unknown (alerts neither open nor
	// resolve; default 5m).
	StaleAfter Duration `json:"stale_after"`

	// PendingTooLong: pods and PVCs pending longer are problems (default 10m).
	PendingTooLong Duration `json:"pending_too_long"`
	// WarningEventsWindow is the window of the warning event rate (default 10m).
	WarningEventsWindow Duration `json:"warning_events_window"`
	// WarningEventsPerMinute above this rate is a problem (default 10).
	WarningEventsPerMinute float64 `json:"warning_events_per_minute"`
	// CertWarnDays / CertCriticalDays: certificate expiry thresholds
	// (defaults 30 / 7).
	CertWarnDays     int `json:"cert_warn_days"`
	CertCriticalDays int `json:"cert_critical_days"`
	// Certificates enables the certificate heuristics (default true).
	Certificates bool `json:"certificates"`
	// Metrics reads node usage from metrics.k8s.io; PodMetrics also pod usage
	// (stored per pod: up to MaxPods rows per collection).
	Metrics    bool `json:"metrics"`
	PodMetrics bool `json:"pod_metrics"`

	// Limits for untrusted cluster data per collection.
	MaxNodes  int `json:"max_nodes"`
	MaxPods   int `json:"max_pods"`
	MaxEvents int `json:"max_events"`
	MaxPVCs   int `json:"max_pvcs"`
	// MaxProblems kept per cluster in the health document (default 500; counts
	// cover all).
	MaxProblems int `json:"max_problems"`

	// Queries: MaxSeries per QueryClusterMetrics (default 50), MaxQueryPoints
	// per series (default 1000), MaxQueryRange (default 31 days).
	MaxSeries      int      `json:"max_series"`
	MaxQueryPoints int      `json:"max_query_points"`
	MaxQueryRange  Duration `json:"max_query_range"`

	// Retention of k8s_metrics (default 14 days); CompressAfter enables
	// TimescaleDB compression (default 2 days, 0 = off); CleanupInterval of
	// the plain-PostgreSQL cleanup (default 1h).
	Retention       Duration `json:"retention"`
	CompressAfter   Duration `json:"compress_after"`
	CleanupInterval Duration `json:"cleanup_interval"`
}

// Defaults returns the default configuration.
func Defaults() Config {
	d := k8sconfig.D
	return Config{
		Enabled: true, Interval: d(time.Minute), CollectTimeout: d(30 * time.Second), Concurrency: 4,
		StaleAfter: d(5 * time.Minute), PendingTooLong: d(10 * time.Minute), WarningEventsWindow: d(10 * time.Minute),
		WarningEventsPerMinute: 10, CertWarnDays: 30, CertCriticalDays: 7, Certificates: true, Metrics: true, PodMetrics: true,
		MaxNodes: 1000, MaxPods: 20000, MaxEvents: 5000, MaxPVCs: 5000, MaxProblems: 500,
		MaxSeries: 50, MaxQueryPoints: 1000, MaxQueryRange: d(31 * 24 * time.Hour),
		Retention: d(14 * 24 * time.Hour), CompressAfter: d(2 * 24 * time.Hour), CleanupInterval: d(time.Hour),
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	chk := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New("k8s_monitoring."+msg))
		}
	}
	chk(c.Interval.Duration >= 10*time.Second && c.Interval.Duration <= time.Hour, "interval must be between 10s and 1h")
	chk(c.CollectTimeout.Duration >= time.Second && c.CollectTimeout.Duration <= c.Interval.Duration*5, "collect_timeout must be between 1s and 5 intervals")
	chk(c.Concurrency >= 1 && c.Concurrency <= 64, "concurrency must be between 1 and 64")
	chk(c.StaleAfter.Duration >= c.Interval.Duration, "stale_after must be at least the interval")
	chk(c.PendingTooLong.Duration >= time.Minute, "pending_too_long must be at least 1m")
	chk(c.WarningEventsWindow.Duration >= time.Minute && c.WarningEventsWindow.Duration <= 24*time.Hour, "warning_events_window must be between 1m and 24h")
	chk(c.WarningEventsPerMinute > 0, "warning_events_per_minute must be positive")
	chk(c.CertCriticalDays >= 1 && c.CertWarnDays >= c.CertCriticalDays && c.CertWarnDays <= 365, "cert days must satisfy 1 <= cert_critical_days <= cert_warn_days <= 365")
	chk(c.MaxNodes >= 1 && c.MaxNodes <= 10000, "max_nodes must be between 1 and 10000")
	chk(c.MaxPods >= 1 && c.MaxPods <= 200000, "max_pods must be between 1 and 200000")
	chk(c.MaxEvents >= 1 && c.MaxEvents <= 100000, "max_events must be between 1 and 100000")
	chk(c.MaxPVCs >= 1 && c.MaxPVCs <= 100000, "max_pvcs must be between 1 and 100000")
	chk(c.MaxProblems >= 10 && c.MaxProblems <= 10000, "max_problems must be between 10 and 10000")
	chk(c.MaxSeries >= 1 && c.MaxSeries <= 500, "max_series must be between 1 and 500")
	chk(c.MaxQueryPoints >= 10 && c.MaxQueryPoints <= 10000, "max_query_points must be between 10 and 10000")
	chk(c.MaxQueryRange.Duration >= time.Hour, "max_query_range must be at least 1h")
	chk(c.Retention.Duration >= time.Hour, "retention must be at least 1h")
	chk(c.CompressAfter.Duration == 0 || (c.CompressAfter.Duration >= time.Hour && c.CompressAfter.Duration < c.Retention.Duration),
		"compress_after must be 0 or between 1h and the retention")
	chk(c.CleanupInterval.Duration >= time.Minute, "cleanup_interval must be at least 1m")
	return errors.Join(errs...)
}

// DefaultConfig returns the defaults (config.Default pattern).
func DefaultConfig() Config { return Defaults() }
