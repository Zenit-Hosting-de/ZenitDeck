// Package config loads the panel configuration from a JSON file with
// environment variable overrides for every secret and deployment specific value.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/apitokens"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clusterapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smonitor"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/nodes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/velero"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8sresourcesapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/maintenance"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/playbooks"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioning"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/serviceunits"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
)

// Config is the panel configuration.
type Config struct {
	// PublicURL is the externally reachable base URL of the panel, e.g. https://deck.example.org.
	PublicURL string `json:"public_url"`

	HTTP    HTTPConfig    `json:"http"`
	Agent   AgentConfig   `json:"agent"`
	DB      DBConfig      `json:"database"`
	Secrets SecretsConfig `json:"secrets"`
	Auth    AuthConfig    `json:"auth"`
	Enroll  EnrollConfig  `json:"enroll"`
	// Telemetry configures the listener for the panel's own Prometheus metrics.
	Telemetry TelemetryConfig `json:"telemetry"`
	// Metrics configures metric ingestion, retention and queries.
	Metrics metrics.Config `json:"metrics"`
	// Streams configures agent data streams (log follow, terminal).
	Streams streams.Config `json:"streams"`
	// ServiceUnits configures systemd unit management and journal access.
	ServiceUnits serviceunits.Config `json:"service_units"`
	// Jobs configures the persistent job engine.
	Jobs jobs.Config `json:"jobs"`
	// Updates configures package updates and reboots.
	Updates updates.Config `json:"updates"`
	// Rollout configures staged rollouts over logical clusters.
	Rollout rollout.Config `json:"rollout"`
	// Drift configures the configuration drift checks of logical clusters.
	Drift drift.Config `json:"drift"`
	// Maintenance configures server maintenance windows.
	Maintenance maintenance.Config `json:"maintenance"`
	// Clusters configures the logical cluster API.
	Clusters clusterapi.Config `json:"clusters"`
	// Alerts configures alert evaluation and notifications.
	Alerts alerts.Config `json:"alerts"`
	// Terminal configures the web terminal.
	Terminal terminal.Config `json:"terminal"`
	// Accounts configures Linux user and SSH key management.
	Accounts accounts.Config `json:"accounts"`
	// Firewall configures firewall planning and rollback-protected applies.
	Firewall firewall.Config `json:"firewall"`
	// Kubernetes configures cluster import, the cluster agent tunnel, the
	// kubeconfig proxy and RBAC.
	Kubernetes k8sconfig.Config `json:"kubernetes"`
	// Provisioning configures k3s/RKE2 cluster provisioning and etcd snapshots.
	Provisioning provisioning.Config `json:"provisioning"`
	// Helm configures Helm repositories, charts and releases.
	Helm helm.Config `json:"helm"`
	// KubernetesInformers configures the shared watch caches of the
	// resource explorer.
	KubernetesInformers informers.Config `json:"kubernetes_informers"`
	// KubernetesResources configures the resource explorer API and pod exec.
	KubernetesResources k8sresourcesapi.Config `json:"kubernetes_resources"`
	// KubernetesNodes configures node management (cordon, drain, labels).
	KubernetesNodes nodes.Config `json:"kubernetes_nodes"`
	// K8sMonitoring configures the Kubernetes health monitoring and metrics.
	K8sMonitoring k8smonitor.Config `json:"k8s_monitoring"`

	// Containers configures Docker/Podman management and Compose stacks.
	Containers containers.Config `json:"containers"`
	// APITokens configures personal API tokens (CLI, automation).
	APITokens apitokens.Config `json:"api_tokens"`
	// Playbooks configures playbook definitions, plans and runs.
	Playbooks playbooks.Config `json:"playbooks"`
	// Gameservers configures gameserver instances and their console.
	Gameservers gameservers.Config `json:"gameservers"`
	// Backups configures backup targets, jobs, schedules and restore tests.
	Backups backups.Config `json:"backups"`
	// Velero configures the Velero view of Kubernetes clusters.
	Velero velero.Config `json:"velero"`
	// ClusterPlugins configures the Proxmox VE, Ceph and HA cluster types.
	ClusterPlugins clustertools.Config `json:"cluster_plugins"`

	// ReleasesDir holds mirrored, signed agent releases served to agents and install.sh.
	ReleasesDir string `json:"releases_dir"`
	// AgentVersion is the agent release install.sh installs by default.
	AgentVersion string `json:"agent_version"`

	Log LogConfig `json:"log"`
}

