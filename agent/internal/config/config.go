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
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/k8sprov"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/selfupdate"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/sysctl"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/systemd"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/terminal/termconfig"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/timesync"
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
	// Services configures systemd unit management, journal access, data
	// streams and the web terminal. Zero values take the package defaults.
	Services Services `json:"services"`
	// Packages configures the package manager backend (updates, package
	// state).
	Packages pkgmgr.Config `json:"packages"`
	// Sysctl configures kernel parameter management.
	Sysctl sysctl.Config `json:"sysctl"`
	// TimeSync configures time synchronization management.
	TimeSync timesync.Config `json:"time_sync"`
	// Accounts narrows local user, sudo and SSH key management
	// (policy.users switches it on or off).
	Accounts accounts.Config `json:"accounts"`
	// Firewall configures the firewall backend and its rollback guard
	// (policy.firewall switches it on or off).
	Firewall firewall.Config `json:"firewall"`
	// Kubernetes configures k3s/RKE2 provisioning (policy.kubernetes
	// switches it on or off).
	Kubernetes k8sprov.Config `json:"kubernetes"`
	// Containers configures Docker/Podman access and the Compose policy
	// (policy.containers switches it on or off). Zero values take the
	// package defaults.
	Containers containers.Config `json:"containers"`
	// Gameservers configures gameserver instances (policy.gameservers
	// switches it on or off). Zero values take the package defaults.
	Gameservers gameservers.Config `json:"gameservers"`
	// Backups configures file and database backups (policy.backups
	// switches it on or off).
	Backups backups.Config `json:"backups"`
	// ClusterTools configures the Proxmox VE, Ceph, keepalived, Patroni and
	// Redis Sentinel tools (policy.clustertools switches them on or off).
	ClusterTools clustertools.Config `json:"clustertools"`
	// SelfUpdate tunes the agent self-update (policy.self_update switches
	// it on or off). Zero values take the package defaults.
	SelfUpdate selfupdate.Config `json:"self_update"`
	Policy     Policy            `json:"policy"`
	Log        Log               `json:"log"`

	// policyNotices lists capabilities that were switched off because an
	// existing "policy" section predates them (see failClosedPolicy).
	policyNotices []string
}

// Services groups the configuration of the service, log and stream features
// (agent.json "services"). Every field is optional; zero values take the
// defaults of the respective package.
type Services struct {
	Systemd  systemd.Config    `json:"systemd"`
	Journal  journal.Config    `json:"journal"`
	Streams  streams.Config    `json:"streams"`
	Terminal termconfig.Config `json:"terminal"`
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
	Terminal bool `json:"terminal"`
	// TerminalUsers are the local accounts a web terminal may log in as.
	// An empty list denies every terminal.
	TerminalUsers []string `json:"terminal_users"`
	// Services allows listing, inspecting and controlling systemd units and
	// reading the journal.
	Services bool `json:"services"`
	// System allows reading and changing kernel parameters (sysctl) and the
	// time synchronization configuration.
	System     bool        `json:"system"`
	Files      FilesPolicy `json:"files"`
	Firewall   bool        `json:"firewall"`
	Packages   bool        `json:"packages"`
	Users      bool        `json:"users"`
	Kubernetes bool        `json:"kubernetes"`
	// Containers allows managing Docker/Podman containers, images and
	// Compose stacks (including exec into containers).
	Containers bool `json:"containers"`
	// Gameservers allows installing and controlling gameserver instances
	// (dedicated users, systemd units, console).
	Gameservers bool `json:"gameservers"`
	// Backups allows file and database backups, restores and restore tests.
	Backups bool `json:"backups"`
	// ClusterTools allows the Proxmox VE, Ceph, keepalived, Patroni and
	// Redis Sentinel actions. Off by default: only relevant on such nodes.
	ClusterTools bool `json:"clustertools"`
	// SelfUpdate allows the signed agent_update action: the agent replaces
	// its own binary with a release signed by the release key embedded in
	// the running agent (the panel cannot sign releases). On for new
	// installations; an existing policy section without the key keeps it
	// off (laterCapabilities).
	SelfUpdate bool `json:"self_update"`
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
		Packages:     pkgmgr.DefaultConfig(),
		Sysctl:       sysctl.DefaultConfig(),
		TimeSync:     timesync.DefaultConfig(),
		Accounts:     accounts.DefaultConfig(),
		Firewall:     firewall.DefaultConfig(),
		Kubernetes:   k8sprov.DefaultConfig(),
		Containers:   containers.Config{}.WithDefaults(),
		Gameservers:  gameservers.Config{}.WithDefaults(),
		Backups:      backups.DefaultConfig(),
		ClusterTools: clustertools.DefaultConfig(),
		SelfUpdate:   selfupdate.DefaultConfig(),
		Policy: Policy{
			Terminal:      true,
			TerminalUsers: termconfig.DefaultAllowedUsers(),
			Services:      true,
			System:        true,
			Files:         FilesPolicy{Enabled: true, AllowedRoots: []string{"/etc", "/srv", "/var/log", "/home"}},
			Firewall:      true,
			Packages:      true,
			Users:         true,
			Kubernetes:    true,
			Containers:    true,
			Gameservers:   true,
			Backups:       true,
			ClusterTools:  false,
			SelfUpdate:    true,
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
	cfg, err := decode(data)
	if err != nil {
		return Config{}, err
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
	if path == "" {
		return Config{}, errors.New("read config: empty path")
	}
	cfg := Default()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	return decode(data)
}

// decode decodes configuration JSON on top of Default() without validating it.
func decode(data []byte) (Config, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return Config{}, errors.New("parse config: expected JSON object")
	}
	cfg := Default()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return Config{}, errors.New("parse config: trailing data after JSON object")
		}
		return Config{}, fmt.Errorf("parse config: trailing data: %w", err)
	}
	if err := cfg.failClosedPolicy(data); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// laterCapabilities are policy keys added after the first agent release. The
