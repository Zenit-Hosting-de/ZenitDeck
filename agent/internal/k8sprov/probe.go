package k8sprov

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/timesync"
)

// OSInfo is the operating system of the host.
type OSInfo struct {
	ID      string
	IDLike  []string
	Version string
}

// Probe reads the system facts used by Preflight. HostProbe implements it for
// the running host; tests use fakes.
type Probe interface {
	OS() (OSInfo, error)
	Kernel() (string, error)
	Arch() string
	// SwapTotal returns the total size of active swap areas.
	SwapTotal() (uint64, error)
	// TimeSync returns the time sync service and whether the clock is synchronized.
	TimeSync(ctx context.Context) (string, bool, error)
	// PortsInUse returns the listening TCP and bound UDP ports.
	PortsInUse() (tcp, udp map[uint32]bool, err error)
	// Cgroup returns the cgroup version (1 or 2) and the available controllers.
	Cgroup() (int, []string, error)
	CPUCount() int
	MemoryTotal() (uint64, error)
	// DiskFree returns the free bytes of the file system holding p (or its
	// nearest existing parent).
	DiskFree(p string) (uint64, error)
}

// HostProbe reads facts below Root ("/" in production).
type HostProbe struct {
	Sys *pkgmgr.System
	// TimeSync reports the time sync status; nil uses timesync with defaults.
	TimeSyncFn func(ctx context.Context) (string, bool, error)
}

// NewHostProbe returns a probe for sys (nil = host).
func NewHostProbe(sys *pkgmgr.System) *HostProbe {
	if sys == nil {
		sys = pkgmgr.HostSystem()
	}
	return &HostProbe{Sys: sys}
}

func (p *HostProbe) path(s string) string { return filepath.Join(p.Sys.Root, s) }

// OS implements Probe.
func (p *HostProbe) OS() (OSInfo, error) {
	data, err := os.ReadFile(p.path("/etc/os-release"))
	if err != nil {
		data, err = os.ReadFile(p.path("/usr/lib/os-release"))
		if err != nil {
			return OSInfo{}, err
		}
	}
	return ParseOSRelease(data), nil
}

// ParseOSRelease parses os-release content.
func ParseOSRelease(data []byte) OSInfo {
	var o OSInfo
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			o.ID = truncate(v, 64)
		case "ID_LIKE":
			for _, f := range strings.Fields(v) {
				o.IDLike = append(o.IDLike, truncate(f, 64))
			}
		case "VERSION_ID":
			o.Version = truncate(v, 64)
		}
	}
	return o
}

// Kernel implements Probe.
func (p *HostProbe) Kernel() (string, error) {
	data, err := os.ReadFile(p.path("/proc/sys/kernel/osrelease"))
	return truncate(strings.TrimSpace(string(data)), 128), err
}

// Arch implements Probe (the agent binary matches the host architecture).
func (p *HostProbe) Arch() string { return runtime.GOARCH }

// SwapTotal implements Probe.
func (p *HostProbe) SwapTotal() (uint64, error) {
	data, err := os.ReadFile(p.path("/proc/swaps"))
	if err != nil {
		return 0, err
	}
	return ParseSwaps(data), nil
}

// ParseSwaps sums the sizes (KiB) in /proc/swaps.
func ParseSwaps(data []byte) uint64 {
	var total uint64
	for i, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 3 {
			continue
		}
		if kb, err := strconv.ParseUint(f[2], 10, 64); err == nil {
			total += kb * 1024
		}
	}
	return total
}

// TimeSync implements Probe.
func (p *HostProbe) TimeSync(ctx context.Context) (string, bool, error) {
	if p.TimeSyncFn != nil {
		return p.TimeSyncFn(ctx)
	}
	ts, err := timesync.New(p.Sys, timesync.DefaultConfig())
	if err != nil {
		return "", false, err
	}
	st, err := ts.Status(ctx)
	if err != nil {
		return "", false, err
	}
	return st.Service, st.Synchronized, nil
}

// PortsInUse implements Probe.
func (p *HostProbe) PortsInUse() (map[uint32]bool, map[uint32]bool, error) {
	tcp, udp := map[uint32]bool{}, map[uint32]bool{}
	read := 0
	for _, f := range []struct {
		file   string
		m      map[uint32]bool
		listen bool
	}{
		{"/proc/net/tcp", tcp, true}, {"/proc/net/tcp6", tcp, true},
		{"/proc/net/udp", udp, false}, {"/proc/net/udp6", udp, false},
	} {
		data, err := os.ReadFile(p.path(f.file))
		if err != nil {
			continue
		}
		read++
		for port := range ParseProcNet(data, f.listen) {
			f.m[port] = true
		}
	}
	if read == 0 {
		return nil, nil, errors.New("cannot read /proc/net")
	}
	return tcp, udp, nil
}

// ParseProcNet returns the local ports of /proc/net/{tcp,udp}[6]. With
// listenOnly only sockets in state LISTEN (0A) are returned.
func ParseProcNet(data []byte, listenOnly bool) map[uint32]bool {
	out := map[uint32]bool{}
	for i, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 4 {
			continue
		}
		_, portHex, ok := strings.Cut(f[1], ":")
		if !ok {
			continue
		}
		if listenOnly && f[3] != "0A" {
			continue
		}
		if port, err := strconv.ParseUint(portHex, 16, 16); err == nil && port != 0 {
			out[uint32(port)] = true
		}
	}
	return out
}

// Cgroup implements Probe.
func (p *HostProbe) Cgroup() (int, []string, error) {
	if data, err := os.ReadFile(p.path("/sys/fs/cgroup/cgroup.controllers")); err == nil {
		return 2, strings.Fields(string(data)), nil
	}
	data, err := os.ReadFile(p.path("/proc/cgroups"))
	if err != nil {
		return 0, nil, err
	}
	var ctl []string
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) >= 4 && !strings.HasPrefix(f[0], "#") && f[3] == "1" {
			ctl = append(ctl, f[0])
		}
	}
	return 1, ctl, nil
}

// CPUCount implements Probe.
func (p *HostProbe) CPUCount() int { return runtime.NumCPU() }

// MemoryTotal implements Probe.
func (p *HostProbe) MemoryTotal() (uint64, error) {
	data, err := os.ReadFile(p.path("/proc/meminfo"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.ParseUint(f[1], 10, 64)
			return kb * 1024, err
		}
	}
	return 0, errors.New("MemTotal not found")
}

// DiskFree implements Probe.
func (p *HostProbe) DiskFree(dir string) (uint64, error) {
	d := p.path(dir)
	for {
		if _, err := os.Stat(d); err == nil {
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	var st unix.Statfs_t
	if err := unix.Statfs(d, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