// HTTPConfig configures the public HTTPS listener (UI, API, enrollment).
type HTTPConfig struct {
	Listen string `json:"listen"`
	// TLSCertFile and TLSKeyFile point to the public certificate. When both are empty the
	// panel issues a certificate from its internal CA (agents accept it through CA pinning,
	// browsers will warn). TLS may also be terminated by a reverse proxy, see Insecure.
	TLSCertFile string `json:"tls_cert_file"`
	TLSKeyFile  string `json:"tls_key_file"`
	// Insecure serves plain HTTP. Only for setups where a reverse proxy terminates TLS
	// on the same host. Cookies are still marked Secure.
	Insecure bool `json:"insecure"`
	// TrustedProxies lists proxy addresses (single IPs or CIDR ranges) whose
	// X-Forwarded-For header is honored. Entries that do not parse are a
	// configuration error.
	TrustedProxies []string `json:"trusted_proxies"`
	// TLSReloadInterval is how often the files of tls_cert_file/tls_key_file
	// are checked for changes (modification time or size); a changed pair is
	// loaded without a restart (e.g. after certbot renewed it).
	TLSReloadInterval Duration `json:"tls_reload_interval"`
	// MaxBodyBytes limits API request bodies (the whole HTTP body and each
	// Connect request message) of every service outside the bulk class.
	MaxBodyBytes int64 `json:"max_body_bytes"`
	// MaxLargeBodyBytes is the request limit of the services that take bulk
	// documents: Kubernetes resource apply, Helm values, playbook
	// definitions and Compose files. It must be at least twice the largest
	// of the matching feature limits (JSON encoding escapes YAML/JSON text).
	MaxLargeBodyBytes int64 `json:"max_large_body_bytes"`
	// MaxResponseBytes bounds a single Connect response message (each message
	// of a stream); larger responses fail with resource_exhausted instead of
	// being buffered and sent.
	MaxResponseBytes int `json:"max_response_bytes"`
	// MaxHeaderBytes bounds the request header (HTTP/1.1) and the header
	// list (HTTP/2) of the public listener.
	MaxHeaderBytes int `json:"max_header_bytes"`
	// ReadHeaderTimeout bounds reading the request header. There is no
	// read or write timeout for the whole request: server streams
	// (WatchJob, FollowJournal, pod logs) and WebSockets (terminal, exec,
	// container logs) live much longer and have their own limits
	// (auth.max_stream_duration, streams.*, terminal.*).
	ReadHeaderTimeout Duration `json:"read_header_timeout"`
	// IdleTimeout closes keep-alive connections without an active request
	// (HTTP/2: without an open stream) after this time.
	IdleTimeout Duration `json:"idle_timeout"`
	// MaxConcurrentStreams bounds the concurrent HTTP/2 streams of one
	// client connection.
	MaxConcurrentStreams int `json:"max_concurrent_streams"`
	// ShutdownTimeout bounds the graceful shutdown of open requests and streams.
	ShutdownTimeout Duration `json:"shutdown_timeout"`
}

// AgentConfig configures the mTLS agent gateway.
type AgentConfig struct {
	Listen string `json:"listen"`
	// Endpoint is host:port agents dial. Defaults to the host of PublicURL and the listen port.
	Endpoint string `json:"endpoint"`
	// Hostnames are the DNS names / IPs placed in the gateway server certificate.
	Hostnames                []string `json:"hostnames"`
	HeartbeatIntervalSeconds uint32   `json:"heartbeat_interval_seconds"`
	MetricsIntervalSeconds   uint32   `json:"metrics_interval_seconds"`
	// OfflineAfterMissedHeartbeats marks a server offline after that many missed heartbeats.
	OfflineAfterMissedHeartbeats uint32   `json:"offline_after_missed_heartbeats"`
	CertValidity                 Duration `json:"cert_validity"`
	ActionTTL                    Duration `json:"action_ttl"`
	// HelloTimeout is how long a new connection may take to send its Hello message.
	HelloTimeout Duration `json:"hello_timeout"`
	// RenewalFraction is the share of the lifetime of the connected client
	// certificate that must have passed before the gateway issues a renewal
	// (agents ask at 2/3, identity.RenewalDue).
	RenewalFraction float64 `json:"renewal_fraction"`
	// RenewalSlack lets a renewal request arrive this much earlier than
	// RenewalFraction (clock differences between agent and panel).
	RenewalSlack Duration `json:"renewal_slack"`
	// RenewalMinInterval is the minimum time between two certificates issued
	// to the same agent (registration or renewal).
	RenewalMinInterval Duration `json:"renewal_min_interval"`
	// EventLogPerMinute bounds the agent Event records logged per connection
	// and minute; excess events are counted and summarized in one record.
	EventLogPerMinute int `json:"event_log_per_minute"`
	// SigningKeysReloadInterval is how often the panel checks the database for
	// rotated action signing keys ("zenitdeck-panel keys rotate") and pushes a
	// new key set to connected agents. SIGHUP reloads at once.
	SigningKeysReloadInterval Duration `json:"signing_keys_reload_interval"`
	// DBTimeout bounds every database call the gateway makes while handling an
	// agent message (heartbeat, inventory, certificate renewal), so that a
	// hung query or an exhausted pool cannot stall an agent's stream.
	DBTimeout Duration `json:"db_timeout"`
	// InventoryMinInterval is the minimum time between two Inventory
	// messages of an agent connection that are stored; earlier ones are
	// dropped (counted in zenitdeck_agent_messages_dropped_total).
	InventoryMinInterval Duration `json:"inventory_min_interval"`
	// CertRequestMinInterval is the minimum time between two certificate
	// renewal requests of an agent connection that are processed.
	CertRequestMinInterval Duration `json:"cert_request_min_interval"`
	// HandshakeTimeout bounds the TLS handshake of a new agent connection.
	HandshakeTimeout Duration `json:"handshake_timeout"`
	// MaxConnections bounds the open TCP connections of the agent listener
	// (handshakes included); further connections wait in the backlog.
	MaxConnections int `json:"max_connections"`
	// MaxStreamsPerConnection bounds the concurrent gRPC streams of one
	// agent connection (control stream plus data streams).
	MaxStreamsPerConnection uint32 `json:"max_streams_per_connection"`
	// MaxMessageBytes is the largest gRPC message accepted from an agent.
	MaxMessageBytes int `json:"max_message_bytes"`
	// MaxSendMessageBytes is the largest gRPC message sent to an agent. The
	// agents accept at most 8 MiB, so this cannot be raised beyond that.
	MaxSendMessageBytes int `json:"max_send_message_bytes"`
	// MaxHeaderListBytes bounds the HTTP/2 header list of an agent request.
	MaxHeaderListBytes uint32 `json:"max_header_list_bytes"`
	// KeepaliveMinTime is the shortest client ping interval tolerated; a
	// connection pinging more often is closed (GOAWAY too_many_pings).
	// Agents ping every 30 s.
	KeepaliveMinTime Duration `json:"keepalive_min_time"`
	// KeepaliveTime and KeepaliveTimeout: the gateway pings an idle
	// connection after KeepaliveTime and closes it when the ping is not
	// answered within KeepaliveTimeout.
	KeepaliveTime    Duration `json:"keepalive_time"`
	KeepaliveTimeout Duration `json:"keepalive_timeout"`
	// ServerCertValidity is the lifetime of the gateway server certificate
	// (issued from the internal CA); it is replaced ServerCertRenewBefore
	// its expiry.
	ServerCertValidity    Duration `json:"server_cert_validity"`
	ServerCertRenewBefore Duration `json:"server_cert_renew_before"`
	// EventsKeep is the number of agent events stored per server (newest
	// first; older ones are pruned).
	EventsKeep int `json:"events_keep"`
}

