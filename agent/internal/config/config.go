// Package config loads, validates and writes the local agent configuration
// (/etc/zenitdeck/agent.json, see docs/ARCHITECTURE.md section 2.2).
//
// The "policy" section is the local security policy of the server. It is owned
// by the server administrator; the panel can never change it.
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
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
)

// Default file system locations.
const (
	DefaultPath     = "/etc/zenitdeck/agent.json"
	DefaultStateDir = "/var/lib/zenitdeck"
)

// Config is the content of agent.json.
type Config struct {
	Panel   Panel   `json:"panel"`
	Metrics Metrics `json:"metrics"`
	Clock   Clock   `json:"clock"`
	Outbox  Outbox  `json:"outbox"`
	// Inventory bounds the network part of the inventory sent to the panel.
	Inventory Inventory `json:"inventory"`
	Policy    Policy    `json:"policy"`
	Log       Log       `json:"log"`
}

// Clock configures how far the agent follows the panel clock.
type Clock struct {
	// MaxCorrectionSeconds bounds the offset between the local clock and the
	// panel time (from Welcome.panel_time) that is applied when signed actions
	// are checked against their validity window. A larger deviation is
	// reported (clock_skew event) but not applied, so actions are checked
	// against the local clock and fail closed until the local clock is fixed.
	// 0 never corrects. Metric timestamps always use the corrected time.
	MaxCorrectionSeconds int `json:"max_correction_seconds"`
}

// Outbox bounds the result outbox in the state directory: results of actions
// that finish while the panel is unreachable are stored there and sent after
// the next Welcome (ARCHITECTURE.md 3.6). When a limit is exceeded the oldest
// results are dropped and reported with a results_dropped event.
type Outbox struct {
	MaxEntries int `json:"max_entries"`
	MaxBytes   int `json:"max_bytes"`
}

// Defaults and limits for the outbox section.
const (
	DefaultOutboxMaxEntries = 256
	DefaultOutboxMaxBytes   = 16 << 20
	MaxOutboxEntries        = 100000
	MinOutboxBytes          = 64 << 10
	MaxOutboxBytes          = 1 << 30
)

// Inventory bounds the reported network interfaces. Hosts with many virtual
// interfaces (containers) would otherwise exceed the inventory size the panel
// accepts. Physical interfaces and interfaces with a global address are kept
// first; the number of left-out entries is reported (interfaces_omitted,
// addresses_omitted).
type Inventory struct {
	MaxInterfaces            int `json:"max_interfaces"`
	MaxAddressesPerInterface int `json:"max_addresses_per_interface"`
}

// Defaults and limits for the inventory section (same values as the
// inventory package, which applies them).
const (
	DefaultInventoryMaxInterfaces            = 64
	DefaultInventoryMaxAddressesPerInterface = 16
	MaxInventoryMaxInterfaces                = 1024
	MaxInventoryMaxAddressesPerInterface     = 256
)

// Defaults and limits for the clock section.
const (
	DefaultClockMaxCorrectionSeconds = 600
	MaxClockMaxCorrectionSeconds     = 86400
)

// Panel describes how to reach and authenticate the panel.
type Panel struct {
	// EnrollURL is the public HTTPS base URL of the panel (enrollment endpoint).
	EnrollURL string `json:"enroll_url"`
	// AgentEndpoint is host:port of the mTLS agent gateway.
	AgentEndpoint string `json:"agent_endpoint"`
	// CAFingerprint pins the ZenitDeck CA ("sha256:<hex>").
	CAFingerprint string `json:"ca_fingerprint"`
}

// Metrics configures local metric collection.
type Metrics struct {
	// IntervalSeconds is the local collection interval.
	IntervalSeconds int `json:"interval_seconds"`
	// BufferMaxMinutes is how much data is kept in memory while the panel is
	// unreachable; older samples are dropped.
	BufferMaxMinutes int `json:"buffer_max_minutes"`
	// BatchMaxSamples caps the number of samples per message when the buffer
	// is flushed after a reconnect (keeps messages well below gRPC limits).
	BatchMaxSamples int `json:"batch_max_samples,omitempty"`
	// FSTypes overrides the filesystem types reported as disks.
	FSTypes []string `json:"fs_types,omitempty"`
	// NetExclude overrides the interface name globs (path.Match) not reported.
	NetExclude []string `json:"net_exclude,omitempty"`
	// DiskDevices overrides the regular expressions selecting the physical
	// disks (names in /proc/diskstats) counted for disk throughput.
	DiskDevices []string `json:"disk_devices,omitempty"`
}

