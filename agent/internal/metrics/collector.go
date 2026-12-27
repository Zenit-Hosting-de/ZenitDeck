package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Collector reads host metrics. Rates (CPU, network, disk I/O) need two reads,
// so the first call to Collect only primes the collector and returns no sample.
// A Collector is safe for concurrent use.
type Collector struct {
	opts   Options
	diskRe []*regexp.Regexp
	statfs func(string) (FSStat, error)
	now    func() time.Time
	log    *slog.Logger

	mu      sync.Mutex
	prev    *snapshot
	nextSeq uint64
	prevSeq uint64
}

type snapshot struct {
	time time.Time
	cpu  CPUTimes
	net  map[string]NetDev
	disk map[string]DiskStat
}

// New validates opts and returns a Collector.
func New(opts Options) (*Collector, error) {
	if opts.ProcRoot == "" {
		return nil, errors.New("metrics: ProcRoot must not be empty")
	}
	for _, p := range opts.NetExclude {
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("metrics: net exclude pattern %q: %w", p, err)
		}
	}
	re, err := compileDiskPatterns(opts.DiskDevices)
	if err != nil {
		return nil, fmt.Errorf("metrics: disk device pattern: %w", err)
	}
	c := &Collector{opts: opts, diskRe: re, statfs: opts.Statfs, now: opts.Now, log: opts.Logger}
	if c.statfs == nil {
		c.statfs = systemStatfs
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	return c, nil
}

// ErrNotReady is returned by Collect on the priming read.
var ErrNotReady = errors.New("metrics: collector primed, sample available after next read")

type collectBatch struct {
	cur    *snapshot
	seq    uint64
	sample *agentv1.MetricSample
	mounts []Mount
	errs   []error
}

// Collect reads all sources and returns a sample. The first successful call
// returns ErrNotReady. Failures of individual optional sources (disks,
// network, ...) are returned joined together with a still usable sample;
// a failing /proc/stat returns no sample.
func (c *Collector) Collect() (*agentv1.MetricSample, error) {
	batch, err := c.snapshotCollect()
	if err != nil {
		return nil, err
	}

	// Statfs can block indefinitely on hung filesystems (e.g. stale NFS/FUSE),
	// so never hold c.mu while probing mount targets.
	if len(batch.mounts) > 0 {
		disks, diskErr := c.statMounts(batch.mounts)
		if diskErr != nil {
			batch.errs = append(batch.errs, diskErr)
		}
		batch.sample.Disks = disks
	}

	c.mu.Lock()
	if c.prev == nil || batch.seq > c.prevSeq {
		c.prev = batch.cur
		c.prevSeq = batch.seq
	}
	c.mu.Unlock()

	return batch.sample, errors.Join(batch.errs...)
}