// TelemetryConfig configures the Prometheus listener of the panel.
type TelemetryConfig struct {
	// Listen is the address of the plain HTTP listener serving GET /metrics.
	// Empty disables it. Keep it on loopback or a private network.
	Listen string `json:"listen"`
}

// DBConfig configures PostgreSQL.
type DBConfig struct {
	// URL is a libpq connection string. Prefer setting ZENITDECK_DATABASE_URL.
	URL      string `json:"url"`
	MaxConns int32  `json:"max_conns"`
	// MigrationURL optionally names a separate role that owns the schema and
	// applies the migrations (ZENITDECK_MIGRATION_DATABASE_URL only, never in
	// panel.json). With it, URL can be a role with DML privileges only; it is
	// granted them after every migration. Empty: URL migrates as well.
	MigrationURL string `json:"-"`
}

// SecretsConfig configures the key encryption key.
type SecretsConfig struct {
	// MasterKeyFile is read when ZENITDECK_MASTER_KEY is not set.
	MasterKeyFile string `json:"master_key_file"`
	// MasterKey is only populated from the environment, never from the JSON file.
	MasterKey string `json:"-"`
}

// AuthConfig configures login and sessions.
type AuthConfig struct {
	SessionIdleTimeout Duration `json:"session_idle_timeout"`
	SessionMaxAge      Duration `json:"session_max_age"`
	// PendingMFATimeout is how long a password-verified session waits for the second factor.
	PendingMFATimeout Duration `json:"pending_mfa_timeout"`
	MaxFailedLogins   int      `json:"max_failed_logins"`
	LockoutBase       Duration `json:"lockout_base"`
	// SessionCleanupInterval is how often expired sessions are purged.
	SessionCleanupInterval Duration `json:"session_cleanup_interval"`
	// LoginRateLimit limits login and second factor attempts per client IP.
	LoginRateLimit RateLimit `json:"login_rate_limit"`
	// Argon2 are the argon2id cost parameters for new password hashes.
	Argon2 Argon2Config `json:"argon2"`
	// FreshMFAWindow is how recent the last second factor verification must be for
	// dangerous actions (e.g. deleting a server).
	FreshMFAWindow Duration `json:"fresh_mfa_window"`
	// Issuer is the TOTP issuer shown in authenticator apps.
	Issuer string `json:"totp_issuer"`
	// StreamRecheckInterval is how often the session behind a long-lived API
	// stream (e.g. live metrics) is validated again; the stream ends once the
	// session is gone (logout, disabled user, expiry).
	StreamRecheckInterval Duration `json:"stream_recheck_interval"`
	// MaxStreamDuration ends API streams after this time; clients reconnect.
	MaxStreamDuration Duration `json:"max_stream_duration"`
	// MaxStreamsPerUser bounds the concurrent API streams of one user.
	MaxStreamsPerUser int `json:"max_streams_per_user"`
}

// Argon2Config are argon2id cost parameters.
type Argon2Config struct {
	MemoryKiB uint32 `json:"memory_kib"`
	Time      uint32 `json:"time"`
	Threads   uint8  `json:"threads"`
}

// RateLimit is a token bucket per client: Burst events at once, then one
// event every Every. Clients are keyed by IPv4 address or IPv6 /64.
type RateLimit struct {
	Every Duration `json:"every"`
	Burst int      `json:"burst"`
	// MaxKeys bounds the number of clients tracked at once; the least
	// recently seen client is forgotten first.
	MaxKeys int `json:"max_keys"`
}

