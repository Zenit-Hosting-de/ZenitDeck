// Package config loads and validates the cluster agent configuration.
//
// The configuration is a JSON document stored under the key "config.json" of
// the Secret zenitdeck-cluster-agent (namespace zenitdeck-system) and mounted
// into the pod (docs/cluster-agent.md). The panel writes it into the import
// YAML; after a successful registration the agent removes enroll_token from
// the Secret.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Default locations and names.
const (
	DefaultPath            = "/etc/zenitdeck-cluster-agent/config.json"
	DefaultSecretNamespace = "zenitdeck-system"
	DefaultSecretName      = "zenitdeck-cluster-agent" // #nosec G101 -- object name, not a credential
	DefaultAPIServerURL    = "https://kubernetes.default.svc"
	DefaultCAFile          = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	DefaultTokenFile       = "/var/run/secrets/kubernetes.io/serviceaccount/token" // #nosec G101 -- file path, not a credential
)

// Modes of the agent (SECURITY.md 4.4).
const (
	ModeFull     = "full"
	ModeReadonly = "readonly"
)

// Limits.
const (
	MaxHeaderTTLSeconds          = 300
	MaxClockMaxCorrectionSeconds = 86400
	// DefaultShutdownGraceSeconds stays below the default pod
	// terminationGracePeriodSeconds (30) so that the drain ends before
	// kubelet sends SIGKILL.
	DefaultShutdownGraceSeconds = 25
	MaxShutdownGraceSeconds     = 600
)

// Config is the content of config.json.
type Config struct {
	// PanelURL is the https base URL of the panel (EnrollmentService).
	PanelURL string `json:"panel_url"`
	// AgentEndpoint (host:port) overrides the gateway endpoint returned by
	// the registration. Optional.
	AgentEndpoint string `json:"agent_endpoint,omitempty"`
	// CAFingerprint pins the ZenitDeck CA ("sha256:<64 hex>").
	CAFingerprint string `json:"ca_fingerprint"`
	// EnrollToken is the one-time import token. Removed after registration.
	EnrollToken string `json:"enroll_token,omitempty"`
	// ClusterID is the ZenitDeck id of the Kubernetes cluster (UUID).
	ClusterID string `json:"cluster_id"`
	// Mode is "full" or "readonly".
	Mode string `json:"mode"`

	Secret     Secret     `json:"secret"`
	Kubernetes Kubernetes `json:"kubernetes"`
	Tunnel     Tunnel     `json:"tunnel"`
	Clock      Clock      `json:"clock"`
	// HeartbeatIntervalSeconds is used until the panel sends its own value in Welcome.
	HeartbeatIntervalSeconds int `json:"heartbeat_interval_seconds"`
	// HealthIntervalSeconds is the interval of the API server health check.
	HealthIntervalSeconds int `json:"health_interval_seconds"`
	Log                   Log `json:"log"`
}

// Secret names the agent's own Secret. It is the only Secret the agent reads
// or writes (RBAC: get/update with resourceNames).
type Secret struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Kubernetes configures access to the local API server.
type Kubernetes struct {
	APIServerURL string `json:"api_server_url"`
	CAFile       string `json:"ca_file"`
	// TokenFile is the projected ServiceAccount token; it is re-read every
	// TokenReloadSeconds so that kubelet rotation takes effect.
	TokenFile          string `json:"token_file"`
	TokenReloadSeconds int    `json:"token_reload_seconds"`
}

