// Package inventory collects static system information (OS, kernel, CPU,
// memory, network interfaces, boot time, virtualization) for the panel.
//
// All parsing is done by pure functions operating on file contents so they can
// be tested with fixture strings; Collector only reads the files.
package inventory

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	maxMachineIDFileBytes = 4 << 10
	maxOSReleaseFileBytes = 64 << 10
	maxCPUInfoFileBytes   = 8 << 20
	maxMemInfoFileBytes   = 1 << 20
	maxProcStatFileBytes  = 4 << 20

	maxFieldLen        = 512
	maxOSReleaseKeyLen = 128
	maxOSReleaseKeys   = 256
	// maxBootTimeSecs is 9999-12-31T23:59:59Z, the upper bound of protobuf Timestamp.
	maxBootTimeSecs = 253402300799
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

func (c Collector) readFile(rootFS *os.Root, path string, maxBytes int64, noFollow bool) string {
	var (
		f   *os.File
		err error
	)
	rel := strings.TrimPrefix(filepath.Clean("/"+path), "/")
	if noFollow {
		rootPath := c.Root
		if rootPath == "" {
			rootPath = "/"
		}
		f, err = openNoFollowInDir(rootPath, rel, unix.O_RDONLY)
	} else if c.Root != "" {
		if rootFS == nil {
			return ""
		}
		f, err = rootFS.OpenFile(rel, os.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	} else {
		f, err = os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0) // #nosec G304 -- fixed system paths (/etc, /usr/lib, /proc)
	}
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	if fi.Size() > maxBytes {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(b)) > maxBytes {
		return ""
	}
	return string(b)
}

// openNoFollowInDir opens rel relative to rootPath without following symlinks
// in any intermediate or final component.
func openNoFollowInDir(rootPath, rel string, flags int) (*os.File, error) {
	dirFD, err := unix.Open(rootPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			_ = unix.Close(dirFD)
			return nil, errors.New("path traversal rejected")
		}
		if i == len(parts)-1 {
			fd, err := unix.Openat(dirFD, part, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			_ = unix.Close(dirFD)
			if err != nil {
				return nil, err
			}
			return os.NewFile(uintptr(fd), rel), nil
		}
		nextFD, err := unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(dirFD)
		if err != nil {
			return nil, err
		}
		dirFD = nextFD
	}
	_ = unix.Close(dirFD)
	return nil, errors.New("empty path")
}

// Collect gathers the inventory. Individual sources that fail are left empty;
// the inventory is best effort and never fails as a whole.
func (c Collector) Collect(ctx context.Context) *agentv1.Inventory {
	inv := &agentv1.Inventory{}

	var rootFS *os.Root
	if c.Root != "" {
		if r, err := os.OpenRoot(c.Root); err == nil {
			rootFS = r
			defer rootFS.Close()
		}
	}

	if h, err := os.Hostname(); err == nil {
		inv.Hostname = cleanString(h, maxFieldLen)
	}
	inv.MachineId = ParseMachineID(c.readFile(rootFS, "/etc/machine-id", maxMachineIDFileBytes, true))

	// /etc/os-release is commonly a symlink to ../usr/lib/os-release (or
	// /usr/lib/os-release on real root); os.OpenRoot confines symlink targets
	// inside c.Root when a fixture root is set.
	osr := ParseOSRelease(c.readFile(rootFS, "/etc/os-release", maxOSReleaseFileBytes, false))
	if len(osr) == 0 {
		osr = ParseOSRelease(c.readFile(rootFS, "/usr/lib/os-release", maxOSReleaseFileBytes, true))
	}
	inv.OsId = osr["ID"]
	inv.OsName = firstNonEmpty(osr["PRETTY_NAME"], osr["NAME"])
	inv.OsVersion = firstNonEmpty(osr["VERSION_ID"], osr["VERSION"], osr["BUILD_ID"])

	uname := c.Uname
	if uname == nil {
		uname = systemUname
	}
	if rel, machine, err := uname(); err == nil {
		inv.Kernel = cleanString(rel, maxFieldLen)
		inv.Arch = cleanString(machine, maxFieldLen)
	}
	if inv.Arch == "" {
		inv.Arch = runtime.GOARCH
	}

	count, model := ParseCPUInfo(c.readFile(rootFS, "/proc/cpuinfo", maxCPUInfoFileBytes, true))
	if count == 0 {
		count = runtime.NumCPU()
	}
	if count < 0 {
		count = 0
	} else if uint64(count) > math.MaxUint32 {
		count = math.MaxUint32
	}
	inv.CpuCount = uint32(count) // #nosec G115 -- clamped to [0, math.MaxUint32] above
	inv.CpuModel = model

	inv.MemoryTotalBytes = ParseMemTotal(c.readFile(rootFS, "/proc/meminfo", maxMemInfoFileBytes, true))

	if bt, err := ParseBootTime(c.readFile(rootFS, "/proc/stat", maxProcStatFileBytes, true)); err == nil {
		ts := timestamppb.New(bt)
		if ts.CheckValid() == nil {
			inv.BootTime = ts
		}
	}

	ifaces := c.Interfaces
	if ifaces == nil {
		ifaces = SystemInterfaces
	}
	if list, err := ifaces(); err == nil {
		inv.Interfaces = list
	}
	Limit(inv, c.Limits)
	for _, ni := range inv.Interfaces {
		ni.Name = cleanString(ni.Name, maxFieldLen)
		ni.Mac = cleanString(ni.Mac, maxFieldLen)
		for i, addr := range ni.Addresses {
			ni.Addresses[i] = cleanString(addr, maxFieldLen)
		}
	}

	detect := c.DetectVirt
	if detect == nil {
		detect = systemdDetectVirt
	}
	inv.Virtualization = cleanString(detect(ctx), maxFieldLen)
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
	rest := out
	for len(rest) > 0 {
		line, next := nextLine(rest)
		rest = next
		line = strings.TrimSpace(cleanLine(line))
		if line != "" {
			return cleanString(line, maxFieldLen)
		}
	}
	return ""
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
		ni := &agentv1.NetworkInterface{
			Name:     cleanString(i.Name, maxFieldLen),
			Mac:      cleanString(i.HardwareAddr.String(), maxFieldLen),
			Physical: isPhysical(sysClassNet, i.Name),
		}
		addrs, err := i.Addrs()
		if err == nil {
			for _, a := range addrs {
				if a != nil {
					ni.Addresses = append(ni.Addresses, cleanString(a.String(), maxFieldLen))
				}
			}
		}
		out = append(out, ni)
	}
	return out, nil
}

