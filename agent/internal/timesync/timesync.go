// Package timesync reports and configures the time synchronization of a
// node (TimeSyncAction, TimeSyncConfigure; shared configuration "ntp" of
// logical clusters).
//
// Detection (first match wins):
//
//   - chrony: "chronyc -c tracking" succeeds (chronyd answers). Servers come
//     from the chrony configuration (server/pool/peer directives, following
//     confdir, sourcedir and include), falling back to "chronyc -c -n sources".
//   - systemd-timesyncd: "systemctl is-active systemd-timesyncd.service".
//     Status from "timedatectl show", "timedatectl show-timesync" and
//     "timedatectl timesync-status" (offset).
//   - ntpd: "ntpq -pn" succeeds. Servers from ntp.conf.
//   - otherwise "none" (synchronized from "timedatectl show" if available).
//
// offset_seconds is positive when the local clock is ahead of the reference.
// The time zone comes from the /etc/localtime symlink, /etc/timezone or
// timedatectl.
//
// Configure writes a managed drop-in and restarts the service:
//
//   - chrony: <first confdir of the main config>/zenitdeck.conf, or
//     Config.ChronyDropIn plus an "include" line in the main config when it
//     has no confdir. server/pool/peer lines of the main config are commented
//     out ("#zenitdeck-disabled# "), so only the managed servers are used.
//     Sources in other drop-ins remain and show up in the status (drift).
//   - systemd-timesyncd: Config.TimesyncdDropIn with "[Time] NTP=...".
//   - ntpd and "none": not supported.
//
// If the restart fails the previous files are restored and the service is
// restarted again. All programs are started with argument arrays through
// pkgmgr.Runner (never a shell) with a fixed PATH; servers are validated as
// host names or IP addresses.
package timesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

// Service names reported in TimeSyncStatus.service.
const (
	ServiceChrony    = "chrony"
	ServiceTimesyncd = "systemd-timesyncd"
	ServiceNTPd      = "ntpd"
	ServiceNone      = "none"
)

// MaxServers bounds TimeSyncConfigure.servers.
const MaxServers = 10

// ErrUnsupported is returned by Configure for ntpd and hosts without a
// time synchronization service.
var ErrUnsupported = errors.New("time synchronization service not supported for configuration")

// Config is the "time_sync" section of agent.json. Whether the actions are
// allowed is controlled by policy.system.
//
//	"time_sync": {
//	  "chrony_configs": ["/etc/chrony/chrony.conf", "/etc/chrony.conf"],
//	  "chrony_drop_in": "/etc/chrony.d/zenitdeck.conf",
//	  "chrony_units": ["chronyd.service", "chrony.service"],
//	  "timesyncd_drop_in": "/etc/systemd/timesyncd.conf.d/90-zenitdeck.conf",
//	  "ntp_configs": ["/etc/ntpsec/ntp.conf", "/etc/ntp.conf"],
//	  "command_timeout_seconds": 30
//	}
type Config struct {
	// ChronyConfigs are the candidate main configuration files (first
	// existing one is used).
	ChronyConfigs []string `json:"chrony_configs"`
	// ChronyDropIn is used when the main config has no confdir directive.
	ChronyDropIn string `json:"chrony_drop_in"`
	// ChronyUnits are the candidate unit names (first installed one is
	// restarted).
	ChronyUnits []string `json:"chrony_units"`
	// TimesyncdDropIn is the managed systemd-timesyncd drop-in.
	TimesyncdDropIn string `json:"timesyncd_drop_in"`
	// NTPConfigs are the candidate ntpd configuration files.
	NTPConfigs []string `json:"ntp_configs"`
	// CommandTimeoutSeconds bounds every external command.
	CommandTimeoutSeconds int `json:"command_timeout_seconds"`
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		ChronyConfigs:         []string{"/etc/chrony/chrony.conf", "/etc/chrony.conf"},
		ChronyDropIn:          "/etc/chrony.d/zenitdeck.conf",
		ChronyUnits:           []string{"chronyd.service", "chrony.service"},
		TimesyncdDropIn:       "/etc/systemd/timesyncd.conf.d/90-zenitdeck.conf",
		NTPConfigs:            []string{"/etc/ntpsec/ntp.conf", "/etc/ntp.conf"},
		CommandTimeoutSeconds: 30,
	}
}