// Tunnel configures the K8S_TUNNEL handling.
type Tunnel struct {
	// MaxHeaderTTLSeconds bounds expires_at - issued_at of a tunnel header.
	MaxHeaderTTLSeconds int `json:"max_header_ttl_seconds"`
	// ClockSkewSeconds is the tolerance for issued_at/expires_at.
	ClockSkewSeconds int `json:"clock_skew_seconds"`
	// MaxConcurrent bounds the number of open tunnels.
	MaxConcurrent int `json:"max_concurrent"`
	// NonceCacheMax bounds the replay cache.
	NonceCacheMax int `json:"nonce_cache_max"`
	// FrameBytes is the maximum payload of one TunnelData frame.
	FrameBytes int `json:"frame_bytes"`
	// RequestHeaderTimeoutSeconds bounds reading the HTTP request header.
	RequestHeaderTimeoutSeconds int `json:"request_header_timeout_seconds"`
	// ShutdownGraceSeconds bounds how long open tunnels (watch, exec,
	// port-forward) may keep running after SIGTERM before they are canceled.
	// Keep it below the pod's terminationGracePeriodSeconds (default 30).
	ShutdownGraceSeconds int `json:"shutdown_grace_seconds"`
}

// Clock configures the bounded correction of the local clock from Welcome.
type Clock struct {
	MaxCorrectionSeconds int `json:"max_correction_seconds"`
}

// Log configures logging.
type Log struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// Default returns a configuration with all defaults and no panel settings.
func Default() Config {
	return Config{
		Mode:   ModeReadonly,
		Secret: Secret{Namespace: DefaultSecretNamespace, Name: DefaultSecretName},
		Kubernetes: Kubernetes{
			APIServerURL: DefaultAPIServerURL, CAFile: DefaultCAFile, TokenFile: DefaultTokenFile,
			TokenReloadSeconds: 60,
		},
		Tunnel: Tunnel{
			MaxHeaderTTLSeconds: 60, ClockSkewSeconds: 30, MaxConcurrent: 256,
			NonceCacheMax: 100_000, FrameBytes: 32 << 10, RequestHeaderTimeoutSeconds: 30,
			ShutdownGraceSeconds: DefaultShutdownGraceSeconds,
		},
		Clock:                    Clock{MaxCorrectionSeconds: 600},
		HeartbeatIntervalSeconds: 15,
		HealthIntervalSeconds:    30,
		Log:                      Log{Level: "info", Format: "json"},
	}
}

// Load reads and validates the configuration file.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	return Parse(data)
}

// Parse decodes data over the defaults (unknown fields are rejected) and validates it.
func Parse(data []byte) (Config, error) {
	cfg := Default()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

var (
	fingerprintRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	uuidRe        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	tokenRe       = regexp.MustCompile(`^[A-Za-z0-9_\-]{16,256}$`)
	// DNS-1123 subdomain (Secret names) and label (namespaces).
	subdomainRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	labelRe     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

// ValidFingerprint reports whether s has the form "sha256:<64 lowercase hex>".
func ValidFingerprint(s string) bool { return fingerprintRe.MatchString(s) }

// ValidClusterID reports whether s is a lowercase UUID.
func ValidClusterID(s string) bool { return uuidRe.MatchString(s) }

// ValidatePanelURL checks an https URL without user info, query or fragment.
func ValidatePanelURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" {
		return errors.New("scheme must be https")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must be https://host[:port][/path] without user info, query or fragment")
	}
	return nil
}