// EnrollConfig configures enrollment tokens.
type EnrollConfig struct {
	TokenTTL    Duration `json:"token_ttl"`
	MaxTokenTTL Duration `json:"max_token_ttl"`
	// RateLimit limits registration attempts per client IP.
	RateLimit RateLimit `json:"rate_limit"`
	// RateLimitAuditInterval bounds the audit entries for rate limited
	// registration attempts to one per client IP and interval.
	RateLimitAuditInterval Duration `json:"rate_limit_audit_interval"`
	// TokenCleanupInterval is how often used and expired tokens are deleted.
	TokenCleanupInterval Duration `json:"token_cleanup_interval"`
	// TokenRetention keeps used and expired tokens this long (for
	// troubleshooting) before the cleanup deletes them.
	TokenRetention Duration `json:"token_retention"`
}

// LogConfig configures logging.
type LogConfig struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// Duration is a time.Duration encoded as a Go duration string in JSON ("15m").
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

// Default returns the configuration defaults.
func Default() Config {
	return Config{
		PublicURL: "https://localhost:8080",
		HTTP: HTTPConfig{Listen: ":8080", MaxBodyBytes: 1 << 20, ShutdownTimeout: Duration{10 * time.Second},
			TLSReloadInterval: Duration{time.Minute}, MaxLargeBodyBytes: 4 << 20, MaxResponseBytes: 128 << 20,
			MaxHeaderBytes: 64 << 10, ReadHeaderTimeout: Duration{10 * time.Second}, IdleTimeout: Duration{120 * time.Second},
			MaxConcurrentStreams: 250},
		Agent: AgentConfig{
			Listen:                       ":8443",
			HeartbeatIntervalSeconds:     15,
			MetricsIntervalSeconds:       10,
			OfflineAfterMissedHeartbeats: 3,
			CertValidity:                 Duration{90 * 24 * time.Hour},
			ActionTTL:                    Duration{60 * time.Second},
			HelloTimeout:                 Duration{30 * time.Second},
			RenewalFraction:              2.0 / 3.0,
			RenewalSlack:                 Duration{time.Hour},
			RenewalMinInterval:           Duration{time.Hour},
			EventLogPerMinute:            30,
			SigningKeysReloadInterval:    Duration{time.Minute},
			DBTimeout:                    Duration{5 * time.Second},
			InventoryMinInterval:         Duration{30 * time.Second},
			CertRequestMinInterval:       Duration{time.Minute},
			HandshakeTimeout:             Duration{10 * time.Second},
			MaxConnections:               10000,
			MaxStreamsPerConnection:      16,
			MaxMessageBytes:              8 << 20,
			MaxSendMessageBytes:          8 << 20,
			MaxHeaderListBytes:           16 << 10,
			KeepaliveMinTime:             Duration{10 * time.Second},
			KeepaliveTime:                Duration{30 * time.Second},
			KeepaliveTimeout:             Duration{10 * time.Second},
			ServerCertValidity:           Duration{365 * 24 * time.Hour},
			ServerCertRenewBefore:        Duration{30 * 24 * time.Hour},
			EventsKeep:                   100,
		},
		DB: DBConfig{MaxConns: 20},
		Auth: AuthConfig{
			SessionIdleTimeout:     Duration{30 * time.Minute},
			SessionMaxAge:          Duration{12 * time.Hour},
			PendingMFATimeout:      Duration{5 * time.Minute},
			MaxFailedLogins:        5,
			LockoutBase:            Duration{time.Minute},
			SessionCleanupInterval: Duration{10 * time.Minute},
			LoginRateLimit:         RateLimit{Every: Duration{6 * time.Second}, Burst: 10, MaxKeys: DefaultRateLimitMaxKeys},
			Argon2:                 Argon2Config{MemoryKiB: 64 * 1024, Time: 3, Threads: 2},
			FreshMFAWindow:         Duration{10 * time.Minute},
			Issuer:                 "ZenitDeck",
			StreamRecheckInterval:  Duration{time.Minute},
			MaxStreamDuration:      Duration{time.Hour},
			MaxStreamsPerUser:      16,
		},
		Enroll: EnrollConfig{
			TokenTTL:    Duration{time.Hour},
			MaxTokenTTL: Duration{24 * time.Hour},
			RateLimit:   RateLimit{Every: Duration{6 * time.Second}, Burst: 10, MaxKeys: DefaultRateLimitMaxKeys},
			// One minute: the default rate limit refills in 6 s per attempt.
			RateLimitAuditInterval: Duration{time.Minute},
			TokenCleanupInterval:   Duration{time.Hour},
			TokenRetention:         Duration{7 * 24 * time.Hour},
		},
		Telemetry:    TelemetryConfig{Listen: "127.0.0.1:9100"},
		Metrics:      metrics.DefaultConfig(),
		Streams:      streams.DefaultConfig(),
		ServiceUnits: serviceunits.DefaultConfig(),
		Jobs:         jobs.DefaultConfig(),
		Updates:      updates.DefaultConfig(),
		Rollout:      rollout.DefaultConfig(),
		Drift:        drift.DefaultConfig(),
		Maintenance:  maintenance.DefaultConfig(),
		Clusters:     clusterapi.DefaultConfig(),
		Alerts:       alerts.DefaultConfig(),
		Terminal:     terminal.DefaultConfig(),

		Accounts:            accounts.DefaultConfig(),
		Firewall:            firewall.DefaultConfig(),
		Kubernetes:          k8sconfig.Default(),
		Provisioning:        provisioning.DefaultConfig(),
		Helm:                helm.DefaultConfig(),
		KubernetesInformers: informers.DefaultConfig(),
		KubernetesResources: k8sresourcesapi.DefaultConfig(),
		KubernetesNodes:     nodes.DefaultConfig(),
		K8sMonitoring:       k8smonitor.DefaultConfig(),

		Containers:     containers.DefaultConfig(),
		APITokens:      apitokens.Defaults(),
		Playbooks:      playbooks.DefaultConfig(),
		Gameservers:    gameservers.DefaultConfig(),
		Backups:        backups.DefaultConfig(),
		Velero:         velero.DefaultConfig(),
		ClusterPlugins: clustertools.DefaultConfig(),

		ReleasesDir:  "/var/lib/zenitdeck/releases",
		AgentVersion: "latest",
		Log:          LogConfig{Level: "info", Format: "json"},
	}
}