var unitRe = regexp.MustCompile(`^[a-zA-Z0-9_.@-]+\.service$`)

// Validate checks the configuration (field names relative to "time_sync").
func (c Config) Validate() error {
	var errs []error
	absPath := func(field, p string) {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			errs = append(errs, fmt.Errorf("time_sync.%s: %q must be an absolute, clean path", field, p))
		}
	}
	if len(c.ChronyConfigs) == 0 {
		errs = append(errs, errors.New("time_sync.chrony_configs: must not be empty"))
	}
	for i, p := range c.ChronyConfigs {
		absPath(fmt.Sprintf("chrony_configs[%d]", i), p)
	}
	absPath("chrony_drop_in", c.ChronyDropIn)
	absPath("timesyncd_drop_in", c.TimesyncdDropIn)
	if !strings.HasSuffix(c.TimesyncdDropIn, ".conf") {
		errs = append(errs, errors.New("time_sync.timesyncd_drop_in: must end in .conf"))
	}
	for i, p := range c.NTPConfigs {
		absPath(fmt.Sprintf("ntp_configs[%d]", i), p)
	}
	if len(c.ChronyUnits) == 0 {
		errs = append(errs, errors.New("time_sync.chrony_units: must not be empty"))
	}
	for i, u := range c.ChronyUnits {
		if !unitRe.MatchString(u) {
			errs = append(errs, fmt.Errorf("time_sync.chrony_units[%d]: invalid unit name %q", i, u))
		}
	}
	if c.CommandTimeoutSeconds < 1 || c.CommandTimeoutSeconds > 600 {
		errs = append(errs, errors.New("time_sync.command_timeout_seconds: must be between 1 and 600"))
	}
	return errors.Join(errs...)
}

// Status is the time synchronization state.
type Status struct {
	Service       string
	Synchronized  bool
	OffsetSeconds float64
	Servers       []string
	Timezone      string
}

// TimeSync implements status and configuration.
type TimeSync struct {
	Sys *pkgmgr.System
	Cfg Config
}

// New returns a TimeSync for sys (nil = host).
func New(sys *pkgmgr.System, cfg Config) (*TimeSync, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if sys == nil {
		sys = pkgmgr.HostSystem()
	}
	return &TimeSync{Sys: sys, Cfg: cfg}, nil
}

func (t *TimeSync) path(p string) string { return filepath.Join(t.Sys.Root, p) }

// run runs a program found in the fixed search path. ok is false if the
// program is not installed.
func (t *TimeSync) run(ctx context.Context, name string, args ...string) (pkgmgr.Result, bool, error) {
	p, found := t.Sys.LookPath(name)
	if !found {
		return pkgmgr.Result{}, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.Cfg.CommandTimeoutSeconds)*time.Second)
	defer cancel()
	res, err := t.Sys.Runner.Run(ctx, pkgmgr.Command{Path: p, Args: args})
	return res, true, err
}

// Detect returns the active service name.
func (t *TimeSync) Detect(ctx context.Context) (string, error) {
	s, _, err := t.detect(ctx)
	return s, err
}

// detect returns the service and, for chrony, the tracking output.
func (t *TimeSync) detect(ctx context.Context) (string, string, error) {
	res, ok, err := t.run(ctx, "chronyc", "-c", "tracking")
	if err != nil {
		return "", "", err
	}
	if ok && res.ExitCode == 0 {
		return ServiceChrony, res.Stdout, nil
	}
	res, ok, err = t.run(ctx, "systemctl", "is-active", "--quiet", "systemd-timesyncd.service")
	if err != nil {
		return "", "", err
	}
	if ok && res.ExitCode == 0 {
		return ServiceTimesyncd, "", nil
	}
	res, ok, err = t.run(ctx, "ntpq", "-pn")
	if err != nil {
		return "", "", err
	}
	if ok && res.ExitCode == 0 {
		return ServiceNTPd, res.Stdout, nil
	}
	return ServiceNone, "", nil
}

