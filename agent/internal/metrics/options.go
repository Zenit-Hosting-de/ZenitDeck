// Package metrics collects host metrics from /proc and statfs and buffers
// samples locally while the agent is disconnected from the panel.
package metrics

import (
	"log/slog"
	"path/filepath"
	"regexp"
	"time"
)

// Options configures a Collector. The zero value is not useful; start from
// DefaultOptions and override fields (typically from the agent JSON config).
type Options struct {
	// ProcRoot is the procfs mount point, "/proc" in production. Tests point it
	// at a fixture directory.
	ProcRoot string
	// MountsFile lists the mounted filesystems. Empty means ProcRoot/self/mounts.
	MountsFile string
	// FSTypes is the allowlist of filesystem types reported as disks.
	FSTypes []string
	// NetExclude holds glob patterns (path.Match syntax) of interface names that
	// are not reported (loopback, container veths, overlay devices, ...).
	NetExclude []string
	// DiskDevices holds regular expressions matching the /proc/diskstats names
	// of physical whole disks that count towards disk read/write throughput.
	DiskDevices []string
	// Statfs returns filesystem usage for a mountpoint. Nil means unix.Statfs.
	Statfs func(path string) (FSStat, error)
	// Now returns the current local time used for rates. Nil means time.Now.
	Now func() time.Time
	// Offset, if set, is added to the sample timestamp (the agent sets it to
	// the panel clock offset, because the panel validates sample times
	// against its own clock). Rates are not affected.
	Offset func() time.Duration
	// Logger receives non-fatal collection errors in Run. Nil means slog.Default().
	Logger *slog.Logger
}

// FSStat is the subset of statfs(2) the collector needs.
type FSStat struct {
	TotalBytes  uint64
	FreeBytes   uint64 // free blocks including those reserved for root
	InodesTotal uint64
	InodesFree  uint64
}

// DefaultFSTypes are the filesystem types reported by default.
var DefaultFSTypes = []string{"ext2", "ext3", "ext4", "xfs", "btrfs", "zfs", "vfat", "exfat", "f2fs", "jfs", "reiserfs", "ntfs3", "bcachefs"}

// DefaultNetExclude are the interface patterns excluded by default.
var DefaultNetExclude = []string{"lo", "veth*", "cni*", "flannel*", "cali*", "docker*", "br-*", "virbr*", "vxlan*", "tunl*", "kube-*", "cilium_*", "lxc*", "tap*", "fwbr*", "fwpr*", "fwln*"}

// DefaultDiskDevices match physical whole disks (no partitions, no device-mapper, no loop).
var DefaultDiskDevices = []string{`^(sd|vd|xvd|hd)[a-z]+$`, `^nvme[0-9]+n[0-9]+$`, `^mmcblk[0-9]+$`}

// DefaultOptions returns production defaults.
func DefaultOptions() Options {
	return Options{
		ProcRoot:    "/proc",
		FSTypes:     append([]string(nil), DefaultFSTypes...),
		NetExclude:  append([]string(nil), DefaultNetExclude...),
		DiskDevices: append([]string(nil), DefaultDiskDevices...),
	}
}

func (o Options) mountsFile() string {
	if o.MountsFile != "" {
		return o.MountsFile
	}
	return filepath.Join(o.ProcRoot, "self", "mounts")
}

func compileDiskPatterns(patterns []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}