// permissive default of Default() only applies to a configuration without a
// "policy" section (a new installation). An existing policy section that does
// not mention one of them was written before the capability existed; an
// administrator may have restricted it deliberately, and an agent update must
// not widen it (SECURITY.md 4.2). Such capabilities stay off until the key is
// set explicitly.
var laterCapabilities = []struct {
	key string
	set func(*Policy)
}{
	{key: "services", set: func(p *Policy) { p.Services = false }},
	{key: "system", set: func(p *Policy) { p.System = false }},
	{key: "containers", set: func(p *Policy) { p.Containers = false }},
	{key: "gameservers", set: func(p *Policy) { p.Gameservers = false }},
	{key: "backups", set: func(p *Policy) { p.Backups = false }},
	{key: "self_update", set: func(p *Policy) { p.SelfUpdate = false }},
}

func (c *Config) failClosedPolicy(data []byte) error {
	var raw struct {
		Policy map[string]json.RawMessage `json:"policy"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	if raw.Policy == nil {
		return nil
	}
	c.policyNotices = nil
	for _, lc := range laterCapabilities {
		val, ok := raw.Policy[lc.key]
		if !ok || bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			lc.set(&c.Policy)
			c.policyNotices = append(c.policyNotices, lc.key)
		}
	}
	return nil
}

// PolicyNotices returns the capabilities that are off only because the
// existing "policy" section of agent.json does not mention them. The agent
// logs them so that the administrator can decide explicitly.
func (c Config) PolicyNotices() []string { return slices.Clone(c.policyNotices) }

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

// Limits for policy.files.allowed_roots (matches panel gateway MaxFileRoots /
// MaxFileRootLen and docs/ARCHITECTURE.md).
const (
	maxFileRoots   = 64
	maxFileRootLen = 4096
)

func hasControlChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

func hasInvalidHostChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return r <= 0x20 || r == 0x7f || strings.ContainsRune("/\\@?#[]", r)
	}) >= 0
}

func validatePort(port string) error {
	if port == "" || strings.HasPrefix(port, "0") {
		return fmt.Errorf("invalid port %q", port)
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}

// ValidateEnrollURL checks that u is an absolute https URL without query or fragment.
func ValidateEnrollURL(u string) error {
	if strings.TrimSpace(u) != u {
		return errors.New("must not contain leading or trailing whitespace")
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "https" {
		return errors.New("must use https")
	}
	hostname := parsed.Hostname()
	if parsed.Host == "" || hostname == "" {
		return errors.New("missing host")
	}
	if strings.HasPrefix(parsed.Host, "[") {
		if addr, err := netip.ParseAddr(hostname); err != nil || !addr.Is6() {
			return fmt.Errorf("invalid IPv6 host %q", hostname)
		}
	} else if hasInvalidHostChar(hostname) || strings.ContainsRune(hostname, ':') {
		return fmt.Errorf("invalid host %q", hostname)
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return fmt.Errorf("invalid port %q", "")
	}
	if port := parsed.Port(); port != "" {
		if err := validatePort(port); err != nil {
			return err
		}
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(u, "#") || parsed.User != nil {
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
	if strings.HasPrefix(ep, "[") {
		if addr, err := netip.ParseAddr(host); err != nil || !addr.Is6() {
			return fmt.Errorf("invalid IPv6 host %q", host)
		}
	} else if hasInvalidHostChar(host) {
		return fmt.Errorf("invalid host %q", host)
	}
	if err := validatePort(port); err != nil {
		return err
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
	seenFSTypes := make(map[string]bool, len(c.Metrics.FSTypes))
	for i, t := range c.Metrics.FSTypes {
		if t == "" || strings.ContainsAny(t, " \t\n\r/") || hasControlChar(t) {
			add(fmt.Sprintf("metrics.fs_types[%d]", i), fmt.Errorf("invalid filesystem type %q", t))
			continue
		}
		if seenFSTypes[t] {
			add(fmt.Sprintf("metrics.fs_types[%d]", i), fmt.Errorf("duplicate filesystem type %q", t))
			continue
		}
		seenFSTypes[t] = true
	}
	seenNetExclude := make(map[string]bool, len(c.Metrics.NetExclude))
	for i, p := range c.Metrics.NetExclude {
		if _, err := path.Match(p, ""); err != nil || p == "" || hasControlChar(p) {
			add(fmt.Sprintf("metrics.net_exclude[%d]", i), fmt.Errorf("invalid glob %q", p))
			continue
		}
		if seenNetExclude[p] {
			add(fmt.Sprintf("metrics.net_exclude[%d]", i), fmt.Errorf("duplicate glob %q", p))
			continue
		}
		seenNetExclude[p] = true
	}
	seenDiskDevices := make(map[string]bool, len(c.Metrics.DiskDevices))
	for i, p := range c.Metrics.DiskDevices {
		if _, err := regexp.Compile(p); err != nil || p == "" || strings.ContainsRune(p, 0) {
			add(fmt.Sprintf("metrics.disk_devices[%d]", i), fmt.Errorf("invalid regular expression %q", p))
			continue
		}
		if seenDiskDevices[p] {
			add(fmt.Sprintf("metrics.disk_devices[%d]", i), fmt.Errorf("duplicate regular expression %q", p))
			continue
		}
		seenDiskDevices[p] = true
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
	if len(c.Policy.Files.AllowedRoots) > maxFileRoots {
		add("policy.files.allowed_roots", fmt.Errorf("must have at most %d entries", maxFileRoots))
	}
	seenRoots := make(map[string]bool, len(c.Policy.Files.AllowedRoots))
	for i, r := range c.Policy.Files.AllowedRoots {
		if len(r) > maxFileRootLen {
			add(fmt.Sprintf("policy.files.allowed_roots[%d]", i), fmt.Errorf("exceeds maximum length %d", maxFileRootLen))
			continue
		}
		if !filepath.IsAbs(r) || filepath.Clean(r) != r || hasControlChar(r) {
			add(fmt.Sprintf("policy.files.allowed_roots[%d]", i), fmt.Errorf("%q must be an absolute, clean path", r))
			continue
		}
		if seenRoots[r] {
			add(fmt.Sprintf("policy.files.allowed_roots[%d]", i), fmt.Errorf("duplicate path %q", r))
			continue
		}
		seenRoots[r] = true
	}
	add("services.systemd", c.Services.Systemd.WithDefaults().Validate())
	add("services.journal", c.Services.Journal.WithDefaults().Validate())
	add("services.streams", c.Services.Streams.WithDefaults().Validate())
	add("services.terminal", c.Services.Terminal.WithDefaults().Validate())
	// The package, sysctl and time sync errors carry their section prefix.
	if err := c.Packages.Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.Sysctl.Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.TimeSync.Validate(); err != nil {
		errs = append(errs, err)
	}
	// The accounts errors are relative to their section; the firewall and
	// kubernetes errors carry their prefix.
	add("accounts", c.Accounts.Validate())
	if err := c.Firewall.Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.Kubernetes.Validate(); err != nil {
		errs = append(errs, err)
	}
	add("containers", c.Containers.WithDefaults().Validate())
	// The gameservers errors carry their prefix.
	if err := c.Gameservers.WithDefaults().Validate(); err != nil {
		errs = append(errs, err)
	}
	backupsCfg := c.Backups
	backupsCfg.ApplyDefaults()
	if err := backupsCfg.Validate(); err != nil {
		errs = append(errs, err)
	}
	// The clustertools errors carry their prefix.
	if err := c.ClusterTools.Validate(); err != nil {
		errs = append(errs, err)
	}
	// The self_update errors carry their prefix.
	if err := c.SelfUpdate.WithDefaults().Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := termconfig.ValidateAllowedUsers(c.Policy.TerminalUsers); err != nil {
		errs = append(errs, err)
	}
	seenUsers := make(map[string]bool, len(c.Policy.TerminalUsers))
	for i, u := range c.Policy.TerminalUsers {
		if seenUsers[u] {
			add(fmt.Sprintf("policy.terminal_users[%d]", i), fmt.Errorf("duplicate user %q", u))
			continue
		}
		seenUsers[u] = true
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
	CapabilityServices   Capability = "services"
	CapabilitySystem     Capability = "system"
	// Capabilities of phase 3 (containers, gameservers, backups, cluster tools).
	CapabilityContainers   Capability = "containers"
	CapabilityGameservers  Capability = "gameservers"
	CapabilityBackups      Capability = "backups"
	CapabilityClusterTools Capability = "clustertools"
	// CapabilitySelfUpdate gates the signed agent_update action.
	CapabilitySelfUpdate Capability = "self_update"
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
	case CapabilityServices:
		return p.Services
	case CapabilitySystem:
		return p.System
	case CapabilityContainers:
		return p.Containers
	case CapabilityGameservers:
		return p.Gameservers
	case CapabilityBackups:
		return p.Backups
	case CapabilityClusterTools:
		return p.ClusterTools
	case CapabilitySelfUpdate:
		return p.SelfUpdate
	}
	// Unknown capabilities are denied (fail closed).
	return false
}
