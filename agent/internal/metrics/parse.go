package metrics

import (
	"bufio"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// CPUTimes are the aggregate jiffy counters of the "cpu" line in /proc/stat.
type CPUTimes struct {
	User, Nice, System, Idle, IOWait, IRQ, SoftIRQ, Steal uint64
}

// Total returns the sum of all accounted time. Guest time is already part of
// user/nice and therefore not added again.
func (t CPUTimes) Total() uint64 {
	return t.User + t.Nice + t.System + t.Idle + t.IOWait + t.IRQ + t.SoftIRQ + t.Steal
}

// ParseProcStat parses the aggregate "cpu" line of /proc/stat.
func ParseProcStat(content string) (CPUTimes, error) {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || f[0] != "cpu" {
			continue
		}
		if len(f) < 5 {
			return CPUTimes{}, fmt.Errorf("proc stat: short cpu line %q", sc.Text())
		}
		vals := make([]uint64, 8)
		for i := 0; i < 8 && i+1 < len(f); i++ {
			v, err := strconv.ParseUint(f[i+1], 10, 64)
			if err != nil {
				return CPUTimes{}, fmt.Errorf("proc stat: field %d: %w", i+1, err)
			}
			vals[i] = v
		}
		return CPUTimes{User: vals[0], Nice: vals[1], System: vals[2], Idle: vals[3], IOWait: vals[4], IRQ: vals[5], SoftIRQ: vals[6], Steal: vals[7]}, nil
	}
	return CPUTimes{}, fmt.Errorf("proc stat: no aggregate cpu line")
}

// LoadAvg holds the 1/5/15 minute load averages.
type LoadAvg struct{ Load1, Load5, Load15 float64 }

// ParseLoadAvg parses /proc/loadavg.
func ParseLoadAvg(content string) (LoadAvg, error) {
	f := strings.Fields(content)
	if len(f) < 3 {
		return LoadAvg{}, fmt.Errorf("loadavg: expected at least 3 fields, got %d", len(f))
	}
	var out [3]float64
	for i := range out {
		v, err := strconv.ParseFloat(f[i], 64)
		if err != nil {
			return LoadAvg{}, fmt.Errorf("loadavg: field %d: %w", i, err)
		}
		out[i] = v
	}
	return LoadAvg{out[0], out[1], out[2]}, nil
}

// MemInfo holds memory figures in bytes.
type MemInfo struct {
	Total, Used, Available, SwapTotal, SwapUsed uint64
}

// ParseMemInfo parses /proc/meminfo. Used is Total-Available; on kernels
// without MemAvailable, Available is estimated as Free+Buffers+Cached+SReclaimable.
func ParseMemInfo(content string) (MemInfo, error) {
	kv := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		key, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		v, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && strings.EqualFold(f[1], "kB") {
			v *= 1024
		}
		kv[strings.TrimSpace(key)] = v
	}
	total, ok := kv["MemTotal"]
	if !ok {
		return MemInfo{}, fmt.Errorf("meminfo: MemTotal missing")
	}
	avail, ok := kv["MemAvailable"]
	if !ok {
		avail = kv["MemFree"] + kv["Buffers"] + kv["Cached"] + kv["SReclaimable"]
	}
	avail = min(avail, total)
	swapTotal := kv["SwapTotal"]
	swapFree := min(kv["SwapFree"], swapTotal)
	return MemInfo{
		Total:     total,
		Available: avail,
		Used:      total - avail,
		SwapTotal: swapTotal,
		SwapUsed:  swapTotal - swapFree,
	}, nil
}

// ParseUptime parses /proc/uptime and returns whole seconds since boot.
func ParseUptime(content string) (uint64, error) {
	f := strings.Fields(content)
	if len(f) == 0 {
		return 0, fmt.Errorf("uptime: empty")
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("uptime: invalid value %q", f[0])
	}
	return uint64(v), nil
}

// NetDev are the cumulative counters of one interface from /proc/net/dev.
type NetDev struct {
	RxBytes, RxErrors, TxBytes, TxErrors uint64
}

// ParseNetDev parses /proc/net/dev into a map keyed by interface name.
func ParseNetDev(content string) (map[string]NetDev, error) {
	out := map[string]NetDev{}
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue // header lines
		}
		name = strings.TrimSpace(name)
		f := strings.Fields(rest)
		if name == "" || len(f) < 16 {
			continue
		}
		var v [16]uint64
		valid := true
		for i := range v {
			n, err := strconv.ParseUint(f[i], 10, 64)
			if err != nil {
				valid = false
				break
			}
			v[i] = n
		}
		if !valid {
			continue
		}
		// Receive: bytes packets errs drop fifo frame compressed multicast
		// Transmit: bytes packets errs drop fifo colls carrier compressed
		out[name] = NetDev{RxBytes: v[0], RxErrors: v[2], TxBytes: v[8], TxErrors: v[10]}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("net/dev: no interfaces")
	}
	return out, nil
}

// DiskStat are the cumulative sector counters of one block device.
type DiskStat struct {
	SectorsRead, SectorsWritten uint64
}

// SectorSize is the fixed unit of /proc/diskstats sector counters.
const SectorSize = 512

// ParseDiskStats parses /proc/diskstats into a map keyed by device name.
func ParseDiskStats(content string) (map[string]DiskStat, error) {
	out := map[string]DiskStat{}
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 {
			continue
		}
		r, err1 := strconv.ParseUint(f[5], 10, 64)
		w, err2 := strconv.ParseUint(f[9], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out[f[2]] = DiskStat{SectorsRead: r, SectorsWritten: w}
	}
	return out, nil
}

// Mount is one entry of /proc/self/mounts.
type Mount struct {
	Device, Mountpoint, FSType string
}

// ParseMounts parses a mounts file (fstab format, octal escapes decoded).
// Long lines (e.g. Kubernetes overlayfs mounts) are handled without any fixed
// scanner buffer limit.
func ParseMounts(content string) []Mount {
	var out []Mount
	for rest := content; rest != ""; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		out = append(out, Mount{Device: unescapeMount(f[0]), Mountpoint: unescapeMount(f[1]), FSType: strings.Clone(f[2])})
	}
	return out
}

// unescapeMount decodes the \NNN octal escapes the kernel uses for
// whitespace and backslashes in mount entries.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return strings.Clone(s)
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