// Status reports the time synchronization state.
func (t *TimeSync) Status(ctx context.Context) (*Status, error) {
	svc, out, err := t.detect(ctx)
	if err != nil {
		return nil, err
	}
	st := &Status{Service: svc}
	var props map[string]string
	if res, ok, err := t.run(ctx, "timedatectl", "show", "-p", "NTPSynchronized", "-p", "Timezone"); err != nil {
		return nil, err
	} else if ok && res.ExitCode == 0 {
		props = ParseProperties(res.Stdout)
	}
	switch svc {
	case ServiceChrony:
		tr, err := ParseChronyTracking(out)
		if err != nil {
			return nil, err
		}
		st.Synchronized, st.OffsetSeconds = tr.Synchronized, tr.OffsetSeconds
		st.Servers = t.chronyServers()
		if len(st.Servers) == 0 {
			if res, ok, err := t.run(ctx, "chronyc", "-c", "-n", "sources"); err != nil {
				return nil, err
			} else if ok && res.ExitCode == 0 {
				st.Servers = ParseChronySources(res.Stdout)
			}
		}
	case ServiceTimesyncd:
		st.Synchronized = props["NTPSynchronized"] == "yes"
		res, ok, err := t.run(ctx, "timedatectl", "show-timesync", "-p", "SystemNTPServers", "-p", "LinkNTPServers", "-p", "FallbackNTPServers")
		if err != nil {
			return nil, err
		}
		if ok && res.ExitCode == 0 {
			st.Servers = TimesyncdServers(ParseProperties(res.Stdout))
		}
		res, ok, err = t.run(ctx, "timedatectl", "timesync-status")
		if err != nil {
			return nil, err
		}
		if ok && res.ExitCode == 0 {
			if off, found := ParseTimesyncOffset(res.Stdout); found {
				st.OffsetSeconds = off
			}
		}
	case ServiceNTPd:
		st.Synchronized, st.OffsetSeconds, st.Servers = ParseNTPQ(out)
		if conf := t.ntpServers(); len(conf) > 0 {
			st.Servers = conf
		}
	default:
		st.Synchronized = props["NTPSynchronized"] == "yes"
	}
	st.Timezone = t.timezone(props["Timezone"])
	return st, nil
}

// timezone determines the IANA zone name.
func (t *TimeSync) timezone(fallback string) string {
	if target, err := os.Readlink(t.path("/etc/localtime")); err == nil {
		if _, zone, ok := strings.Cut(target, "zoneinfo/"); ok && validZone(zone) {
			return zone
		}
	}
	if b, err := os.ReadFile(t.path("/etc/timezone")); err == nil {
		if z := strings.TrimSpace(string(b)); validZone(z) {
			return z
		}
	}
	if validZone(fallback) {
		return fallback
	}
	return ""
}

