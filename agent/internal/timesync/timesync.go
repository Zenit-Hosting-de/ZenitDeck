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
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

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

const (
	// maxCommandStdout and maxCommandStderr bound captured command output so
	// misbehaving tools cannot exhaust agent memory.
	maxCommandStdout = 256 << 10 // 256 KiB
	maxCommandStderr = 64 << 10  // 64 KiB
	rollbackTimeout  = 30 * time.Second
	execKillDelay    = 5 * time.Second
)

// TimeSync implements status and configuration.
type TimeSync struct {
	mu  sync.Mutex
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

func (t *TimeSync) commandTimeout() time.Duration {
	if s := t.Cfg.CommandTimeoutSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return rollbackTimeout
}

func (t *TimeSync) rollbackTimeout() time.Duration {
	if s := t.Cfg.CommandTimeoutSeconds; s > 0 {
		return max(time.Duration(s)*time.Second, rollbackTimeout)
	}
	return rollbackTimeout
}

// limitedBuffer captures at most max bytes and discards the rest so a
// misbehaving command cannot exhaust memory.
type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// runBoundedExec executes path directly with bounded stdout and stderr buffers
// and process-group termination on cancellation.
func runBoundedExec(ctx context.Context, path string, args []string, maxStdout, maxStderr int) (pkgmgr.Result, error) {
	if !filepath.IsAbs(path) {
		return pkgmgr.Result{}, errors.New("timesync: command path must be absolute")
	}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- absolute path from fixed SearchPath, arguments built by this package
	cmd.Env = pkgmgr.BaseEnv()
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = execKillDelay

	outBuf := &limitedBuffer{max: maxStdout}
	errBuf := &limitedBuffer{max: maxStderr}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return pkgmgr.Result{}, err
	}
	werr := cmd.Wait()

	res := pkgmgr.Result{
		Stdout: outBuf.String(),
		Stderr: errBuf.String(),
	}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var ee *exec.ExitError
	if werr != nil && !errors.As(werr, &ee) {
		return res, werr
	}
	return res, nil
}