// Load reads the JSON file at path (optional when empty) and applies environment overrides.
func Load(path string, getenv func(string) string) (Config, error) {
	cfg := Default()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config: %w", err)
		}
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return cfg, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	applyEnv(&cfg, getenv)
	if err := cfg.finalize(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config, getenv func(string) string) {
	set := func(dst *string, key string) {
		if v := getenv(key); v != "" {
			*dst = v
		}
	}
	set(&cfg.PublicURL, "ZENITDECK_PUBLIC_URL")
	set(&cfg.HTTP.Listen, "ZENITDECK_HTTP_LISTEN")
	set(&cfg.HTTP.TLSCertFile, "ZENITDECK_TLS_CERT_FILE")
	set(&cfg.HTTP.TLSKeyFile, "ZENITDECK_TLS_KEY_FILE")
	set(&cfg.Agent.Listen, "ZENITDECK_AGENT_LISTEN")
	set(&cfg.Agent.Endpoint, "ZENITDECK_AGENT_ENDPOINT")
	// "off" disables the telemetry listener (an empty variable means "not set").
	if v := getenv("ZENITDECK_TELEMETRY_LISTEN"); v == "off" {
		cfg.Telemetry.Listen = ""
	} else {
		set(&cfg.Telemetry.Listen, "ZENITDECK_TELEMETRY_LISTEN")
	}
	set(&cfg.DB.URL, "ZENITDECK_DATABASE_URL")
	set(&cfg.DB.MigrationURL, "ZENITDECK_MIGRATION_DATABASE_URL")
	set(&cfg.Secrets.MasterKeyFile, "ZENITDECK_MASTER_KEY_FILE")
	set(&cfg.Secrets.MasterKey, "ZENITDECK_MASTER_KEY")
	set(&cfg.ReleasesDir, "ZENITDECK_RELEASES_DIR")
	set(&cfg.AgentVersion, "ZENITDECK_AGENT_VERSION")
	set(&cfg.Log.Level, "ZENITDECK_LOG_LEVEL")
	set(&cfg.Log.Format, "ZENITDECK_LOG_FORMAT")
	if v := getenv("ZENITDECK_AGENT_HOSTNAMES"); v != "" {
		cfg.Agent.Hostnames = splitList(v)
	}
	if v := getenv("ZENITDECK_HTTP_INSECURE"); v == "true" || v == "1" {
		cfg.HTTP.Insecure = true
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// DefaultRateLimitMaxKeys is the default of *.rate_limit.max_keys.
const DefaultRateLimitMaxKeys = 100000

// Bounds for agent.cert_validity: agents renew well before expiry, so very
// short lifetimes would never allow a stable connection.
const (
	minCertValidity = 24 * time.Hour
	maxCertValidity = 5 * 365 * 24 * time.Hour
)

func (c *Config) finalize() error {
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("public_url %q must be an absolute http(s) URL", c.PublicURL)
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	if c.DB.URL == "" {
		return errors.New("database url missing (set ZENITDECK_DATABASE_URL)")
	}
	if c.Agent.Endpoint == "" {
		port := "8443"
		if _, p, err := net.SplitHostPort(c.Agent.Listen); err == nil && p != "" {
			port = p
		}
		c.Agent.Endpoint = net.JoinHostPort(u.Hostname(), port)
	}
	if len(c.Agent.Hostnames) == 0 {
		host := c.Agent.Endpoint
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		} else {
			host = strings.Trim(host, "[]")
		}
		c.Agent.Hostnames = []string{host}
	}
	if c.Secrets.MasterKey == "" && c.Secrets.MasterKeyFile != "" {
		if err := validateMasterKeyFileMode(c.Secrets.MasterKeyFile); err != nil {
			return err
		}
	}
	if c.Enroll.TokenTTL.Duration > c.Enroll.MaxTokenTTL.Duration {
		return errors.New("enroll.token_ttl exceeds enroll.max_token_ttl")
	}
	if err := c.Auth.LoginRateLimit.validate("auth.login_rate_limit"); err != nil {
		return err
	}
	if err := c.Enroll.RateLimit.validate("enroll.rate_limit"); err != nil {
		return err
	}
	if err := validateTrustedProxies(c.HTTP.TrustedProxies); err != nil {
		return err
	}
	if d := c.HTTP.TLSReloadInterval.Duration; d < time.Second || d > 24*time.Hour {
		return errors.New("http.tls_reload_interval must be between 1s and 24h")
	}
	if c.Auth.Argon2.MemoryKiB < 8 || c.Auth.Argon2.Time < 1 || c.Auth.Argon2.Threads < 1 {
		return errors.New("auth.argon2 parameters are invalid")
	}
	if c.Auth.SessionCleanupInterval.Duration <= 0 {
		return errors.New("auth.session_cleanup_interval must be positive")
	}
	if c.Auth.FreshMFAWindow.Duration <= 0 {
		return errors.New("auth.fresh_mfa_window must be positive")
	}
	if c.Auth.StreamRecheckInterval.Duration < time.Second || c.Auth.StreamRecheckInterval.Duration > c.Auth.SessionIdleTimeout.Duration {
		return errors.New("auth.stream_recheck_interval must be between 1s and auth.session_idle_timeout")
	}
	if c.Auth.MaxStreamDuration.Duration < time.Minute || c.Auth.MaxStreamDuration.Duration > c.Auth.SessionMaxAge.Duration {
		return errors.New("auth.max_stream_duration must be between 1m and auth.session_max_age")
	}
	if c.Auth.MaxStreamsPerUser < 1 {
		return errors.New("auth.max_streams_per_user must be positive")
	}
	if c.Agent.CertValidity.Duration < minCertValidity || c.Agent.CertValidity.Duration > maxCertValidity {
		return fmt.Errorf("agent.cert_validity must be between %s and %s", minCertValidity, maxCertValidity)
	}
	if err := c.validateHTTPLimits(); err != nil {
		return err
	}
	if c.HTTP.TLSCertFile != "" && c.HTTP.TLSKeyFile == "" || c.HTTP.TLSCertFile == "" && c.HTTP.TLSKeyFile != "" {
		return errors.New("http.tls_cert_file and http.tls_key_file must be set together")
	}
	switch c.Log.Format {
	case "json", "text":
	default:
		return fmt.Errorf("log.format %q must be json or text", c.Log.Format)
	}
	if c.Agent.ActionTTL.Duration <= 0 || c.Agent.ActionTTL.Duration > 10*time.Minute {
		return errors.New("agent.action_ttl must be between 0 and 10m")
	}
	if c.Agent.HeartbeatIntervalSeconds < 1 || c.Agent.OfflineAfterMissedHeartbeats < 1 {
		return errors.New("agent.heartbeat_interval_seconds and agent.offline_after_missed_heartbeats must be positive")
	}
	if c.Agent.MetricsIntervalSeconds < 1 || c.Agent.MetricsIntervalSeconds > 3600 {
		return errors.New("agent.metrics_interval_seconds must be between 1 and 3600")
	}
	if err := c.validateRenewal(); err != nil {
		return err
	}
	if c.Agent.EventLogPerMinute < 1 || c.Agent.EventLogPerMinute > 10000 {
		return errors.New("agent.event_log_per_minute must be between 1 and 10000")
	}
	if d := c.Agent.SigningKeysReloadInterval.Duration; d < time.Second || d > time.Hour {
		return errors.New("agent.signing_keys_reload_interval must be between 1s and 1h")
	}
	if d := c.Enroll.RateLimitAuditInterval.Duration; d < time.Second || d > 24*time.Hour {
		return errors.New("enroll.rate_limit_audit_interval must be between 1s and 24h")
	}
	if d := c.Enroll.TokenCleanupInterval.Duration; d < time.Minute || d > 24*time.Hour {
		return errors.New("enroll.token_cleanup_interval must be between 1m and 24h")
	}
	if d := c.Enroll.TokenRetention.Duration; d < 0 || d > 365*24*time.Hour {
		return errors.New("enroll.token_retention must be between 0 and 8760h")
	}
	if d := c.Agent.DBTimeout.Duration; d < 100*time.Millisecond || d > time.Minute {
		return errors.New("agent.db_timeout must be between 100ms and 1m")
	}
	if err := c.validateAgentLimits(); err != nil {
		return err
	}
	if c.Telemetry.Listen != "" {
		if _, port, err := net.SplitHostPort(c.Telemetry.Listen); err != nil || port == "" {
			return fmt.Errorf("telemetry.listen %q must be host:port or empty", c.Telemetry.Listen)
		}
	}
	if err := c.Metrics.Validate(); err != nil {
		return err
	}
	// Reboot rollouts need the same fresh second factor as RebootServer.
	c.Clusters.FreshMFAWindow = c.Auth.FreshMFAWindow.Duration
	c.Accounts.FreshMFAWindow = accounts.Duration{Duration: c.Auth.FreshMFAWindow.Duration}
	// panel_port 0 and an empty panel_addresses list derive the panel
	// connection the firewall lockout check protects from agent.endpoint.
	fw, err := c.Firewall.WithAgentEndpoint(c.Agent.Endpoint)
	if err != nil {
		return err
	}
	c.Firewall = fw
	c.Containers.ApplyDefaults()
	c.APITokens = c.APITokens.WithDefaults()
	c.Gameservers.ApplyDefaults()
	c.Backups.ApplyDefaults()
	c.Velero.ApplyDefaults()
	c.Alerts.ContainerRestartLoop.ApplyDefaults()
	// Each section prefixes its errors with its JSON name.
	return errors.Join(
		c.Streams.Validate(),
		c.ServiceUnits.Validate(),
		c.Jobs.Validate(),
		c.Updates.Validate(),
		c.Rollout.Validate(),
		c.Drift.Validate(),
		c.Maintenance.Validate(),
		c.Clusters.Validate(),
		c.Alerts.Validate(),
		c.Terminal.Validate(),
		c.Alerts.KubernetesRules.Validate(),
		c.Accounts.Validate(),
		c.Firewall.Validate(),
		c.Kubernetes.Validate(),
		c.Provisioning.Validate(),
		c.Helm.Validate(),
		c.KubernetesInformers.Validate(),
		c.KubernetesResources.Validate(),
		c.KubernetesNodes.Validate(),
		c.K8sMonitoring.Validate(),
		c.Containers.Validate(),
		c.APITokens.Validate(),
		c.Playbooks.Validate(),
		c.Gameservers.Validate(),
		c.Backups.Validate(),
		c.Velero.Validate(),
		c.ClusterPlugins.Validate(),
		c.validateCrossLimits(),
	)
}

// validateMasterKeyFileMode rejects master key files that are writable by the
// group or accessible to others, matching setup.SecretModeProblem (0600 or
// 0640 root:zenitdeck are accepted). Missing/unreadable files are left to
// LoadKEK / setup.CheckFiles.
func validateMasterKeyFileMode(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	if perm := fi.Mode().Perm(); perm&0o027 != 0 {
		return fmt.Errorf("secrets.master_key_file %q has unsafe permissions %04o (must not be group-writable or accessible to others; expected 0600 or 0640)", path, perm)
	}
	return nil
}

// validateCrossLimits checks limits that span sections: a limit of an outer
// layer that is shorter than the inner one would end the work early with a
// misleading error.
func (c *Config) validateCrossLimits() error {
	errs := []error{c.validateBodyLimits()}
	// The terminal runs over a broker data stream: the broker would close the
	// stream (agent_error, "connection lost") before the terminal's own limits.
	if c.Terminal.Enabled {
		if sm := c.Streams.MaxDuration.Duration; sm > 0 && c.Terminal.MaxDuration.Duration > sm {
			errs = append(errs, fmt.Errorf("terminal.max_duration (%s) must not exceed streams.max_duration (%s)", c.Terminal.MaxDuration.Duration, sm))
		}
		if si := c.Streams.IdleTimeout.Duration; si > 0 && (c.Terminal.IdleTimeout.Duration <= 0 || c.Terminal.IdleTimeout.Duration > si) {
			errs = append(errs, fmt.Errorf("terminal.idle_timeout must be set and must not exceed streams.idle_timeout (%s)", si))
		}
	}
	// A delegated rollout step (install_updates, reboot) must have time for
	// the whole child job; on step timeout the child is canceled.
	if need := max(c.Updates.InstallJobTimeout(), c.Updates.RebootJobTimeout()); c.Rollout.StepTimeout.Duration < need {
		errs = append(errs, fmt.Errorf("rollout.step_timeout (%s) must not be shorter than the updates job timeout (%s: upgrade_timeout + 4 x action_timeout + reconnect_timeout + max_reboot_delay + 2 x hook_timeout)", c.Rollout.StepTimeout.Duration, need))
	}
	return errors.Join(errs...)
}

// validateHTTPLimits checks the limits of the public listener.
func (c *Config) validateHTTPLimits() error {
	h := c.HTTP
	var errs []error
	rng := func(name string, v, lo, hi int64) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("http.%s must be between %d and %d", name, lo, hi))
		}
	}
	rng("max_body_bytes", h.MaxBodyBytes, 1<<10, 64<<20)
	rng("max_large_body_bytes", h.MaxLargeBodyBytes, h.MaxBodyBytes, 256<<20)
	rng("max_response_bytes", int64(h.MaxResponseBytes), 1<<20, 2<<30)
	rng("max_header_bytes", int64(h.MaxHeaderBytes), 4<<10, 1<<20)
	rng("max_concurrent_streams", int64(h.MaxConcurrentStreams), 10, 10000)
	if d := h.ReadHeaderTimeout.Duration; d < time.Second || d > 5*time.Minute {
		errs = append(errs, errors.New("http.read_header_timeout must be between 1s and 5m"))
	}
	if d := h.IdleTimeout.Duration; d < time.Second || d > time.Hour {
		errs = append(errs, errors.New("http.idle_timeout must be between 1s and 1h"))
	}
	return errors.Join(errs...)
}

