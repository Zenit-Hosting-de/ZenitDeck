package provisioning

import (
	"errors"
	"fmt"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Duration is a JSON duration string ("15m").
type Duration = jobs.Duration

// DistributionConfig configures one distribution.
type DistributionConfig struct {
	// Versions that may be installed and upgraded to. Nothing is hard-wired:
	// an empty list disables the distribution for new clusters. The node
	// agents must allow the same versions locally (agent.json).
	Versions []string `json:"versions"`
}

// Timeouts bound the steps of a run.
type Timeouts struct {
	Preflight Duration `json:"preflight"`
	Status    Duration `json:"status"`
	Install   Duration `json:"install"`
	Upgrade   Duration `json:"upgrade"`
	NodeReady Duration `json:"node_ready"`
	Snapshot  Duration `json:"snapshot"`
	Restore   Duration `json:"restore"`
	Bootstrap Duration `json:"bootstrap"`
	Uninstall Duration `json:"uninstall"`
	Action    Duration `json:"action"`
}

// Config is the "provisioning" section of the panel configuration. Missing
// fields keep the DefaultConfig values.
type Config struct {
	// ArtifactMirrorURL is shown in the wizard (informative): the node agents
	// download k3s/RKE2 from the artifact base URL configured locally in their
	// agent.json, which must point to the same mirror. Empty = upstream.
	ArtifactMirrorURL string             `json:"artifact_mirror_url"`
	K3s               DistributionConfig `json:"k3s"`
	RKE2              DistributionConfig `json:"rke2"`
	// SupportedOS are inventory os_id values accepted by the preflight
	// (empty = no restriction); SupportedArch likewise ("amd64", "arm64").
	SupportedOS   []string `json:"supported_os"`
	SupportedArch []string `json:"supported_arch"`
	// Minimum resources per role (preflight; blocking for control-plane).
	MinControlPlaneCPU       int `json:"min_control_plane_cpu"`
	MinControlPlaneMemoryMiB int `json:"min_control_plane_memory_mib"`
	MinWorkerCPU             int `json:"min_worker_cpu"`
	MinWorkerMemoryMiB       int `json:"min_worker_memory_mib"`
	// MaxNodes bounds a cluster.
	MaxNodes int `json:"max_nodes"`
	// PreflightConcurrency bounds parallel preflight/status actions.
	PreflightConcurrency int `json:"preflight_concurrency"`
	// PlanTTL: a plan must be confirmed within this time.
	PlanTTL Duration `json:"plan_ttl"`
	// RunTimeout bounds a whole run (job timeout).
	RunTimeout Duration `json:"run_timeout"`
	// WaitPollInterval is the polling interval of node health checks.
	WaitPollInterval Duration `json:"wait_poll_interval"`
	// SweepInterval: how often the sweeper job runs (snapshot sync, plan
	// expiry, orphaned runs); SnapshotSyncInterval: how often the snapshots
	// of one cluster are synced; MaxSyncsPerSweep bounds one sweep.
	SweepInterval        Duration `json:"sweep_interval"`
	SnapshotSyncInterval Duration `json:"snapshot_sync_interval"`
	MaxSyncsPerSweep     int      `json:"max_syncs_per_sweep"`
	Timeouts             Timeouts `json:"timeouts"`
}

// DefaultConfig returns the defaults (no versions: provisioning is disabled
// until versions are configured).
func DefaultConfig() Config {
	m := func(d time.Duration) Duration { return Duration{Duration: d} }
	return Config{
		SupportedOS:        []string{"ubuntu", "debian", "rocky", "almalinux", "rhel", "centos", "opensuse-leap", "sles"},
		SupportedArch:      []string{"amd64", "arm64"},
		MinControlPlaneCPU: 2, MinControlPlaneMemoryMiB: 2048, MinWorkerCPU: 1, MinWorkerMemoryMiB: 1024,
		MaxNodes: 100, PreflightConcurrency: 16,
		PlanTTL: m(30 * time.Minute), RunTimeout: m(12 * time.Hour), WaitPollInterval: m(5 * time.Second),
		SweepInterval: m(5 * time.Minute), SnapshotSyncInterval: m(15 * time.Minute), MaxSyncsPerSweep: 50,
		Timeouts: Timeouts{
			Preflight: m(time.Minute), Status: m(20 * time.Second), Install: m(20 * time.Minute), Upgrade: m(20 * time.Minute),
			NodeReady: m(10 * time.Minute), Snapshot: m(10 * time.Minute), Restore: m(30 * time.Minute),
			Bootstrap: m(5 * time.Minute), Uninstall: m(10 * time.Minute), Action: m(2 * time.Minute),
		},
	}
}

// Options returns the provider options of a distribution.
func (c Config) Options(dist string) kubedist.Options {
	versions := c.K3s.Versions
	if dist == kubedist.TypeRKE2 {
		versions = c.RKE2.Versions
	}
	t := c.Timeouts
	return kubedist.Options{
		Versions: append([]string(nil), versions...), ArtifactMirrorURL: c.ArtifactMirrorURL,
		SupportedOS: append([]string(nil), c.SupportedOS...), SupportedArch: append([]string(nil), c.SupportedArch...),
		MinControlPlaneCPU: c.MinControlPlaneCPU, MinControlPlaneMemoryMiB: c.MinControlPlaneMemoryMiB,
		MinWorkerCPU: c.MinWorkerCPU, MinWorkerMemoryMiB: c.MinWorkerMemoryMiB,
		MaxNodes: c.MaxNodes, PreflightConcurrency: c.PreflightConcurrency,
		PreflightTimeout: t.Preflight.Duration, StatusTimeout: t.Status.Duration,
		InstallTimeout: t.Install.Duration, UpgradeTimeout: t.Upgrade.Duration, NodeReadyTimeout: t.NodeReady.Duration,
		SnapshotTimeout: t.Snapshot.Duration, RestoreTimeout: t.Restore.Duration, BootstrapTimeout: t.Bootstrap.Duration,
		UninstallTimeout: t.Uninstall.Duration, ActionTimeout: t.Action.Duration,
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if err := c.Options(kubedist.TypeK3s).Validate(kubedist.K3s()); err != nil {
		errs = append(errs, fmt.Errorf("provisioning (k3s): %w", err))
	}
	if err := c.Options(kubedist.TypeRKE2).Validate(kubedist.RKE2()); err != nil {
		errs = append(errs, fmt.Errorf("provisioning (rke2): %w", err))
	}
	for name, d := range map[string]struct {
		v        time.Duration
		min, max time.Duration
	}{
		"plan_ttl":               {c.PlanTTL.Duration, time.Minute, 24 * time.Hour},
		"run_timeout":            {c.RunTimeout.Duration, 10 * time.Minute, 72 * time.Hour},
		"wait_poll_interval":     {c.WaitPollInterval.Duration, 100 * time.Millisecond, time.Minute},
		"sweep_interval":         {c.SweepInterval.Duration, time.Second, 24 * time.Hour},
		"snapshot_sync_interval": {c.SnapshotSyncInterval.Duration, time.Second, 7 * 24 * time.Hour},
	} {
		if d.v < d.min || d.v > d.max {
			errs = append(errs, fmt.Errorf("provisioning.%s must be between %s and %s", name, d.min, d.max))
		}
	}
	if c.MaxSyncsPerSweep < 1 || c.MaxSyncsPerSweep > 10000 {
		errs = append(errs, errors.New("provisioning.max_syncs_per_sweep must be between 1 and 10000"))
	}
	return errors.Join(errs...)
}