// ValidateEndpoint checks host:port.
func ValidateEndpoint(ep string) error {
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		return err
	}
	if host == "" {
		return errors.New("missing host")
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	add := func(field string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", field, err))
		}
	}
	between := func(field string, v, lo, hi int) {
		if v < lo || v > hi {
			add(field, fmt.Errorf("must be between %d and %d", lo, hi))
		}
	}
	add("panel_url", ValidatePanelURL(c.PanelURL))
	if c.AgentEndpoint != "" {
		add("agent_endpoint", ValidateEndpoint(c.AgentEndpoint))
	}
	if !ValidFingerprint(c.CAFingerprint) {
		add("ca_fingerprint", errors.New(`must have the form "sha256:<64 lowercase hex digits>"`))
	}
	if c.EnrollToken != "" && !tokenRe.MatchString(c.EnrollToken) {
		add("enroll_token", errors.New("invalid token format"))
	}
	if !ValidClusterID(c.ClusterID) {
		add("cluster_id", errors.New("must be a lowercase UUID"))
	}
	if c.Mode != ModeFull && c.Mode != ModeReadonly {
		add("mode", fmt.Errorf("must be %q or %q", ModeFull, ModeReadonly))
	}
	if len(c.Secret.Namespace) > 63 || !labelRe.MatchString(c.Secret.Namespace) {
		add("secret.namespace", errors.New("invalid namespace name"))
	}
	if len(c.Secret.Name) > 253 || !subdomainRe.MatchString(c.Secret.Name) {
		add("secret.name", errors.New("invalid secret name"))
	}
	add("kubernetes.api_server_url", ValidatePanelURL(c.Kubernetes.APIServerURL))
	if !strings.HasPrefix(c.Kubernetes.CAFile, "/") {
		add("kubernetes.ca_file", errors.New("must be an absolute path"))
	}
	if !strings.HasPrefix(c.Kubernetes.TokenFile, "/") {
		add("kubernetes.token_file", errors.New("must be an absolute path"))
	}
	between("kubernetes.token_reload_seconds", c.Kubernetes.TokenReloadSeconds, 1, 3600)
	between("tunnel.max_header_ttl_seconds", c.Tunnel.MaxHeaderTTLSeconds, 1, MaxHeaderTTLSeconds)
	between("tunnel.clock_skew_seconds", c.Tunnel.ClockSkewSeconds, 0, 300)
	between("tunnel.max_concurrent", c.Tunnel.MaxConcurrent, 1, 10_000)
	between("tunnel.nonce_cache_max", c.Tunnel.NonceCacheMax, 100, 10_000_000)
	between("tunnel.frame_bytes", c.Tunnel.FrameBytes, 1<<10, 1<<20)
	between("tunnel.request_header_timeout_seconds", c.Tunnel.RequestHeaderTimeoutSeconds, 1, 600)
	between("tunnel.shutdown_grace_seconds", c.Tunnel.ShutdownGraceSeconds, 0, MaxShutdownGraceSeconds)
	between("clock.max_correction_seconds", c.Clock.MaxCorrectionSeconds, 0, MaxClockMaxCorrectionSeconds)
	between("heartbeat_interval_seconds", c.HeartbeatIntervalSeconds, 1, 3600)
	between("health_interval_seconds", c.HealthIntervalSeconds, 5, 3600)
	if _, err := ParseLevel(c.Log.Level); err != nil {
		add("log.level", err)
	}
	if c.Log.Format != "json" && c.Log.Format != "text" {
		add("log.format", errors.New(`must be "json" or "text"`))
	}
	return errors.Join(errs...)
}

// ReadOnly reports whether the agent runs in readonly mode.
func (c Config) ReadOnly() bool { return c.Mode == ModeReadonly }

// HeaderTTL returns the maximum tunnel header lifetime.
func (c Config) HeaderTTL() time.Duration {
	return time.Duration(c.Tunnel.MaxHeaderTTLSeconds) * time.Second
}

// ShutdownGrace returns how long open tunnels may drain after SIGTERM.
func (c Config) ShutdownGrace() time.Duration {
	return time.Duration(c.Tunnel.ShutdownGraceSeconds) * time.Second
}

// ClockSkew returns the tunnel header clock tolerance.
func (c Config) ClockSkew() time.Duration {
	return time.Duration(c.Tunnel.ClockSkewSeconds) * time.Second
}

// ParseLevel parses a log level name.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("unknown log level %q", s)
}

// WithoutEnrollToken returns data (a config.json document) with the
// enroll_token field removed; all other fields are kept unchanged.
//
// encoding/json matches object keys case-insensitively (Parse accepts
// "Enroll_Token" as well), so every key that folds to enroll_token is
// removed; otherwise the token could stay in the Secret after registration.
func WithoutEnrollToken(data []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	for k := range m {
		if strings.EqualFold(k, "enroll_token") {
			delete(m, k)
		}
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}