// Defaults for the metrics section.
const (
	DefaultMetricsIntervalSeconds  = 10
	DefaultMetricsBufferMaxMinutes = 60
	DefaultMetricsBatchMaxSamples  = 60
	MaxMetricsBatchSamples         = 720
)

// Policy is the local capability policy.
type Policy struct {
	Terminal   bool        `json:"terminal"`
	Files      FilesPolicy `json:"files"`
	Firewall   bool        `json:"firewall"`
	Packages   bool        `json:"packages"`
	Users      bool        `json:"users"`
	Kubernetes bool        `json:"kubernetes"`
}

// FilesPolicy controls the file manager.
type FilesPolicy struct {
	Enabled      bool     `json:"enabled"`
	AllowedRoots []string `json:"allowed_roots"`
}

// Log configures local logging.
type Log struct {
	// Level is one of debug, info, warn, error.
	Level string `json:"level"`
}

// Default returns a configuration with the documented defaults and an empty
// panel section (filled in by enrollment).
func Default() Config {
	return Config{
		Metrics: Metrics{
			IntervalSeconds:  DefaultMetricsIntervalSeconds,
			BufferMaxMinutes: DefaultMetricsBufferMaxMinutes,
			BatchMaxSamples:  DefaultMetricsBatchMaxSamples,
		},
		Clock:  Clock{MaxCorrectionSeconds: DefaultClockMaxCorrectionSeconds},
		Outbox: Outbox{MaxEntries: DefaultOutboxMaxEntries, MaxBytes: DefaultOutboxMaxBytes},
		Inventory: Inventory{
			MaxInterfaces:            DefaultInventoryMaxInterfaces,
			MaxAddressesPerInterface: DefaultInventoryMaxAddressesPerInterface,
		},
		Policy: Policy{
			Terminal:   true,
			Files:      FilesPolicy{Enabled: true, AllowedRoots: []string{"/etc", "/srv", "/var/log", "/home"}},
			Firewall:   true,
			Packages:   true,
			Users:      true,
			Kubernetes: true,
		},
		Log: Log{Level: "info"},
	}
}

// Load reads and validates the configuration at path. Unknown fields are
// rejected so that typos in security relevant settings do not go unnoticed.
// Fields missing from the file keep their default value.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	return Parse(data)
}

