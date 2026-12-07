package clustertools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Duration is a time.Duration encoded as a Go duration string ("30s").
type Duration struct{ time.Duration }

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("duration must be a string like \"30s\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q", truncate(s, 32))
	}
	d.Duration = v
	return nil
}

// Config is the panel configuration section "cluster_plugins".
type Config struct {
	// StatusTimeout bounds one status action on one member.
	StatusTimeout Duration `json:"status_timeout"`
	// ActionTimeout bounds one state-changing action (out/in, switchover,
	// failover, purge) issued through ClusterPluginService.
	ActionTimeout Duration `json:"action_timeout"`
	// Concurrency is the maximum number of parallel agent actions of one
	// status or preflight request.
	Concurrency int `json:"concurrency"`
	// MaxMembers bounds the members a plan may contain.
	MaxMembers int `json:"max_members"`
	// PlanSecretTTL bounds how long a secret given to ExecutePlan (Proxmox
	// VE root password) is kept in panel memory for a queued plan job.
	PlanSecretTTL Duration `json:"plan_secret_ttl"`

	Proxmox    ProxmoxConfig    `json:"proxmox"`
	Ceph       CephConfig       `json:"ceph"`
	Keepalived KeepalivedConfig `json:"keepalived"`
	Patroni    PatroniConfig    `json:"patroni"`
	Redis      RedisConfig      `json:"redis"`
}

// ProxmoxConfig configures the proxmox provider.
type ProxmoxConfig struct {
	// CreateTimeout / JoinTimeout / DelNodeTimeout bound the plan steps.
	CreateTimeout  Duration `json:"create_timeout"`
	JoinTimeout    Duration `json:"join_timeout"`
	DelNodeTimeout Duration `json:"delnode_timeout"`
	// SettleWait is the pause after each join before the next one (corosync
	// and pmxcfs settle).
	SettleWait Duration `json:"settle_wait"`
}

// CephConfig configures the ceph provider.
type CephConfig struct {
	// SafeToDestroyTimeout is how long a removal plan waits (polling
	// "ceph osd safe-to-destroy") for the rebalance after marking OSDs out.
	SafeToDestroyTimeout Duration `json:"safe_to_destroy_timeout"`
	// SafeToDestroyPoll is the poll interval of that wait.
	SafeToDestroyPoll Duration `json:"safe_to_destroy_poll"`
	// PurgeTimeout bounds one purge (daemon stop + checks + purge).
	PurgeTimeout Duration `json:"purge_timeout"`
	// MaxOSDID is the highest accepted OSD id (also checked by the agent).
	MaxOSDID int `json:"max_osd_id"`
}

// KeepalivedConfig configures the ha-keepalived provider.
type KeepalivedConfig struct {
	// Unit is the systemd unit of keepalived.
	Unit string `json:"unit"`
	// RenderTimeout bounds one render (incl. keepalived -t and reload).
	RenderTimeout Duration `json:"render_timeout"`
	// MaxInstances bounds the VRRP instances of a cluster.
	MaxInstances int `json:"max_instances"`
}

// PatroniConfig configures the ha-patroni provider.
type PatroniConfig struct {
	// MaxLagBytes: replicas with more lag make the cluster degraded.
	MaxLagBytes int64 `json:"max_lag_bytes"`
}

