package pkgmgr

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Reboot limits (seconds), see PackageAction.Reboot.
const (
	MinRebootDelay   = 5
	MaxRebootDelay   = 3600
	MaxRebootMessage = 200
	// RebootUnit is the transient systemd unit used by RebootSystemdRun.
	RebootUnit = "zenitdeck-reboot"
)

// ErrRebootScheduled is returned when a reboot is already pending.
var ErrRebootScheduled = errors.New("a reboot is already scheduled")

// ValidateReboot checks delay and message of a reboot request.
func ValidateReboot(delaySeconds uint32, message string) error {
	if delaySeconds < MinRebootDelay || delaySeconds > MaxRebootDelay {
		return fmt.Errorf("delay_seconds must be between %d and %d", MinRebootDelay, MaxRebootDelay)
	}
	if len(message) > MaxRebootMessage || !utf8.ValidString(message) {
		return fmt.Errorf("message must be valid UTF-8 of at most %d bytes", MaxRebootMessage)
	}
	for _, r := range message {
		if !unicode.IsPrint(r) {
			return errors.New("message must not contain control characters")
		}
	}
	return nil
}

// KernelStatus compares the running kernel with the installed kernels (the
// generic reboot check used by all backends):
//
//   - the running kernel's module directory no longer exists (Arch Linux
//     removes it on upgrade), or
//   - a newer kernel of the same flavor is installed (directories in
//     /usr/lib/modules and /lib/modules containing modules.dep or vmlinuz,
//     and /boot/vmlinuz-*).
//
// The flavor is the last '-' separated part of the release if it starts with
// a letter ("amd64", "lts"), so a linux-lts kernel is not compared with the
// mainline one. Without any installed kernel (containers) nothing is reported.
func (s *System) KernelStatus() *RebootInfo {
	ri := &RebootInfo{}
	raw, err := s.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ri
	}
	running := strings.TrimSpace(string(raw))
	ri.RunningKernel = running
	installed := s.installedKernels()
	if len(installed) == 0 {
		return ri
	}
	found := false
	newest := ""
	for _, k := range installed {
		if k == running {
			found = true
		}
		if kernelFlavor(k) != kernelFlavor(running) {
			continue
		}
		if newest == "" || CompareVersions(k, newest) > 0 {
			newest = k
		}
	}
	ri.InstalledKernel = newest
	if !found {
		ri.Required = true
		ri.Reasons = append(ri.Reasons, fmt.Sprintf("running kernel %s is no longer installed", running))
	} else if newest != "" && CompareVersions(newest, running) > 0 {
		ri.Required = true
		ri.Reasons = append(ri.Reasons, fmt.Sprintf("kernel %s installed, %s running", newest, running))
	}
	return ri
}