// isPhysical reports whether the interface has a backing device in sysfs.
func isPhysical(root, name string) bool {
	if name == "" || strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." {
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
	rest := content
	for len(rest) > 0 {
		line, next := nextLine(rest)
		rest = next
		line = strings.TrimSpace(cleanLine(line))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "" || len(k) > maxOSReleaseKeyLen {
			continue
		}
		if _, exists := m[k]; !exists && len(m) >= maxOSReleaseKeys {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 {
			switch {
			case v[0] == '"' && v[len(v)-1] == '"':
				v = unescape(v[1:len(v)-1], maxFieldLen)
			case v[0] == '\'' && v[len(v)-1] == '\'':
				v = v[1 : len(v)-1]
			}
		}
		m[k] = cleanString(v, maxFieldLen)
	}
	return m
}

func unescape(s string, maxBytes int) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	limit := maxBytes + utf8.UTFMax
	var b strings.Builder
	b.Grow(min(len(s), limit))
	for i := 0; i < len(s) && b.Len() < limit; i++ {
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
	rest := content
	for len(rest) > 0 {
		line, next := nextLine(rest)
		rest = next
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "processor":
			// On x86/arm64 each logical CPU has a numeric "processor" line;
			// 32-bit ARM also uses "Processor" (capital P) for the model.
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && count < math.MaxInt32 {
				count++
			}
		case "model name":
			if model == "" {
				model = cleanString(v, maxFieldLen)
			}
		case "Hardware", "Processor", "cpu model", "cpu", "machine":
			if _, ok := fallback[k]; !ok {
				if cleaned := cleanString(v, maxFieldLen); cleaned != "" {
					fallback[k] = cleaned
				}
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
	rest := content
	for len(rest) > 0 {
		line, next := nextLine(rest)
		rest = next
		if strings.IndexByte(line, 0) >= 0 {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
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
			if n > math.MaxUint64/1024 {
				return 0
			}
			n *= 1024
		}
		return n
	}
	return 0
}

// ParseBootTime returns the boot time from the "btime" line of /proc/stat.
func ParseBootTime(content string) (time.Time, error) {
	rest := content
	for len(rest) > 0 {
		line, next := nextLine(rest)
		rest = next
		if strings.IndexByte(line, 0) >= 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "btime" {
			secs, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			if secs < 0 || secs > maxBootTimeSecs {
				return time.Time{}, errors.New("btime out of range")
			}
			return time.Unix(secs, 0).UTC(), nil
		}
	}
	return time.Time{}, errors.New("btime not found")
}

// ParseMachineID validates and normalizes /etc/machine-id (32 lowercase hex digits).
func ParseMachineID(content string) string {
	id := strings.TrimSpace(content)
	if len(id) != 32 {
		return ""
	}
	var out [32]byte
	for i := range 32 {
		c := id[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
			out[i] = c
		case c >= 'A' && c <= 'F':
			out[i] = c + ('a' - 'A')
		default:
			return ""
		}
	}
	return string(out[:])
}

func nextLine(s string) (line, rest string) {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx], s[idx+1:]
	}
	return s, ""
}

func cleanLine(s string) string {
	if strings.IndexByte(s, 0) < 0 && utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
}

func cleanString(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes && strings.IndexByte(s, 0) < 0 && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	for i := 0; i < len(s) && b.Len() < maxBytes; {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == 0 || (r == utf8.RuneError && size == 1) {
			continue
		}
		if b.Len()+size > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