// RedisConfig configures the ha-redis-sentinel provider (currently no options
// beyond the shared ones; kept for symmetry and future settings).
type RedisConfig struct {
	// MinSentinels: fewer reachable sentinels make the cluster degraded.
	MinSentinels int `json:"min_sentinels"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		StatusTimeout: Duration{15 * time.Second},
		ActionTimeout: Duration{2 * time.Minute},
		Concurrency:   8,
		MaxMembers:    64,
		PlanSecretTTL: Duration{time.Hour},
		Proxmox: ProxmoxConfig{CreateTimeout: Duration{5 * time.Minute}, JoinTimeout: Duration{10 * time.Minute},
			DelNodeTimeout: Duration{5 * time.Minute}, SettleWait: Duration{30 * time.Second}},
		Ceph: CephConfig{SafeToDestroyTimeout: Duration{12 * time.Hour}, SafeToDestroyPoll: Duration{30 * time.Second},
			PurgeTimeout: Duration{5 * time.Minute}, MaxOSDID: 9999},
		Keepalived: KeepalivedConfig{Unit: "keepalived.service", RenderTimeout: Duration{2 * time.Minute}, MaxInstances: 16},
		Patroni:    PatroniConfig{MaxLagBytes: 16 << 20},
		Redis:      RedisConfig{MinSentinels: 3},
	}
}

// ParseConfig decodes a configuration strictly on top of the defaults and
// validates it. Empty input returns the defaults.
func ParseConfig(raw []byte) (Config, error) {
	c := DefaultConfig()
	if len(bytes.TrimSpace(raw)) == 0 {
		return c, nil
	}
	if err := strictDecode(raw, &c); err != nil {
		return c, fmt.Errorf("cluster_plugins: %w", err)
	}
	return c, c.Validate()
}

func between(name string, d Duration, lo, hi time.Duration) error {
	if d.Duration < lo || d.Duration > hi {
		return fmt.Errorf("cluster_plugins: %s must be between %s and %s", name, lo, hi)
	}
	return nil
}

// Validate checks the ranges.
func (c Config) Validate() error {
	checks := []error{
		between("status_timeout", c.StatusTimeout, time.Second, 5*time.Minute),
		between("action_timeout", c.ActionTimeout, 5*time.Second, 30*time.Minute),
		between("plan_secret_ttl", c.PlanSecretTTL, time.Minute, 24*time.Hour),
		between("proxmox.create_timeout", c.Proxmox.CreateTimeout, 10*time.Second, time.Hour),
		between("proxmox.join_timeout", c.Proxmox.JoinTimeout, 10*time.Second, time.Hour),
		between("proxmox.delnode_timeout", c.Proxmox.DelNodeTimeout, 10*time.Second, time.Hour),
		between("proxmox.settle_wait", c.Proxmox.SettleWait, 0, 10*time.Minute),
		between("ceph.safe_to_destroy_timeout", c.Ceph.SafeToDestroyTimeout, time.Minute, 7*24*time.Hour),
		between("ceph.safe_to_destroy_poll", c.Ceph.SafeToDestroyPoll, time.Second, 10*time.Minute),
		between("ceph.purge_timeout", c.Ceph.PurgeTimeout, 10*time.Second, time.Hour),
		between("keepalived.render_timeout", c.Keepalived.RenderTimeout, 5*time.Second, 30*time.Minute),
	}
	for _, err := range checks {
		if err != nil {
			return err
		}
	}
	switch {
	case c.Concurrency < 1 || c.Concurrency > 128:
		return errors.New("cluster_plugins: concurrency must be between 1 and 128")
	case c.MaxMembers < 1 || c.MaxMembers > 1024:
		return errors.New("cluster_plugins: max_members must be between 1 and 1024")
	case c.Ceph.MaxOSDID < 0 || c.Ceph.MaxOSDID > 1<<20:
		return errors.New("cluster_plugins: ceph.max_osd_id must be between 0 and 1048576")
	case c.Ceph.SafeToDestroyPoll.Duration > c.Ceph.SafeToDestroyTimeout.Duration:
		return errors.New("cluster_plugins: ceph.safe_to_destroy_poll must not exceed safe_to_destroy_timeout")
	case !unitRe.MatchString(c.Keepalived.Unit):
		return errors.New("cluster_plugins: keepalived.unit must be a systemd service name")
	case c.Keepalived.MaxInstances < 1 || c.Keepalived.MaxInstances > 64:
		return errors.New("cluster_plugins: keepalived.max_instances must be between 1 and 64")
	case c.Patroni.MaxLagBytes < 0:
		return errors.New("cluster_plugins: patroni.max_lag_bytes must not be negative")
	case c.Redis.MinSentinels < 1 || c.Redis.MinSentinels > 64:
		return errors.New("cluster_plugins: redis.min_sentinels must be between 1 and 64")
	}
	return nil
}

// strictDecode decodes JSON with unknown fields and trailing data as errors.
func strictDecode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// DecodeTypeConfig strictly decodes a cluster type configuration into v.
// Empty input leaves v unchanged.
func DecodeTypeConfig(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := strictDecode(raw, v); err != nil {
		return fmt.Errorf("invalid cluster configuration: %w", err)
	}
	return nil
}