// Parse decodes and validates configuration JSON.
func Parse(data []byte) (Config, error) {
	cfg := Default()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if dec.More() {
		return Config{}, errors.New("parse config: trailing data after JSON object")
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadForUpdate reads the configuration at path without validating it, so
// that enrollment can fill in the panel section of a pre-seeded file (e.g. one
// containing only a restrictive policy). A missing file yields Default().
// Unknown fields are still rejected.
func LoadForUpdate(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	return cfg, nil
}

// Save validates cfg and writes it atomically to path (mode 0644; the file
// contains no secrets). Parent directories are created if needed.
func Save(path string, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	return fsutil.WriteFileAtomic(path, append(data, '\n'), 0o644)
}

var fingerprintRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidFingerprint reports whether s has the form "sha256:<64 hex digits>"
// (case-insensitive).
func ValidFingerprint(s string) bool {
	return fingerprintRe.MatchString(strings.ToLower(strings.TrimSpace(s)))
}

// ValidateEnrollURL checks that u is an absolute https URL without query or fragment.
func ValidateEnrollURL(u string) error {
	parsed, err := url.Parse(u)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "https" {
		return errors.New("must use https")
	}
	if parsed.Host == "" {
		return errors.New("missing host")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return errors.New("must not contain credentials, query or fragment")
	}
	return nil
}

// ValidateEndpoint checks that ep has the form host:port.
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

// Validate checks the configuration for consistency.
func (c Config) Validate() error {
	var errs []error
	add := func(field string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", field, err))
		}
	}
	add("panel.enroll_url", ValidateEnrollURL(c.Panel.EnrollURL))
	add("panel.agent_endpoint", ValidateEndpoint(c.Panel.AgentEndpoint))
	if !ValidFingerprint(c.Panel.CAFingerprint) {
		add("panel.ca_fingerprint", errors.New(`must have the form "sha256:<64 hex digits>"`))
	}
	if c.Metrics.IntervalSeconds < 1 || c.Metrics.IntervalSeconds > 3600 {
		add("metrics.interval_seconds", errors.New("must be between 1 and 3600"))
	}
	if c.Metrics.BufferMaxMinutes < 0 || c.Metrics.BufferMaxMinutes > 7*24*60 {
		add("metrics.buffer_max_minutes", errors.New("must be between 0 and 10080"))
	}
	if c.Metrics.BatchMaxSamples < 1 || c.Metrics.BatchMaxSamples > MaxMetricsBatchSamples {
		add("metrics.batch_max_samples", fmt.Errorf("must be between 1 and %d", MaxMetricsBatchSamples))
	}
	for i, t := range c.Metrics.FSTypes {
		if t == "" || strings.ContainsAny(t, " \t\n/") {
			add(fmt.Sprintf("metrics.fs_types[%d]", i), fmt.Errorf("invalid filesystem type %q", t))
		}
	}
	for i, p := range c.Metrics.NetExclude {
		if _, err := path.Match(p, ""); err != nil || p == "" {
			add(fmt.Sprintf("metrics.net_exclude[%d]", i), fmt.Errorf("invalid glob %q", p))
		}
	}
	for i, p := range c.Metrics.DiskDevices {
		if _, err := regexp.Compile(p); err != nil || p == "" {
			add(fmt.Sprintf("metrics.disk_devices[%d]", i), fmt.Errorf("invalid regular expression %q", p))
		}
	}
	if c.Clock.MaxCorrectionSeconds < 0 || c.Clock.MaxCorrectionSeconds > MaxClockMaxCorrectionSeconds {
		add("clock.max_correction_seconds", fmt.Errorf("must be between 0 and %d", MaxClockMaxCorrectionSeconds))
	}
	if c.Outbox.MaxEntries < 1 || c.Outbox.MaxEntries > MaxOutboxEntries {
		add("outbox.max_entries", fmt.Errorf("must be between 1 and %d", MaxOutboxEntries))
	}
	if c.Outbox.MaxBytes < MinOutboxBytes || c.Outbox.MaxBytes > MaxOutboxBytes {
		add("outbox.max_bytes", fmt.Errorf("must be between %d and %d", MinOutboxBytes, MaxOutboxBytes))
	}
	if c.Inventory.MaxInterfaces < 1 || c.Inventory.MaxInterfaces > MaxInventoryMaxInterfaces {
		add("inventory.max_interfaces", fmt.Errorf("must be between 1 and %d", MaxInventoryMaxInterfaces))
	}
	if c.Inventory.MaxAddressesPerInterface < 1 || c.Inventory.MaxAddressesPerInterface > MaxInventoryMaxAddressesPerInterface {
		add("inventory.max_addresses_per_interface", fmt.Errorf("must be between 1 and %d", MaxInventoryMaxAddressesPerInterface))
	}
	for i, r := range c.Policy.Files.AllowedRoots {
		if !filepath.IsAbs(r) || filepath.Clean(r) != r {
			add(fmt.Sprintf("policy.files.allowed_roots[%d]", i), fmt.Errorf("%q must be an absolute, clean path", r))
		}
	}
	if _, err := ParseLevel(c.Log.Level); err != nil {
		add("log.level", err)
	}
	return errors.Join(errs...)
}

// ParseLevel converts a configured log level into a slog.Level.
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
	return 0, fmt.Errorf("unknown level %q (debug, info, warn, error)", s)
}

// Capability names a feature that the local policy can switch off.
type Capability string

// Capabilities known to the policy. CapabilityNone marks actions that are
// always allowed (read-only, non-intrusive actions like ping and inventory).
const (
	CapabilityNone       Capability = ""
	CapabilityTerminal   Capability = "terminal"
	CapabilityFiles      Capability = "files"
	CapabilityFirewall   Capability = "firewall"
	CapabilityPackages   Capability = "packages"
	CapabilityUsers      Capability = "users"
	CapabilityKubernetes Capability = "kubernetes"
)

// Allows reports whether the policy permits the capability.
func (p Policy) Allows(c Capability) bool {
	switch c {
	case CapabilityNone:
		return true
	case CapabilityTerminal:
		return p.Terminal
	case CapabilityFiles:
		return p.Files.Enabled
	case CapabilityFirewall:
		return p.Firewall
	case CapabilityPackages:
		return p.Packages
	case CapabilityUsers:
		return p.Users
	case CapabilityKubernetes:
		return p.Kubernetes
	}
	// Unknown capabilities are denied (fail closed).
	return false
}