func (s *System) installedKernels() []string {
	set := map[string]bool{}
	for _, dir := range []string{"/usr/lib/modules", "/lib/modules"} {
		ents, err := s.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			p := dir + "/" + e.Name()
			if s.Exists(p+"/modules.dep") || s.Exists(p+"/vmlinuz") {
				set[e.Name()] = true
			}
		}
	}
	if ents, err := s.ReadDir("/boot"); err == nil {
		for _, e := range ents {
			// Only versioned images (Arch's "vmlinuz-linux" carries no version).
			if v, ok := strings.CutPrefix(e.Name(), "vmlinuz-"); ok && !e.IsDir() && v != "" && v[0] >= '0' && v[0] <= '9' && !strings.Contains(v, "rescue") {
				set[v] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func kernelFlavor(release string) string {
	i := strings.LastIndexByte(release, '-')
	if i < 0 || i == len(release)-1 {
		return ""
	}
	last := release[i+1:]
	if c := last[0]; c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
		return last
	}
	return ""
}

// mergeReboot combines a backend specific check with the kernel check.
func mergeReboot(a *RebootInfo, k *RebootInfo) *RebootInfo {
	a.Required = a.Required || k.Required
	a.Reasons = append(a.Reasons, k.Reasons...)
	a.RunningKernel = k.RunningKernel
	a.InstalledKernel = k.InstalledKernel
	return a
}

// Rebooter schedules reboots. The reboot is always triggered after the
// handler returned, so the action result reaches the panel first (the delay
// is at least MinRebootDelay seconds).
//
// Methods:
//   - systemd-run (preferred): a transient timer unit RebootUnit runs
//     "systemctl reboot" after the delay. It is owned by systemd, so it fires
//     even if the agent restarts or crashes meanwhile, and it can be
//     cancelled by an administrator with "systemctl stop zenitdeck-reboot.timer".
//     A second request while the unit exists fails (ErrRebootScheduled).
//   - timer: an in-process timer runs "systemctl reboot"; lost if the agent
//     restarts before it fires. Used where systemd-run is unavailable.
//
// "shutdown -r +N" was not chosen because it only has minute granularity.
type Rebooter struct {
	Sys    *System
	Method string
	Guard  *Guard
	// AfterFunc is time.AfterFunc (replaceable in tests).
	AfterFunc func(d time.Duration, f func()) *time.Timer

	mu    sync.Mutex
	timer *time.Timer
}

// Schedule schedules a reboot after delay and returns the reboot time.
func (r *Rebooter) Schedule(ctx context.Context, delay time.Duration, message string) (time.Time, error) {
	if r.Guard != nil {
		if err := r.Guard.TryAcquire("reboot"); err != nil {
			return time.Time{}, err
		}
		defer r.Guard.Release()
		if r.Guard.RebootPending(r.Sys.now()) {
			return time.Time{}, ErrRebootScheduled
		}
	}
	method := r.Method
	if method == "" || method == RebootAuto {
		method = RebootTimer
		if r.Sys.Has("systemd-run") {
			method = RebootSystemdRun
		}
	}
	systemctl, ok := r.Sys.LookPath("systemctl")
	if !ok {
		return time.Time{}, &MissingProgramError{Name: "systemctl"}
	}
	rebootArgs := []string{"reboot"}
	if message != "" {
		rebootArgs = append(rebootArgs, "--message="+message)
	}
	at := r.Sys.now().Add(delay)
	switch method {
	case RebootSystemdRun:
		// A transient timer executes systemctl later, so omit --message up
		// front when systemctl --version reports systemd < 250 (where
		// "systemctl reboot --message" fails as an unknown option).
		if len(rebootArgs) > 1 {
			if ver, err := r.Sys.run(ctx, "systemctl", []string{"--version"}, nil, nil); err == nil && ver.ExitCode == 0 {
				if major, ok := parseSystemdMajor(ver.Stdout); ok && major < minSystemctlMessageVersion {
					rebootArgs = []string{"reboot"}
				}
			}
		}
		buildArgs := func(rargs []string) []string {
			args := []string{
				"--unit=" + RebootUnit, "--description=ZenitDeck scheduled reboot", "--collect",
				fmt.Sprintf("--on-active=%ds", int(delay/time.Second)), "--", systemctl,
			}
			return append(args, rargs...)
		}
		res, err := r.Sys.run(ctx, "systemd-run", buildArgs(rebootArgs), nil, nil)
		if err == nil && len(rebootArgs) > 1 && res.ExitCode != 0 && isUnknownMessageOption(res.Stderr) {
			res, err = r.Sys.run(ctx, "systemd-run", buildArgs([]string{"reboot"}), nil, nil)
		}
		if err != nil {
			return time.Time{}, err
		}
		if res.ExitCode != 0 {
			if strings.Contains(res.Stderr, "already exists") || strings.Contains(res.Stderr, "already loaded") {
				if r.Guard != nil && !r.Guard.RebootPending(r.Sys.now()) {
					r.Guard.SetRebootAt(r.Sys.now())
				}
				return time.Time{}, ErrRebootScheduled
			}
			return time.Time{}, fmt.Errorf("systemd-run exited with status %d: %s", res.ExitCode, lastLine(res.Stderr))
		}
	case RebootTimer:
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.timer != nil {
			return time.Time{}, ErrRebootScheduled
		}
		after := r.AfterFunc
		if after == nil {
			after = time.AfterFunc
		}
		r.timer = after(delay, func() {
			res, err := r.Sys.Runner.Run(context.Background(), Command{Path: systemctl, Args: rebootArgs})
			if err == nil && len(rebootArgs) > 1 && res.ExitCode != 0 && isUnknownMessageOption(res.Stderr) {
				_, _ = r.Sys.Runner.Run(context.Background(), Command{Path: systemctl, Args: []string{"reboot"}})
			}
			r.mu.Lock()
			r.timer = nil
			r.mu.Unlock()
		})
	default:
		return time.Time{}, fmt.Errorf("unknown reboot method %q", method)
	}
	if r.Guard != nil {
		r.Guard.SetRebootAt(at)
	}
	return at, nil
}

const minSystemctlMessageVersion = 250

func parseSystemdMajor(out string) (int, bool) {
	ls := lines(out)
	if len(ls) == 0 {
		return 0, false
	}
	f := strings.Fields(ls[0])
	if len(f) >= 2 && f[0] == "systemd" {
		v, err := strconv.Atoi(f[1])
		if err == nil && v > 0 {
			return v, true
		}
	}
	return 0, false
}

func isUnknownMessageOption(stderr string) bool {
	s := strings.ToLower(stderr)
	if !strings.Contains(s, "--message") {
		return false
	}
	return strings.Contains(s, "unrecognized option") ||
		strings.Contains(s, "unknown option") ||
		strings.Contains(s, "invalid option")
}