// validateBodyLimits checks the request and response limits of the public
// listener against the feature limits they carry: a body limit below a
// feature limit would refuse documents the feature accepts with a misleading
// resource_exhausted. The browser speaks the Connect JSON encoding, which
// escapes YAML and JSON text, hence the factor 2.
func (c *Config) validateBodyLimits() error {
	var errs []error
	large := c.HTTP.MaxLargeBodyBytes
	for _, l := range []struct {
		name string
		n    int
	}{
		{"kubernetes_resources.max_apply_bytes", c.KubernetesResources.MaxApplyBytes},
		{"helm.max_values_bytes", c.Helm.MaxValuesBytes},
		{"playbooks.max_definition_bytes", c.Playbooks.MaxDefinitionBytes},
		{"containers.max_compose_bytes", c.Containers.MaxComposeBytes},
	} {
		if large < 2*int64(l.n) {
			errs = append(errs, fmt.Errorf("http.max_large_body_bytes (%d) must be at least twice %s (%d)", large, l.name, l.n))
		}
	}
	resp := int64(c.HTTP.MaxResponseBytes)
	for _, l := range []struct {
		name string
		n    int64
	}{
		{"kubernetes_resources.max_response_bytes", c.KubernetesResources.MaxResponseBytes},
		{"2 x helm.max_manifest_bytes", 2 * int64(c.Helm.MaxManifestBytes)},
		{"2 x helm.max_text_bytes", 2 * int64(c.Helm.MaxTextBytes)},
	} {
		if resp < l.n {
			errs = append(errs, fmt.Errorf("http.max_response_bytes (%d) must be at least %s (%d)", resp, l.name, l.n))
		}
	}
	return errors.Join(errs...)
}

