package clustertools

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// Tool names (config keys, ClusterToolCommandResult.tool).
const (
	ToolPve           = "pve"
	ToolCeph          = "ceph"
	ToolKeepalived    = "keepalived"
	ToolPatroni       = "patroni"
	ToolRedisSentinel = "redis_sentinel"
)

// Hard limits.
const (
	maxTimeoutSeconds   = 3600
	maxOutputLimit      = 4 << 20
	maxInstancesLimit   = 64
	maxOsdIDLimit       = 1 << 20
	maxResponseLimit    = 16 << 20
	defaultBackupsKept  = 5
	maxBackupsKeptLimit = 100
)

// Config is the "clustertools" section of agent.json. Whether the cluster
// tool actions are allowed at all is controlled by the local policy
// capability "clustertools"; the section can additionally switch off single
// tools and make all tools read-only.
//
//	"clustertools": {
//	  "read_only": false,
//	  "command_timeout_seconds": 60,
//	  "max_output_bytes": 65536,
//	  "systemctl_path": "/usr/bin/systemctl",
//	  "pve":   {"enabled": true, "pvecm_path": "/usr/bin/pvecm", "pvesh_path": "/usr/bin/pvesh", "join_timeout_seconds": 600},
//	  "ceph":  {"enabled": true, "ceph_path": "/usr/bin/ceph", "max_osd_id": 65535},
//	  "keepalived": {"enabled": true, "config_path": "/etc/keepalived/keepalived.conf", ...},
//	  "patroni": {"enabled": true, "allowed_urls": ["http://127.0.0.1:8008"]},
//	  "redis_sentinel": {"enabled": true, "redis_cli_path": "/usr/bin/redis-cli", "host": "127.0.0.1", "port": 26379}
//	}
type Config struct {
	// ReadOnly allows only status/list operations.
	ReadOnly bool `json:"read_only"`
	// CommandTimeoutSeconds bounds ordinary commands and HTTP requests.
	CommandTimeoutSeconds int `json:"command_timeout_seconds"`
	// MaxOutputBytes bounds the stdout/stderr kept of a command (and the
	// output returned to the panel).
	MaxOutputBytes int `json:"max_output_bytes"`
	// SystemctlPath is the absolute path of systemctl.
	SystemctlPath string `json:"systemctl_path"`

	Pve           PveConfig           `json:"pve"`
	Ceph          CephConfig          `json:"ceph"`
	Keepalived    KeepalivedConf      `json:"keepalived"`
	Patroni       PatroniConfig       `json:"patroni"`
	RedisSentinel RedisSentinelConfig `json:"redis_sentinel"`
}

// PveConfig configures the Proxmox VE tools.
type PveConfig struct {
	Enabled   bool   `json:"enabled"`
	PvecmPath string `json:"pvecm_path"`
	PveshPath string `json:"pvesh_path"`
	// JoinTimeoutSeconds bounds pvecm create/add (the join restarts
	// pve-cluster and corosync and can take minutes).
	JoinTimeoutSeconds int `json:"join_timeout_seconds"`
}

// CephConfig configures the Ceph tools.
type CephConfig struct {
	Enabled  bool   `json:"enabled"`
	CephPath string `json:"ceph_path"`
	// ConfPath is passed as "--conf" when set (default: ceph's own default).
	ConfPath string `json:"conf_path,omitempty"`
	// ClientID is passed as "--id" when set (default: client.admin).
	ClientID string `json:"client_id,omitempty"`
	// MaxOsdID bounds OSD ids in actions.
	MaxOsdID int `json:"max_osd_id"`
	// OsdUnitTemplate is the systemd unit stopped by CephOsdPurge.stop_daemon;
	// "{id}" is replaced by the OSD id.
	OsdUnitTemplate string `json:"osd_unit_template"`
}

// KeepalivedConf configures keepalived.
type KeepalivedConf struct {
	Enabled bool `json:"enabled"`
	// KeepalivedPath is used for "keepalived -t -f <file>"; if the binary
	// does not exist the test is skipped (KeepalivedRenderResult.tested=false)
	// unless RequireConfigTest is set.
	KeepalivedPath    string `json:"keepalived_path"`
	RequireConfigTest bool   `json:"require_config_test"`
	ConfigPath        string `json:"config_path"`
	// BackupsKept is the number of keepalived.conf.zenitdeck-<time>.bak
	// files kept next to the configuration.
	BackupsKept int `json:"backups_kept"`
	// StatePath stores the last rendered configuration (without auth_pass)
	// for KeepalivedStatus.
	StatePath string `json:"state_path"`
	Unit      string `json:"unit"`
	// MaxInstances bounds KeepalivedConfig.instances.
	MaxInstances int `json:"max_instances"`
}

