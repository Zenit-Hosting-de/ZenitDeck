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

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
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
	// TrustedProxies lists proxy addresses whose X-Forwarded-For header is honored.
	TrustedProxies []string `json:"trusted_proxies"`
	// MaxBodyBytes limits API request bodies.
	MaxBodyBytes int64 `json:"max_body_bytes"`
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

// RateLimit is a token bucket: Burst events at once, then one event every Every.
type RateLimit struct {
	Every Duration `json:"every"`
	Burst int      `json:"burst"`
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
		HTTP:      HTTPConfig{Listen: ":8080", MaxBodyBytes: 1 << 20, ShutdownTimeout: Duration{10 * time.Second}},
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
		},
		DB: DBConfig{MaxConns: 20},
		Auth: AuthConfig{
			SessionIdleTimeout:     Duration{30 * time.Minute},
			SessionMaxAge:          Duration{12 * time.Hour},
			PendingMFATimeout:      Duration{5 * time.Minute},
			MaxFailedLogins:        5,
			LockoutBase:            Duration{time.Minute},
			SessionCleanupInterval: Duration{10 * time.Minute},
			LoginRateLimit:         RateLimit{Every: Duration{6 * time.Second}, Burst: 10},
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
			RateLimit:   RateLimit{Every: Duration{6 * time.Second}, Burst: 10},
			// One minute: the default rate limit refills in 6 s per attempt.
			RateLimitAuditInterval: Duration{time.Minute},
			TokenCleanupInterval:   Duration{time.Hour},
			TokenRetention:         Duration{7 * 24 * time.Hour},
		},
		Telemetry:    TelemetryConfig{Listen: "127.0.0.1:9100"},
		Metrics:      metrics.DefaultConfig(),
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
		if i := strings.LastIndex(c.Agent.Listen, ":"); i >= 0 && i < len(c.Agent.Listen)-1 {
			port = c.Agent.Listen[i+1:]
		}
		c.Agent.Endpoint = u.Hostname() + ":" + port
	}
	if len(c.Agent.Hostnames) == 0 {
		host := c.Agent.Endpoint
		if i := strings.LastIndex(host, ":"); i >= 0 {
			host = host[:i]
		}
		c.Agent.Hostnames = []string{strings.Trim(host, "[]")}
	}
	if c.Enroll.TokenTTL.Duration > c.Enroll.MaxTokenTTL.Duration {
		return errors.New("enroll.token_ttl exceeds enroll.max_token_ttl")
	}
	if c.Auth.LoginRateLimit.Every.Duration <= 0 || c.Auth.LoginRateLimit.Burst <= 0 {
		return errors.New("auth.login_rate_limit needs a positive every and burst")
	}
	if c.Enroll.RateLimit.Every.Duration <= 0 || c.Enroll.RateLimit.Burst <= 0 {
		return errors.New("enroll.rate_limit needs a positive every and burst")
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
	if c.HTTP.MaxBodyBytes <= 0 {
		return errors.New("http.max_body_bytes must be positive")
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
	if c.Telemetry.Listen != "" {
		if _, port, err := net.SplitHostPort(c.Telemetry.Listen); err != nil || port == "" {
			return fmt.Errorf("telemetry.listen %q must be host:port or empty", c.Telemetry.Listen)
		}
	}
	if err := c.Metrics.Validate(); err != nil {
		return err
	}
	return nil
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