// validateRenewal checks the certificate renewal settings against the
// certificate lifetime: the renewal window must leave room for at least one
// renewal attempt per renewal_min_interval before the certificate expires.
func (c *Config) validateRenewal() error {
	a := c.Agent
	if a.RenewalFraction < 0.5 || a.RenewalFraction > 0.95 {
		return errors.New("agent.renewal_fraction must be between 0.5 and 0.95")
	}
	validity := a.CertValidity.Duration
	if a.RenewalSlack.Duration < 0 || a.RenewalSlack.Duration > validity/4 {
		return errors.New("agent.renewal_slack must be between 0 and a quarter of agent.cert_validity")
	}
	window := time.Duration(float64(validity) * (1 - a.RenewalFraction))
	if a.RenewalMinInterval.Duration < time.Minute || a.RenewalMinInterval.Duration > window/2 {
		return fmt.Errorf("agent.renewal_min_interval must be between 1m and half of the renewal window (%s)", window/2)
	}
	return nil
}

// Bounds of the rate limiter size.
const (
	minRateLimitKeys = 100
	maxRateLimitKeys = 10_000_000
)

func (r RateLimit) validate(name string) error {
	if r.Every.Duration <= 0 || r.Burst <= 0 {
		return fmt.Errorf("%s needs a positive every and burst", name)
	}
	if r.MaxKeys < minRateLimitKeys || r.MaxKeys > maxRateLimitKeys {
		return fmt.Errorf("%s.max_keys must be between %d and %d", name, minRateLimitKeys, maxRateLimitKeys)
	}
	return nil
}