func (c *Collector) snapshotCollect() (collectBatch, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	stat, err := c.readFile("stat")
	if err != nil {
		return collectBatch{}, err
	}
	cpu, err := ParseProcStat(stat)
	if err != nil {
		return collectBatch{}, err
	}

	var errs []error
	cur := &snapshot{time: now, cpu: cpu}
	if s, err := c.readFile("net", "dev"); err != nil {
		errs = append(errs, err)
	} else if nd, err := ParseNetDev(s); err != nil {
		errs = append(errs, err)
	} else {
		cur.net = nd
	}
	if s, err := c.readFile("diskstats"); err != nil {
		errs = append(errs, err)
	} else if ds, err := ParseDiskStats(s); err != nil {
		errs = append(errs, err)
	} else {
		cur.disk = ds
	}

	c.nextSeq++
	seq := c.nextSeq
	prev := c.prev
	if prev == nil {
		c.prev = cur
		c.prevSeq = seq
		return collectBatch{}, ErrNotReady
	}

	stamp := now
	if c.opts.Offset != nil {
		// Sample times follow the panel clock; rates use local deltas.
		stamp = now.Add(c.opts.Offset())
	}
	sample := &agentv1.MetricSample{Time: timestamppb.New(stamp)}
	dt := now.Sub(prev.time).Seconds()

	sample.CpuPercent, sample.CpuIowaitPercent, sample.CpuStealPercent = cpuPercent(prev.cpu, cur.cpu)

	if s, err := c.readFile("loadavg"); err != nil {
		errs = append(errs, err)
	} else if la, err := ParseLoadAvg(s); err != nil {
		errs = append(errs, err)
	} else {
		sample.Load1, sample.Load5, sample.Load15 = la.Load1, la.Load5, la.Load15
	}

	if s, err := c.readFile("meminfo"); err != nil {
		errs = append(errs, err)
	} else if mi, err := ParseMemInfo(s); err != nil {
		errs = append(errs, err)
	} else {
		sample.MemTotalBytes, sample.MemUsedBytes, sample.MemAvailableBytes = mi.Total, mi.Used, mi.Available
		sample.SwapTotalBytes, sample.SwapUsedBytes = mi.SwapTotal, mi.SwapUsed
	}

	if s, err := c.readFile("uptime"); err != nil {
		errs = append(errs, err)
	} else if up, err := ParseUptime(s); err != nil {
		errs = append(errs, err)
	} else {
		sample.UptimeSeconds = up
	}

	sample.Net = c.netRates(prev.net, cur.net, dt)
	sample.DiskReadBytesPerSec, sample.DiskWriteBytesPerSec = c.diskRates(prev.disk, cur.disk, dt)

	mounts, err := c.mountTargets()
	if err != nil {
		errs = append(errs, err)
	}

	if n, err := c.processCount(); err != nil {
		errs = append(errs, err)
	} else {
		sample.ProcessCount = n
	}

	return collectBatch{cur: cur, seq: seq, sample: sample, mounts: mounts, errs: errs}, nil
}

// Run primes the collector immediately and then calls sink with a new sample
// every interval until ctx is done. Partial collection errors are logged; the
// sample is still delivered. Run returns nil when ctx is canceled.
func (c *Collector) Run(ctx context.Context, interval time.Duration, sink func(*agentv1.MetricSample)) error {
	if interval <= 0 {
		return fmt.Errorf("metrics: interval must be positive, got %s", interval)
	}
	if sink == nil {
		return errors.New("metrics: sink must not be nil")
	}
	if _, err := c.Collect(); err != nil && !errors.Is(err, ErrNotReady) {
		c.log.Warn("metrics: priming read failed", "err", err)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			s, err := c.Collect()
			if err != nil && !errors.Is(err, ErrNotReady) {
				c.log.Warn("metrics: collection error", "err", err)
			}
			if s != nil {
				sink(s)
			}
		}
	}
}

func (c *Collector) readFile(parts ...string) (string, error) {
	b, err := os.ReadFile(filepath.Join(append([]string{c.opts.ProcRoot}, parts...)...))
	if err != nil {
		return "", fmt.Errorf("metrics: %w", err)
	}
	return string(b), nil
}

// cpuPercent returns busy, iowait and steal percentages between two reads.
// Counters that went backwards (rare kernel accounting glitches, or a reset)
// contribute zero.
func cpuPercent(prev, cur CPUTimes) (busy, iowait, steal float64) {
	d := func(a, b uint64) uint64 {
		if b < a {
			return 0
		}
		return b - a
	}
	user := d(prev.User, cur.User)
	nice := d(prev.Nice, cur.Nice)
	sys := d(prev.System, cur.System)
	idle := d(prev.Idle, cur.Idle)
	iow := d(prev.IOWait, cur.IOWait)
	irq := d(prev.IRQ, cur.IRQ)
	sirq := d(prev.SoftIRQ, cur.SoftIRQ)
	st := d(prev.Steal, cur.Steal)
	total := user + nice + sys + idle + iow + irq + sirq + st
	if total == 0 {
		return 0, 0, 0
	}
	ft := float64(total)
	busy = float64(total-idle-iow) / ft * 100
	return clampPct(busy), clampPct(float64(iow) / ft * 100), clampPct(float64(st) / ft * 100)
}

func clampPct(v float64) float64 {
	return math.Max(0, math.Min(100, v))
}

// CounterDelta returns the increase of a monotonic kernel counter between
// two reads (see counterDelta), for counters of the native word size.
func CounterDelta(prev, cur uint64) uint64 {
	return counterDelta(prev, cur, strconv.IntSize)
}