// run runs a program found in the fixed search path with bounded stdout and
// stderr buffers. ok is false if the program is not installed.
func (t *TimeSync) run(ctx context.Context, name string, args ...string) (pkgmgr.Result, bool, error) {
	p, found := t.Sys.LookPath(name)
	if !found {
		return pkgmgr.Result{}, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, t.commandTimeout())
	defer cancel()
	var (
		res pkgmgr.Result
		err error
	)
	switch t.Sys.Runner.(type) {
	case pkgmgr.ExecRunner, *pkgmgr.ExecRunner:
		res, err = runBoundedExec(ctx, p, args, maxCommandStdout, maxCommandStderr)
	default:
		res, err = t.Sys.Runner.Run(ctx, pkgmgr.Command{Path: p, Args: args})
		if len(res.Stdout) > maxCommandStdout {
			res.Stdout = res.Stdout[:maxCommandStdout]
		}
		if len(res.Stderr) > maxCommandStderr {
			res.Stderr = res.Stderr[:maxCommandStderr]
		}
	}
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
// afterwards. Concurrent calls are serialized.
func (t *TimeSync) Configure(ctx context.Context, servers []string) (*Status, error) {
	if err := ValidateServers(servers); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	backups, err := t.apply(changes)
	if err != nil {
		if rerr := t.restore(backups); rerr != nil {
			return nil, fmt.Errorf("%w (restoring the previous configuration failed: %w)", err, rerr)
		}
		return nil, err
	}
	if err := t.restart(ctx, unit); err != nil {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.rollbackTimeout())
		defer cancel()
		rerr := t.restore(backups)
		rrErr := t.restart(rollbackCtx, unit)
		if rerr != nil {
			if rrErr != nil {
				return nil, fmt.Errorf("%w (restoring the previous configuration failed: %w; rollback restart failed: %w)", err, rerr, rrErr)
			}
			return nil, fmt.Errorf("%w (restoring the previous configuration failed: %w)", err, rerr)
		}
		if rrErr != nil {
			return nil, fmt.Errorf("%w (previous configuration restored; rollback restart failed: %w)", err, rrErr)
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
// state (also of the changes written before a failure). Caller must hold t.mu.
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

// restore reverts backups in reverse order. Caller must hold t.mu.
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

// maxAbsOffsetSeconds rejects implausibly large or overflowing offsets (~285
// years) while accommodating realistic dead-RTC-battery clock skew (e.g. 1970
// vs. current year).
const maxAbsOffsetSeconds = 9e9

func normalizeZero(v float64) float64 {
	if v == 0 {
		return 0
	}
	return v
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

// normalizeDecimalComma converts a single localized decimal comma between
// digits (e.g. "-2,500") to a dot when no dot is present.
func normalizeDecimalComma(s string) string {
	if strings.ContainsRune(s, '.') {
		return s
	}
	idx := strings.IndexByte(s, ',')
	if idx <= 0 || idx >= len(s)-1 || strings.IndexByte(s[idx+1:], ',') >= 0 {
		return s
	}
	if isASCIIDigit(s[idx-1]) && isASCIIDigit(s[idx+1]) {
		return s[:idx] + "." + s[idx+1:]
	}
	return s
}

func parseFiniteDecimal(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "_xX") {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func truncateForErr(s string) string {
	const maxLen = 256
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

// ParseChronyTracking parses the CSV tracking report (14 fields: ref ID,
// name, stratum, ref time, system time correction, last offset, RMS offset,
// frequency, residual frequency, skew, root delay, root dispersion, update
// interval, leap status). A positive correction means the clock is slow.
func ParseChronyTracking(out string) (*ChronyTracking, error) {
	line := strings.TrimSpace(out)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	f := strings.Split(line, ",")
	if len(f) < 14 {
		return nil, fmt.Errorf("unexpected chronyc tracking output %q", truncateForErr(line))
	}
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	if f[0] == "" || f[13] == "" {
		return nil, fmt.Errorf("unexpected chronyc tracking output %q", truncateForErr(line))
	}
	corr, ok := parseFiniteDecimal(f[4])
	if !ok || math.Abs(corr) > maxAbsOffsetSeconds {
		return nil, fmt.Errorf("unexpected chronyc tracking offset %q", truncateForErr(f[4]))
	}
	tr := &ChronyTracking{RefID: f[0], LeapStatus: f[13], OffsetSeconds: normalizeZero(-corr)}
	tr.Synchronized = !strings.EqualFold(tr.LeapStatus, "Not synchronised") && //nolint:misspell // chronyc output
		!strings.EqualFold(tr.LeapStatus, "Not synchronized") &&
		f[0] != "00000000" && !strings.EqualFold(f[0], "7F7F0101")
	return tr, nil
}

// ParseChronySources returns the server names of "chronyc -c -n sources"
// (mode "^" = server, "=" = peer; reference clocks "#" are skipped).
func ParseChronySources(out string) []string {
	var res []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), ",")
		if len(f) >= 3 {
			mode, name := strings.TrimSpace(f[0]), strings.TrimSpace(f[2])
			if (mode == "^" || mode == "=") && name != "" {
				res = append(res, name)
			}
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

var timespanUnitSeconds = map[string]float64{
	"ns":    1e-9,
	"us":    1e-6,
	"µs":    1e-6, // U+00B5 micro sign
	"μs":    1e-6, // U+03BC Greek small letter mu
	"ms":    1e-3,
	"s":     1,
	"sec":   1,
	"m":     60,
	"min":   60,
	"h":     3600,
	"d":     86400,
	"w":     7 * 86400,
	"month": 2629800,  // systemd USEC_PER_MONTH (30.4375 days)
	"y":     31557600, // systemd USEC_PER_YEAR (365.25 days)
}

func skipSpace(s string, i int) int {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			break
		}
		i += size
	}
	return i
}

// parseTimespanSeconds parses Go duration strings and systemd format_timespan
// values (including compound spans like "-1min 23.456s", unexpected spacing,
// and localized decimal commas) into seconds.
func parseTimespanSeconds(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	sign := 1.0
	i := 0
	if s[i] == '+' || s[i] == '-' {
		if s[i] == '-' {
			sign = -1.0
		}
		i = skipSpace(s, i+1)
		if i >= len(s) {
			return 0, false
		}
	}
	if s[i:] == "0" {
		return 0, true
	}
	var total float64
	parsedAny := false
	for i < len(s) {
		i = skipSpace(s, i)
		if i >= len(s) {
			break
		}
		numStart := i
		intDigits := 0
		for i < len(s) && isASCIIDigit(s[i]) {
			i++
			intDigits++
		}
		fracDigits := 0
		sep := byte(0)
		if i < len(s) && (s[i] == '.' || s[i] == ',') {
			sep = s[i]
			i++
			for i < len(s) && isASCIIDigit(s[i]) {
				i++
				fracDigits++
			}
		}
		if intDigits == 0 && fracDigits == 0 {
			return 0, false
		}
		if sep == ',' && (intDigits == 0 || fracDigits == 0) {
			return 0, false
		}
		numStr := s[numStart:i]
		if sep == ',' {
			numStr = strings.Replace(numStr, ",", ".", 1)
		}
		val, err := strconv.ParseFloat(numStr, 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			return 0, false
		}
		i = skipSpace(s, i)
		unitStart := i
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) || (r >= '0' && r <= '9') || r == '.' || r == ',' {
				break
			}
			i += size
		}
		factor, ok := timespanUnitSeconds[s[unitStart:i]]
		if !ok {
			return 0, false
		}
		part := val * factor
		if math.IsNaN(part) || math.IsInf(part, 0) || total > maxAbsOffsetSeconds-part {
			return 0, false
		}
		total += part
		parsedAny = true
	}
	if !parsedAny {
		return 0, false
	}
	return normalizeZero(sign * total), true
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
		off, ok := parseTimespanSeconds(v)
		if !ok {
			return 0, false
		}
		return normalizeZero(-off), true
	}
	return 0, false
}

// --- ntpd ------------------------------------------------------------------

// ParseNTPQ parses "ntpq -pn": the peer marked "*" (or "o") is the system
// peer; its offset column is in milliseconds (positive: server ahead).
func ParseNTPQ(out string) (synced bool, offset float64, servers []string) {
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimRight(l, "\r")
		trimmedLine := strings.TrimSpace(l)
		if len(l) < 2 || trimmedLine == "" || strings.HasPrefix(trimmedLine, "=") || strings.HasPrefix(trimmedLine, "remote") {
			continue
		}
		r, size := utf8.DecodeRuneInString(l)
		if size == 0 || (!strings.ContainsRune("*+-#ox.", r) && !unicode.IsSpace(r)) {
			continue
		}
		tally := r
		rest := l[size:]
		if unicode.IsSpace(tally) {
			indented := strings.TrimLeftFunc(l, unicode.IsSpace)
			if len(indented) > 1 && strings.ContainsRune("*+-#", rune(indented[0])) {
				tally = rune(indented[0])
				rest = indented[1:]
			}
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		servers = append(servers, f[0])
		if tally == '*' || tally == 'o' {
			synced = true
			if ms, ok := parseFiniteDecimal(normalizeDecimalComma(f[8])); ok {
				off := -ms / 1000
				if !math.IsNaN(off) && !math.IsInf(off, 0) && math.Abs(off) <= maxAbsOffsetSeconds {
					offset = normalizeZero(off)
				}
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