// validateTrustedProxies rejects entries that are not an IP address or CIDR
// range: silently ignoring a typo would trust nobody (all clients behind the
// proxy share one rate limit bucket) or the wrong range.
func validateTrustedProxies(list []string) error {
	for _, e := range list {
		if _, err := web.ParseTrustedProxy(e); err != nil {
			return fmt.Errorf("http.trusted_proxies: %q is neither an IP address nor a CIDR range: %w", e, err)
		}
	}
	return nil
}

// validateAgentLimits checks the throttling and transport settings of the
// agent gateway.
func (c *Config) validateAgentLimits() error {
	a := c.Agent
	between := func(name string, d, lo, hi time.Duration) error {
		if d < lo || d > hi {
			return fmt.Errorf("agent.%s must be between %s and %s", name, lo, hi)
		}
		return nil
	}
	for _, chk := range []error{
		between("inventory_min_interval", a.InventoryMinInterval.Duration, time.Second, time.Hour),
		between("cert_request_min_interval", a.CertRequestMinInterval.Duration, time.Second, time.Hour),
		between("handshake_timeout", a.HandshakeTimeout.Duration, time.Second, 2*time.Minute),
		between("keepalive_time", a.KeepaliveTime.Duration, 10*time.Second, 2*time.Hour),
		between("keepalive_timeout", a.KeepaliveTimeout.Duration, time.Second, 5*time.Minute),
		between("server_cert_validity", a.ServerCertValidity.Duration, 7*24*time.Hour, 825*24*time.Hour),
	} {
		if chk != nil {
			return chk
		}
	}
	if d := a.ServerCertRenewBefore.Duration; d < time.Hour || d > a.ServerCertValidity.Duration/2 {
		return errors.New("agent.server_cert_renew_before must be between 1h and half of agent.server_cert_validity")
	}
	if a.MaxConnections < 1 || a.MaxConnections > 1_000_000 {
		return errors.New("agent.max_connections must be between 1 and 1000000")
	}
	if a.MaxStreamsPerConnection < 1 || a.MaxStreamsPerConnection > 1000 {
		return errors.New("agent.max_streams_per_connection must be between 1 and 1000")
	}
	if a.MaxMessageBytes < 64<<10 || a.MaxMessageBytes > 64<<20 {
		return errors.New("agent.max_message_bytes must be between 65536 and 67108864")
	}
	if a.MaxSendMessageBytes < 64<<10 || a.MaxSendMessageBytes > 8<<20 {
		return errors.New("agent.max_send_message_bytes must be between 65536 and 8388608 (the agents' receive limit)")
	}
	if a.MaxHeaderListBytes < 4<<10 || a.MaxHeaderListBytes > 1<<20 {
		return errors.New("agent.max_header_list_bytes must be between 4096 and 1048576")
	}
	if d := a.KeepaliveMinTime.Duration; d < time.Second || d > 30*time.Second {
		return errors.New("agent.keepalive_min_time must be between 1s and 30s (agents ping every 30s)")
	}
	if a.MaxMessageBytes < c.Metrics.MaxBatchBytes {
		return errors.New("agent.max_message_bytes must be at least metrics.max_batch_bytes")
	}
	if a.EventsKeep < 1 || a.EventsKeep > 10000 {
		return errors.New("agent.events_keep must be between 1 and 10000")
	}
	return nil
}