var zoneRe = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$`)

func validZone(z string) bool { return len(z) <= 64 && zoneRe.MatchString(z) }

// ValidateServers checks a TimeSyncConfigure server list.
func ValidateServers(servers []string) error {
	if len(servers) == 0 {
		return errors.New("no time servers given")
	}
	if len(servers) > MaxServers {
		return fmt.Errorf("too many time servers (%d > %d)", len(servers), MaxServers)
	}
	seen := map[string]bool{}
	for _, s := range servers {
		if !ValidServer(s) {
			return fmt.Errorf("invalid time server %q", s)
		}
		if seen[strings.ToLower(s)] {
			return fmt.Errorf("duplicate time server %q", s)
		}
		seen[strings.ToLower(s)] = true
	}
	return nil
}

var hostLabelRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// ValidServer reports whether s is a host name (RFC 1123) or an IP address.
func ValidServer(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	if ip := net.ParseIP(s); ip != nil {
		return !strings.Contains(s, "%")
	}
	for _, l := range strings.Split(strings.TrimSuffix(s, "."), ".") {
		if !hostLabelRe.MatchString(l) {
			return false
		}
	}
	return true
}

// Configure sets the servers of the active service and returns the status
// afterwards.
func (t *TimeSync) Configure(ctx context.Context, servers []string) (*Status, error) {
	if err := ValidateServers(servers); err != nil {
		return nil, err
	}
	svc, _, err := t.detect(ctx)
	if err != nil {
		return nil, err
	}
	var changes []fileChange
	var unit string
	switch svc {
	case ServiceChrony:
		if changes, err = t.chronyChanges(servers); err != nil {
			return nil, err
		}
		unit = t.chronyUnit()
	case ServiceTimesyncd:
		changes = []fileChange{{path: t.Cfg.TimesyncdDropIn, data: []byte(TimesyncdDropIn(servers)), mode: 0o644}}
		unit = "systemd-timesyncd.service"
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupported, svc)
	}
	backups, err := t.apply(changes)
	if err != nil {
		if rerr := t.restore(backups); rerr != nil {
			return nil, fmt.Errorf("%w (restoring the previous configuration failed: %w)", err, rerr)
		}
		return nil, err
	}
	if err := t.restart(ctx, unit); err != nil {
		rerr := t.restore(backups)
		_ = t.restart(ctx, unit)
		if rerr != nil {
			return nil, fmt.Errorf("%w (restoring the previous configuration failed: %w)", err, rerr)
		}
		return nil, fmt.Errorf("%w (previous configuration restored)", err)
	}
	return t.Status(ctx)
}

func (t *TimeSync) restart(ctx context.Context, unit string) error {
	res, ok, err := t.run(ctx, "systemctl", "restart", unit)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("systemctl not found")
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("systemctl restart %s exited with status %d: %s", unit, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// chronyUnit returns the first configured unit whose unit file exists.
func (t *TimeSync) chronyUnit() string {
	for _, u := range t.Cfg.ChronyUnits {
		for _, dir := range []string{"/etc/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
			if _, err := os.Stat(t.path(filepath.Join(dir, u))); err == nil {
				return u
			}
		}
	}
	return t.Cfg.ChronyUnits[0]
}

// fileChange is a file to write (data == nil: remove).
type fileChange struct {
	path string
	data []byte
	mode os.FileMode
}

type backup struct {
	path   string
	data   []byte
	mode   os.FileMode
	exists bool
}

// apply writes the changes atomically and returns backups of the previous
// state (also of the changes written before a failure).
func (t *TimeSync) apply(changes []fileChange) ([]backup, error) {
	var bs []backup
	for _, c := range changes {
		full := t.path(c.path)
		b := backup{path: c.path}
		if fi, err := os.Stat(full); err == nil {
			data, err := os.ReadFile(full)
			if err != nil {
				return bs, err
			}
			b.data, b.mode, b.exists = data, fi.Mode().Perm(), true
		} else if !errors.Is(err, os.ErrNotExist) {
			return bs, err
		}
		if b.exists && bytes.Equal(b.data, c.data) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { //nolint:gosec // configuration directories below /etc are world-readable by convention
			return bs, err
		}
		mode := c.mode
		if b.exists {
			mode = b.mode
		}
		bs = append(bs, b)
		if err := fsutil.WriteFileAtomic(full, c.data, mode); err != nil {
			return bs, fmt.Errorf("write %s: %w", c.path, err)
		}
	}
	return bs, nil
}

func (t *TimeSync) restore(bs []backup) error {
	var errs []error
	for i := len(bs) - 1; i >= 0; i-- {
		b := bs[i]
		full := t.path(b.path)
		if !b.exists {
			if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		if err := fsutil.WriteFileAtomic(full, b.data, b.mode); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// --- chrony ----------------------------------------------------------------

const (
	managedHeader  = "# Managed by ZenitDeck (TimeSyncConfigure). Manual changes are overwritten.\n"
	disabledPrefix = "#zenitdeck-disabled# "
)

// mainChronyConfig returns the first existing main config ("" if none).
func (t *TimeSync) mainChronyConfig() string {
	for _, p := range t.Cfg.ChronyConfigs {
		if _, err := os.Stat(t.path(p)); err == nil {
			return p
		}
	}
	return ""
}

// ChronyDropIn renders the managed chrony drop-in.
func ChronyDropIn(servers []string) string {
	var b strings.Builder
	b.WriteString(managedHeader)
	for _, s := range servers {
		b.WriteString("server " + s + " iburst\n")
	}
	return b.String()
}

// RewriteChronyMain comments out the server/pool/peer directives of a
// chrony main config and, if include is not empty, makes sure an
// "include <include>" line exists. It returns the new content.
func RewriteChronyMain(content, include string) string {
	var out []string
	hasInclude := false
	ls := strings.Split(content, "\n")
	if len(ls) > 0 && ls[len(ls)-1] == "" {
		ls = ls[:len(ls)-1]
	}
	for _, l := range ls {
		f := strings.Fields(l)
		if len(f) >= 2 {
			switch strings.ToLower(f[0]) {
			case "server", "pool", "peer":
				out = append(out, disabledPrefix+l)
				continue
			case "include":
				if f[1] == include {
					hasInclude = true
				}
			}
		}
		out = append(out, l)
	}
	if include != "" && !hasInclude {
		out = append(out, "# Added by ZenitDeck: managed time servers.", "include "+include)
	}
	return strings.Join(out, "\n") + "\n"
}

// chronyDirectives returns the directives (fields) of a config file.
func chronyDirectives(content string) [][]string {
	var res [][]string
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.ContainsRune("#;!%", rune(l[0])) {
			continue
		}
		res = append(res, strings.Fields(l))
	}
	return res
}

func (t *TimeSync) chronyChanges(servers []string) ([]fileChange, error) {
	main := t.mainChronyConfig()
	if main == "" {
		return nil, errors.New("chrony configuration file not found")
	}
	content, err := os.ReadFile(t.path(main))
	if err != nil {
		return nil, err
	}
	dropIn, include := t.Cfg.ChronyDropIn, t.Cfg.ChronyDropIn
	for _, d := range chronyDirectives(string(content)) {
		if strings.ToLower(d[0]) == "confdir" && len(d) >= 2 && filepath.IsAbs(d[1]) {
			dropIn, include = filepath.Join(filepath.Clean(d[1]), "zenitdeck.conf"), ""
			break
		}
	}
	return []fileChange{
		{path: dropIn, data: []byte(ChronyDropIn(servers)), mode: 0o644},
		{path: main, data: []byte(RewriteChronyMain(string(content), include)), mode: 0o644},
	}, nil
}

// chronyServers parses the configured sources (main config, confdir,
// sourcedir, include; one level of nesting below the main config).
func (t *TimeSync) chronyServers() []string {
	main := t.mainChronyConfig()
	if main == "" {
		return nil
	}
	var servers []string
	var walk func(p string, depth int)
	walk = func(p string, depth int) {
		b, err := os.ReadFile(t.path(p))
		if err != nil {
			return
		}
		for _, d := range chronyDirectives(string(b)) {
			if len(d) < 2 {
				continue
			}
			switch strings.ToLower(d[0]) {
			case "server", "pool", "peer":
				servers = append(servers, d[1])
			case "confdir", "sourcedir", "include":
				if depth > 1 {
					continue
				}
				for _, f := range t.chronyIncluded(strings.ToLower(d[0]), d[1:]) {
					walk(f, depth+1)
				}
			}
		}
	}
	walk(main, 0)
	return unique(servers)
}

// chronyIncluded expands confdir (*.conf), sourcedir (*.sources) and
// include (glob) to file paths (relative to Root).
func (t *TimeSync) chronyIncluded(directive string, args []string) []string {
	var out []string
	add := func(pattern string) {
		if !filepath.IsAbs(pattern) {
			return
		}
		matches, _ := filepath.Glob(t.path(pattern))
		sort.Strings(matches)
		for _, m := range matches {
			rel, err := filepath.Rel(t.Sys.Root, m)
			if err == nil {
				out = append(out, "/"+rel)
			}
		}
	}
	switch directive {
	case "include":
		add(args[0])
	case "confdir":
		for _, d := range args {
			add(filepath.Join(d, "*.conf"))
		}
	case "sourcedir":
		for _, d := range args {
			add(filepath.Join(d, "*.sources"))
		}
	}
	return out
}

// ChronyTracking is the parsed "chronyc -c tracking" output.
type ChronyTracking struct {
	RefID         string
	Synchronized  bool
	OffsetSeconds float64
	LeapStatus    string
}

// ParseChronyTracking parses the CSV tracking report (14 fields: ref ID,
// name, stratum, ref time, system time correction, last offset, RMS offset,
// frequency, residual frequency, skew, root delay, root dispersion, update
// interval, leap status). A positive correction means the clock is slow.
func ParseChronyTracking(out string) (*ChronyTracking, error) {
	line := strings.TrimSpace(out)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	f := strings.Split(line, ",")
	if len(f) < 14 {
		return nil, fmt.Errorf("unexpected chronyc tracking output %q", line)
	}
	corr, err := strconv.ParseFloat(f[4], 64)
	if err != nil {
		return nil, fmt.Errorf("unexpected chronyc tracking offset %q", f[4])
	}
	tr := &ChronyTracking{RefID: f[0], LeapStatus: f[13], OffsetSeconds: -corr}
	tr.Synchronized = tr.LeapStatus != "Not synchronised" && //nolint:misspell // chronyc output
		f[0] != "00000000" && f[0] != "7F7F0101"
	return tr, nil
}

// ParseChronySources returns the server names of "chronyc -c -n sources"
// (mode "^" = server, "=" = peer; reference clocks "#" are skipped).
func ParseChronySources(out string) []string {
	var res []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), ",")
		if len(f) >= 3 && (f[0] == "^" || f[0] == "=") && f[2] != "" {
			res = append(res, f[2])
		}
	}
	return unique(res)
}

// --- systemd-timesyncd -----------------------------------------------------

// TimesyncdDropIn renders the managed timesyncd drop-in.
func TimesyncdDropIn(servers []string) string {
	return managedHeader + "[Time]\nNTP=" + strings.Join(servers, " ") + "\n"
}

// ParseProperties parses "Key=Value" lines (timedatectl show).
func ParseProperties(out string) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			m[k] = v
		}
	}
	return m
}

// TimesyncdServers returns the servers timesyncd uses: the system servers
// (timesyncd.conf NTP=), otherwise the per-link (DHCP) servers, otherwise
// the fallback servers.
func TimesyncdServers(p map[string]string) []string {
	for _, k := range []string{"SystemNTPServers", "LinkNTPServers", "FallbackNTPServers"} {
		if s := strings.Fields(p[k]); len(s) > 0 {
			return unique(s)
		}
	}
	return nil
}

// ParseTimesyncOffset extracts "Offset: -1.264ms" from
// "timedatectl timesync-status" and converts it to "local clock ahead"
// seconds.
func ParseTimesyncOffset(out string) (float64, bool) {
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), ":")
		if !ok || strings.TrimSpace(k) != "Offset" {
			continue
		}
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			return 0, false
		}
		return -d.Seconds(), true
	}
	return 0, false
}

// --- ntpd ------------------------------------------------------------------

// ParseNTPQ parses "ntpq -pn": the peer marked "*" (or "o") is the system
// peer; its offset column is in milliseconds (positive: server ahead).
func ParseNTPQ(out string) (synced bool, offset float64, servers []string) {
	for _, l := range strings.Split(out, "\n") {
		if len(l) < 2 || strings.HasPrefix(l, "=") || strings.HasPrefix(strings.TrimSpace(l), "remote") {
			continue
		}
		tally := l[0]
		f := strings.Fields(l[1:])
		if len(f) < 9 || !strings.ContainsRune(" *+-#ox.", rune(tally)) {
			continue
		}
		servers = append(servers, f[0])
		if tally == '*' || tally == 'o' {
			synced = true
			if ms, err := strconv.ParseFloat(f[8], 64); err == nil {
				offset = -ms / 1000
			}
		}
	}
	return synced, offset, unique(servers)
}

func (t *TimeSync) ntpServers() []string {
	for _, p := range t.Cfg.NTPConfigs {
		b, err := os.ReadFile(t.path(p))
		if err != nil {
			continue
		}
		var s []string
		for _, d := range chronyDirectives(string(b)) {
			if len(d) >= 2 && (d[0] == "server" || d[0] == "pool" || d[0] == "peer") {
				s = append(s, d[1])
			}
		}
		return unique(s)
	}
	return nil
}

func unique(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