// counterDelta returns the increase of a monotonic counter of the given
// width in bits. The counters in /proc/net/dev and /proc/diskstats are
// "unsigned long": 64 bits on 64-bit kernels, where a decrease means the
// counter was reset (interface re-created, driver reloaded, device
// re-attached), not that it wrapped. A reset yields 0 for that interval
// instead of a bogus rate. Only for 32-bit counters is a decrease from the
// upper half of the range taken as a wrap.
func counterDelta(prev, cur uint64, bits int) uint64 {
	if cur >= prev {
		return cur - prev
	}
	if bits == 32 && prev > math.MaxUint32/2 && prev <= math.MaxUint32 && cur <= math.MaxUint32 {
		return (math.MaxUint32 - prev) + cur + 1
	}
	return 0
}

func rate(prev, cur uint64, dt float64) float64 {
	if dt <= 0 {
		return 0
	}
	return float64(CounterDelta(prev, cur)) / dt
}

func (c *Collector) netExcluded(name string) bool {
	for _, p := range c.opts.NetExclude {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

func (c *Collector) netRates(prev, cur map[string]NetDev, dt float64) []*agentv1.NetCounters {
	names := make([]string, 0, len(cur))
	for n := range cur {
		if !c.netExcluded(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]*agentv1.NetCounters, 0, len(names))
	for _, n := range names {
		cv := cur[n]
		nc := &agentv1.NetCounters{Interface: n, RxErrors: cv.RxErrors, TxErrors: cv.TxErrors}
		if pv, ok := prev[n]; ok {
			nc.RxBytesPerSec = rate(pv.RxBytes, cv.RxBytes, dt)
			nc.TxBytesPerSec = rate(pv.TxBytes, cv.TxBytes, dt)
		}
		out = append(out, nc)
	}
	return out
}

func (c *Collector) isPhysicalDisk(name string) bool {
	for _, re := range c.diskRe {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

func (c *Collector) diskRates(prev, cur map[string]DiskStat, dt float64) (read, write float64) {
	for n, cv := range cur {
		pv, ok := prev[n]
		if !ok || !c.isPhysicalDisk(n) {
			continue
		}
		read += rate(pv.SectorsRead, cv.SectorsRead, dt) * SectorSize
		write += rate(pv.SectorsWritten, cv.SectorsWritten, dt) * SectorSize
	}
	return read, write
}

// mountTargets snapshots allowlisted mount entries in mount order so callers
// can probe them with statfs without holding c.mu.
func (c *Collector) mountTargets() ([]Mount, error) {
	b, err := os.ReadFile(c.opts.mountsFile())
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	var targets []Mount
	for _, m := range ParseMounts(string(b)) {
		if slices.Contains(c.opts.FSTypes, m.FSType) {
			targets = append(targets, m)
		}
	}
	return targets, nil
}

// statMounts probes mount targets, keeping the first successful entry per device.
func (c *Collector) statMounts(targets []Mount) ([]*agentv1.DiskUsage, error) {
	var (
		out  []*agentv1.DiskUsage
		seen = map[string]bool{}
		errs []error
	)
	for _, m := range targets {
		if seen[m.Device] {
			continue
		}
		st, err := c.statfs(m.Mountpoint)
		if err != nil {
			errs = append(errs, fmt.Errorf("metrics: statfs %s: %w", m.Mountpoint, err))
			continue
		}
		seen[m.Device] = true
		free := min(st.FreeBytes, st.TotalBytes)
		ifree := min(st.InodesFree, st.InodesTotal)
		out = append(out, &agentv1.DiskUsage{
			Mountpoint:  m.Mountpoint,
			Device:      m.Device,
			Fstype:      m.FSType,
			TotalBytes:  st.TotalBytes,
			UsedBytes:   st.TotalBytes - free,
			InodesTotal: st.InodesTotal,
			InodesUsed:  st.InodesTotal - ifree,
		})
	}
	return out, errors.Join(errs...)
}

func (c *Collector) processCount() (uint32, error) {
	entries, err := os.ReadDir(c.opts.ProcRoot)
	if err != nil {
		return 0, fmt.Errorf("metrics: %w", err)
	}
	var n uint32
	for _, e := range entries {
		if e.IsDir() && isDigits(e.Name()) {
			n++
		}
	}
	return n, nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