// PatroniConfig configures access to the local Patroni REST API.
type PatroniConfig struct {
	Enabled bool `json:"enabled"`
	// AllowedURLs are the base URLs (scheme://host:port) an action may name;
	// the first is the default. Only loopback hosts are accepted unless
	// AllowNonLoopback is set.
	AllowedURLs      []string `json:"allowed_urls"`
	AllowNonLoopback bool     `json:"allow_non_loopback,omitempty"`
	// Username and PasswordFile configure HTTP basic auth
	// (restapi.authentication in patroni.yml). The file holds only the password.
	Username     string `json:"username,omitempty"`
	PasswordFile string `json:"password_file,omitempty"`
	// CAFile is a PEM bundle for https URLs (default: system roots).
	CAFile string `json:"ca_file,omitempty"`
	// MaxResponseBytes bounds a REST response.
	MaxResponseBytes int `json:"max_response_bytes"`
}

// RedisSentinelConfig configures redis-cli access to the local Sentinel.
type RedisSentinelConfig struct {
	Enabled      bool   `json:"enabled"`
	RedisCliPath string `json:"redis_cli_path"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	// PasswordFile holds the Sentinel password (passed to redis-cli via the
	// REDISCLI_AUTH environment variable, never on the command line).
	PasswordFile string `json:"password_file,omitempty"`
	// TLS adds "--tls" and, if set, "--cacert CAFile".
	TLS    bool   `json:"tls,omitempty"`
	CAFile string `json:"ca_file,omitempty"`
	// MaxMasters bounds the masters queried for CKQUORUM.
	MaxMasters int `json:"max_masters"`
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		CommandTimeoutSeconds: 60,
		MaxOutputBytes:        64 << 10,
		SystemctlPath:         "/usr/bin/systemctl",
		Pve: PveConfig{
			Enabled:            true,
			PvecmPath:          "/usr/bin/pvecm",
			PveshPath:          "/usr/bin/pvesh",
			JoinTimeoutSeconds: 600,
		},
		Ceph: CephConfig{
			Enabled:         true,
			CephPath:        "/usr/bin/ceph",
			MaxOsdID:        65535,
			OsdUnitTemplate: "ceph-osd@{id}.service",
		},
		Keepalived: KeepalivedConf{
			Enabled:        true,
			KeepalivedPath: "/usr/sbin/keepalived",
			ConfigPath:     "/etc/keepalived/keepalived.conf",
			BackupsKept:    defaultBackupsKept,
			StatePath:      "/var/lib/zenitdeck/clustertools/keepalived.json",
			Unit:           "keepalived.service",
			MaxInstances:   16,
		},
		Patroni: PatroniConfig{
			Enabled:          true,
			AllowedURLs:      []string{"http://127.0.0.1:8008"},
			MaxResponseBytes: 1 << 20,
		},
		RedisSentinel: RedisSentinelConfig{
			Enabled:      true,
			RedisCliPath: "/usr/bin/redis-cli",
			Host:         "127.0.0.1",
			Port:         26379,
			MaxMasters:   32,
		},
	}
}

// Validate checks the configuration.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.CommandTimeoutSeconds < 1 || c.CommandTimeoutSeconds > maxTimeoutSeconds {
		add("clustertools.command_timeout_seconds must be 1..%d", maxTimeoutSeconds)
	}
	if c.MaxOutputBytes < 1024 || c.MaxOutputBytes > maxOutputLimit {
		add("clustertools.max_output_bytes must be 1024..%d", maxOutputLimit)
	}
	abs := func(key, p string, required bool) {
		if p == "" {
			if required {
				add("clustertools.%s is required", key)
			}
			return
		}
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			add("clustertools.%s must be a clean absolute path", key)
		}
	}
	abs("systemctl_path", c.SystemctlPath, true)
	if c.Pve.Enabled {
		abs("pve.pvecm_path", c.Pve.PvecmPath, true)
		abs("pve.pvesh_path", c.Pve.PveshPath, false)
		if c.Pve.JoinTimeoutSeconds < 1 || c.Pve.JoinTimeoutSeconds > maxTimeoutSeconds {
			add("clustertools.pve.join_timeout_seconds must be 1..%d", maxTimeoutSeconds)
		}
	}
	if c.Ceph.Enabled {
		abs("ceph.ceph_path", c.Ceph.CephPath, true)
		abs("ceph.conf_path", c.Ceph.ConfPath, false)
		if c.Ceph.ClientID != "" && !cephClientIDRe.MatchString(c.Ceph.ClientID) {
			add("clustertools.ceph.client_id is invalid")
		}
		if c.Ceph.MaxOsdID < 0 || c.Ceph.MaxOsdID > maxOsdIDLimit {
			add("clustertools.ceph.max_osd_id must be 0..%d", maxOsdIDLimit)
		}
		if u := strings.ReplaceAll(c.Ceph.OsdUnitTemplate, "{id}", "0"); !unitNameRe.MatchString(u) || !strings.Contains(c.Ceph.OsdUnitTemplate, "{id}") {
			add("clustertools.ceph.osd_unit_template must be a unit name containing {id}")
		}
	}
	if c.Keepalived.Enabled {
		k := c.Keepalived
		abs("keepalived.keepalived_path", k.KeepalivedPath, k.RequireConfigTest)
		abs("keepalived.config_path", k.ConfigPath, true)
		abs("keepalived.state_path", k.StatePath, true)
		if k.BackupsKept < 0 || k.BackupsKept > maxBackupsKeptLimit {
			add("clustertools.keepalived.backups_kept must be 0..%d", maxBackupsKeptLimit)
		}
		if !unitNameRe.MatchString(k.Unit) {
			add("clustertools.keepalived.unit is not a valid unit name")
		}
		if k.MaxInstances < 1 || k.MaxInstances > maxInstancesLimit {
			add("clustertools.keepalived.max_instances must be 1..%d", maxInstancesLimit)
		}
	}
	if c.Patroni.Enabled {
		p := c.Patroni
		if len(p.AllowedURLs) == 0 {
			add("clustertools.patroni.allowed_urls must not be empty")
		}
		for _, u := range p.AllowedURLs {
			if _, err := parseBaseURL(u, p.AllowNonLoopback); err != nil {
				add("clustertools.patroni.allowed_urls: %v", err)
			}
		}
		if (p.Username == "") != (p.PasswordFile == "") {
			add("clustertools.patroni.username and password_file must be set together")
		}
		if p.Username != "" && (len(p.Username) > 128 || strings.ContainsAny(p.Username, ":\r\n")) {
			add("clustertools.patroni.username is invalid")
		}
		abs("patroni.password_file", p.PasswordFile, false)
		abs("patroni.ca_file", p.CAFile, false)
		if p.MaxResponseBytes < 1024 || p.MaxResponseBytes > maxResponseLimit {
			add("clustertools.patroni.max_response_bytes must be 1024..%d", maxResponseLimit)
		}
	}
	if c.RedisSentinel.Enabled {
		r := c.RedisSentinel
		abs("redis_sentinel.redis_cli_path", r.RedisCliPath, true)
		if !validHost(r.Host) {
			add("clustertools.redis_sentinel.host is invalid")
		}
		if r.Port < 1 || r.Port > 65535 {
			add("clustertools.redis_sentinel.port must be 1..65535")
		}
		abs("redis_sentinel.password_file", r.PasswordFile, false)
		abs("redis_sentinel.ca_file", r.CAFile, false)
		if r.CAFile != "" && !r.TLS {
			add("clustertools.redis_sentinel.ca_file requires tls")
		}
		if r.MaxMasters < 1 || r.MaxMasters > 1024 {
			add("clustertools.redis_sentinel.max_masters must be 1..1024")
		}
	}
	return errors.Join(errs...)
}

// parseBaseURL parses a Patroni base URL: http(s)://host:port without
// user info, query or fragment; the path may only be empty or "/".
func parseBaseURL(raw string, allowNonLoopback bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid url %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("url %q: scheme must be http or https", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Opaque != "" {
		return nil, fmt.Errorf("url %q: only scheme://host:port is allowed", raw)
	}
	if u.Hostname() == "" || !validHost(u.Hostname()) {
		return nil, fmt.Errorf("url %q: invalid host", raw)
	}
	if !allowNonLoopback && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("url %q: host must be loopback (set allow_non_loopback)", raw)
	}
	u.Path = ""
	return u, nil
}
