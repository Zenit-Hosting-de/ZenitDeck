// Package inventory collects static system information (OS, kernel, CPU,
// memory, network interfaces, boot time, virtualization) for the panel.
//
// All parsing is done by pure functions operating on file contents so they can
// be tested with fixture strings; Collector only reads the files.
package inventory

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Collector gathers the inventory. The zero value reads from the real system.
type Collector struct {
	// Root is prepended to all file paths (e.g. a fixture directory in tests).
	Root string
	// DetectVirt runs virtualization detection; nil uses systemd-detect-virt.
	DetectVirt func(ctx context.Context) string
	// Interfaces lists network interfaces; nil uses net.Interfaces.
	Interfaces func() ([]*agentv1.NetworkInterface, error)
	// Uname returns kernel release and machine; nil uses uname(2).
	Uname func() (release, machine string, err error)
	// Limits bounds the reported interfaces and addresses; zero fields use
	// the defaults (config inventory section).
	Limits Limits
}

func (c Collector) read(path string) string {
	b, err := os.ReadFile(filepath.Join(c.Root, path))
	if err != nil {
		return ""
	}
	return string(b)
}

// Collect gathers the inventory. Individual sources that fail are left empty;
// the inventory is best effort and never fails as a whole.
func (c Collector) Collect(ctx context.Context) *agentv1.Inventory {
	inv := &agentv1.Inventory{}

	if h, err := os.Hostname(); err == nil {
		inv.Hostname = h
	}
	inv.MachineId = ParseMachineID(c.read("/etc/machine-id"))

	osr := ParseOSRelease(c.read("/etc/os-release"))
	if len(osr) == 0 {
		osr = ParseOSRelease(c.read("/usr/lib/os-release"))
	}
	inv.OsId = osr["ID"]
	inv.OsName = firstNonEmpty(osr["PRETTY_NAME"], osr["NAME"])
	inv.OsVersion = firstNonEmpty(osr["VERSION_ID"], osr["VERSION"], osr["BUILD_ID"])

	uname := c.Uname
	if uname == nil {
		uname = systemUname
	}
	if rel, machine, err := uname(); err == nil {
		inv.Kernel = rel
		inv.Arch = machine
	}
	if inv.Arch == "" {
		inv.Arch = runtime.GOARCH
	}

	count, model := ParseCPUInfo(c.read("/proc/cpuinfo"))
	if count == 0 {
		count = runtime.NumCPU()
	}
	inv.CpuCount = uint32(count)
	inv.CpuModel = model

	inv.MemoryTotalBytes = ParseMemTotal(c.read("/proc/meminfo"))

	if bt, err := ParseBootTime(c.read("/proc/stat")); err == nil {
		inv.BootTime = timestamppb.New(bt)
	}

	ifaces := c.Interfaces
	if ifaces == nil {
		ifaces = SystemInterfaces
	}
	if list, err := ifaces(); err == nil {
		inv.Interfaces = list
	}
	Limit(inv, c.Limits)

	detect := c.DetectVirt
	if detect == nil {
		detect = systemdDetectVirt
	}
	inv.Virtualization = detect(ctx)
	return inv
}

func systemUname() (string, string, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", "", err
	}
	return unix.ByteSliceToString(u.Release[:]), unix.ByteSliceToString(u.Machine[:]), nil
}

// systemdDetectVirt runs systemd-detect-virt if it is installed. It prints
// "none" and exits non-zero on bare metal, which is reported as "none".
func systemdDetectVirt(ctx context.Context) string {
	path, err := exec.LookPath("systemd-detect-virt")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, path).Output() // #nosec G204 -- fixed binary resolved via PATH, no arguments
	return ParseDetectVirt(string(out))
}

// ParseDetectVirt normalizes the output of systemd-detect-virt.
func ParseDetectVirt(out string) string {
	return strings.TrimSpace(strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
}

// sysClassNet is where the kernel lists network interfaces; an interface with
// a "device" link is backed by hardware.
const sysClassNet = "/sys/class/net"

// SystemInterfaces lists the network interfaces of the host (loopback
// excluded). The list is not bounded here; Collect applies Limits.
func SystemInterfaces() ([]*agentv1.NetworkInterface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []*agentv1.NetworkInterface
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 {
			continue
		}
		ni := &agentv1.NetworkInterface{Name: i.Name, Mac: i.HardwareAddr.String(), Physical: isPhysical(sysClassNet, i.Name)}
		addrs, err := i.Addrs()
		if err == nil {
			for _, a := range addrs {
				ni.Addresses = append(ni.Addresses, a.String())
			}
		}
		out = append(out, ni)
	}
	return out, nil
}

// isPhysical reports whether the interface has a backing device in sysfs.
func isPhysical(root, name string) bool {
	if name == "" || strings.ContainsAny(name, "/") || name == "." || name == ".." {
		return false
	}
	_, err := os.Stat(filepath.Join(root, name, "device"))
	return err == nil
}

// ParseOSRelease parses os-release(5) content into a key/value map. Values may
// be quoted with single or double quotes; backslash escapes in double quoted
// values are resolved.
func ParseOSRelease(content string) map[string]string {
	m := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 {
			switch {
			case v[0] == '"' && v[len(v)-1] == '"':
				v = unescape(v[1 : len(v)-1])
			case v[0] == '\'' && v[len(v)-1] == '\'':
				v = v[1 : len(v)-1]
			}
		}
		m[k] = v
	}
	return m
}

func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ParseCPUInfo returns the number of logical processors and the CPU model from
// /proc/cpuinfo. It understands the x86 ("model name"), arm/arm64 ("Hardware",
// "Processor", "CPU part" only kernels), s390x/ppc ("cpu"/"machine") formats.
func ParseCPUInfo(content string) (count int, model string) {
	fallback := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "processor":
			// On x86/arm64 each logical CPU has a numeric "processor" line;
			// 32-bit ARM also uses "Processor" (capital P) for the model.
			if _, err := strconv.Atoi(v); err == nil {
				count++
			}
		case "model name":
			if model == "" {
				model = v
			}
		case "Hardware", "Processor", "cpu model", "cpu", "machine":
			if _, ok := fallback[k]; !ok {
				fallback[k] = v
			}
		}
	}
	if model == "" {
		model = firstNonEmpty(fallback["Hardware"], fallback["Processor"], fallback["cpu model"], fallback["cpu"], fallback["machine"])
	}
	return count, model
}

// ParseMemTotal returns MemTotal from /proc/meminfo in bytes (0 if absent).
func ParseMemTotal(content string) uint64 {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok || strings.TrimSpace(k) != "MemTotal" {
			continue
		}
		fields := strings.Fields(v)
		if len(fields) == 0 {
			return 0
		}
		n, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0
		}
		if len(fields) > 1 && strings.EqualFold(fields[1], "kB") {
			n *= 1024
		}
		return n
	}
	return 0
}

// ParseBootTime returns the boot time from the "btime" line of /proc/stat.
func ParseBootTime(content string) (time.Time, error) {
	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[0] == "btime" {
			secs, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(secs, 0).UTC(), nil
		}
	}
	return time.Time{}, errors.New("btime not found")
}

// ParseMachineID validates and normalizes /etc/machine-id (32 lowercase hex digits).
func ParseMachineID(content string) string {
	id := strings.ToLower(strings.TrimSpace(content))
	if len(id) != 32 {
		return ""
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}
	return id
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
