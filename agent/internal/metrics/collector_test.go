package metrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type procState struct {
	stat, netDev, diskstats string
}

var (
	read1 = procState{
		stat: "cpu  1000 0 500 8000 100 0 0 0 0 0\n",
		netDev: `Inter-| Receive | Transmit
 face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed
    lo: 100 1 0 0 0 0 0 0 100 1 0 0 0 0 0 0
  eth0: 1000 1 0 0 0 0 0 0 2000 1 0 0 0 0 0 0
  eth1: 4294967000 1 0 0 0 0 0 0 5000000000 1 0 0 0 0 0 0
 veth0: 1 1 0 0 0 0 0 0 1 1 0 0 0 0 0 0
`,
		diskstats: `   8 0 sda 1 0 1000 0 1 0 2000 0 0 0 0
   8 1 sda1 1 0 900 0 1 0 1900 0 0 0 0
 253 0 dm-0 1 0 900 0 1 0 1900 0 0 0 0
 259 0 nvme0n1 1 0 0 0 1 0 0 0 0 0 0
`,
	}
	read2 = procState{
		stat: "cpu  1600 0 700 8900 300 0 0 100 0 0\n",
		netDev: `Inter-| Receive | Transmit
 face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed
    lo: 900 1 0 0 0 0 0 0 900 1 0 0 0 0 0 0
  eth0: 11000 1 4 0 0 0 0 0 7000 1 5 0 0 0 0 0
  eth1: 704 1 0 0 0 0 0 0 1000 1 0 0 0 0 0 0
  eth2: 50 1 0 0 0 0 0 0 60 1 0 0 0 0 0 0
 veth0: 9 1 0 0 0 0 0 0 9 1 0 0 0 0 0 0
`,
		diskstats: `   8 0 sda 1 0 1200 0 1 0 2400 0 0 0 0
   8 1 sda1 1 0 99900 0 1 0 99900 0 0 0 0
 253 0 dm-0 1 0 99900 0 1 0 99900 0 0 0 0
 259 0 nvme0n1 1 0 100 0 1 0 0 0 0 0 0
`,
	}
)

const mountsFixture = `/dev/sda1 / ext4 rw,relatime 0 0
proc /proc proc rw 0 0
tmpfs /run tmpfs rw 0 0
/dev/sda1 /var/lib/docker ext4 rw 0 0
/dev/sdb1 /data xfs rw 0 0
/dev/sdc1 /broken ext4 rw 0 0
overlay /var/lib/docker/overlay2/x/merged overlay rw 0 0
`

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeProc(t *testing.T, root string, s procState) {
	t.Helper()
	writeFile(t, filepath.Join(root, "stat"), s.stat)
	writeFile(t, filepath.Join(root, "net", "dev"), s.netDev)
	writeFile(t, filepath.Join(root, "diskstats"), s.diskstats)
}

func newFixtureProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeProc(t, root, read1)
	writeFile(t, filepath.Join(root, "loadavg"), "0.50 0.40 0.30 1/200 1234\n")
	writeFile(t, filepath.Join(root, "meminfo"), "MemTotal: 1000 kB\nMemAvailable: 250 kB\nSwapTotal: 100 kB\nSwapFree: 40 kB\n")
	writeFile(t, filepath.Join(root, "uptime"), "12345.67 100.00\n")
	writeFile(t, filepath.Join(root, "self", "mounts"), mountsFixture)
	for _, pid := range []string{"1", "42", "1000"} {
		writeFile(t, filepath.Join(root, pid, "stat"), "x")
	}
	writeFile(t, filepath.Join(root, "99"), "not a process dir")
	return root
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func fakeStatfs(path string) (FSStat, error) {
	switch path {
	case "/":
		return FSStat{TotalBytes: 1000, FreeBytes: 400, InodesTotal: 100, InodesFree: 90}, nil
	case "/data":
		return FSStat{TotalBytes: 5000, FreeBytes: 6000, InodesTotal: 10, InodesFree: 20}, nil
	case "/var/lib/docker":
		panic("duplicate device must not be stat'ed")
	}
	return FSStat{}, errors.New("permission denied")
}

func newTestCollector(t *testing.T, root string, clk *fakeClock) *Collector {
	t.Helper()
	opts := DefaultOptions()
	opts.ProcRoot = root
	opts.Statfs = fakeStatfs
	opts.Now = clk.Now
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCollectorCollect(t *testing.T) {
	root := newFixtureProc(t)
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	clk := &fakeClock{t: t0}
	c := newTestCollector(t, root, clk)

	s, err := c.Collect()
	if !errors.Is(err, ErrNotReady) || s != nil {
		t.Fatalf("first Collect = %v, %v; want nil, ErrNotReady", s, err)
	}

	writeProc(t, root, read2)
	clk.Add(10 * time.Second)
	s, err = c.Collect()
	if s == nil {
		t.Fatalf("no sample: %v", err)
	}
	// /broken fails statfs: partial error, sample still delivered.
	if err == nil || !strings.Contains(err.Error(), "/broken") {
		t.Errorf("err = %v, want statfs error for /broken", err)
	}

	want := &agentv1.MetricSample{
		CpuPercent:           45,
		CpuIowaitPercent:     10,
		CpuStealPercent:      5,
		Load1:                0.5,
		Load5:                0.4,
		Load15:               0.3,
		MemTotalBytes:        1000 * 1024,
		MemUsedBytes:         750 * 1024,
		MemAvailableBytes:    250 * 1024,
		SwapTotalBytes:       100 * 1024,
		SwapUsedBytes:        60 * 1024,
		DiskReadBytesPerSec:  (200 + 100) * 512 / 10.0,
		DiskWriteBytesPerSec: 400 * 512 / 10.0,
		UptimeSeconds:        12345,
		ProcessCount:         3,
		Disks: []*agentv1.DiskUsage{
			{Mountpoint: "/", Device: "/dev/sda1", Fstype: "ext4", TotalBytes: 1000, UsedBytes: 600, InodesTotal: 100, InodesUsed: 10},
			{Mountpoint: "/data", Device: "/dev/sdb1", Fstype: "xfs", TotalBytes: 5000, UsedBytes: 0, InodesTotal: 10, InodesUsed: 0},
		},
		Net: []*agentv1.NetCounters{
			{Interface: "eth0", RxBytesPerSec: 1000, TxBytesPerSec: 500, RxErrors: 4, TxErrors: 5},
			{Interface: "eth1"}, // counters reset (64-bit kernel): no bogus rate for this interval
			{Interface: "eth2"}, // new interface: no rate yet
		},
	}
	if !s.GetTime().AsTime().Equal(t0.Add(10 * time.Second)) {
		t.Errorf("time = %v", s.GetTime().AsTime())
	}
	s.Time = nil
	if strconv.IntSize == 32 {
		want.Net[1] = &agentv1.NetCounters{Interface: "eth1", RxBytesPerSec: 100} // rx wrapped at 32 bit
	}
	if !proto.Equal(s, want) {
		t.Errorf("sample mismatch\n got: %v\nwant: %v", s, want)
	}
}

func TestCollectorErrors(t *testing.T) {
	tests := []struct {
		name       string
		remove     string
		wantSample bool
		check      func(*testing.T, *agentv1.MetricSample)
	}{
		{name: "stat missing", remove: "stat", wantSample: false},
		{name: "meminfo missing", remove: "meminfo", wantSample: true, check: func(t *testing.T, s *agentv1.MetricSample) {
			if s.MemTotalBytes != 0 || s.CpuPercent == 0 {
				t.Errorf("unexpected sample %v", s)
			}
		}},
		{name: "net missing", remove: "net/dev", wantSample: true, check: func(t *testing.T, s *agentv1.MetricSample) {
			if len(s.Net) != 0 {
				t.Errorf("net = %v", s.Net)
			}
		}},
		{name: "mounts missing", remove: "self/mounts", wantSample: true, check: func(t *testing.T, s *agentv1.MetricSample) {
			if len(s.Disks) != 0 || s.Load1 != 0.5 {
				t.Errorf("unexpected sample %v", s)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newFixtureProc(t)
			clk := &fakeClock{t: time.Unix(1000, 0)}
			c := newTestCollector(t, root, clk)
			if tt.remove == "stat" {
				_ = os.Remove(filepath.Join(root, tt.remove))
				if s, err := c.Collect(); s != nil || err == nil || errors.Is(err, ErrNotReady) {
					t.Fatalf("Collect = %v, %v; want hard error", s, err)
				}
				return
			}
			if _, err := c.Collect(); !errors.Is(err, ErrNotReady) {
				t.Fatalf("prime: %v", err)
			}
			writeProc(t, root, read2)
			_ = os.Remove(filepath.Join(root, tt.remove))
			clk.Add(10 * time.Second)
			s, err := c.Collect()
			if err == nil {
				t.Error("want partial error")
			}
			if (s != nil) != tt.wantSample {
				t.Fatalf("sample = %v, want sample %v", s, tt.wantSample)
			}
			if tt.check != nil {
				tt.check(t, s)
			}
		})
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Options)
		wantErr bool
	}{
		{name: "defaults", mod: func(*Options) {}},
		{name: "empty root", mod: func(o *Options) { o.ProcRoot = "" }, wantErr: true},
		{name: "bad glob", mod: func(o *Options) { o.NetExclude = []string{"[a"} }, wantErr: true},
		{name: "bad regexp", mod: func(o *Options) { o.DiskDevices = []string{"("} }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := DefaultOptions()
			tt.mod(&o)
			_, err := New(o)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestCounterDelta(t *testing.T) {
	tests := []struct {
		name      string
		prev, cur uint64
		bits      int
		want      uint64
	}{
		{name: "increase", prev: 10, cur: 25, bits: 64, want: 15},
		{name: "unchanged", prev: 10, cur: 10, bits: 64, want: 0},
		{name: "64 bit reset below 4 GiB is not a wrap", prev: 200_000_000, cur: 0, bits: 64, want: 0},
		{name: "64 bit reset near 32 bit max is not a wrap", prev: math.MaxUint32 - 9, cur: 5, bits: 64, want: 0},
		{name: "64 bit reset", prev: 1 << 40, cur: 7, bits: 64, want: 0},
		{name: "reset to large value", prev: 1 << 40, cur: 1 << 33, bits: 64, want: 0},
		{name: "32 bit wrap", prev: math.MaxUint32 - 9, cur: 5, bits: 32, want: 15},
		{name: "32 bit reset from lower half", prev: 200_000_000, cur: 3, bits: 32, want: 0},
		{name: "32 bit increase", prev: 1, cur: 4, bits: 32, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := counterDelta(tt.prev, tt.cur, tt.bits); got != tt.want {
				t.Errorf("counterDelta(%d, %d, %d) = %d, want %d", tt.prev, tt.cur, tt.bits, got, tt.want)
			}
		})
	}
}

func TestCPUPercent(t *testing.T) {
	tests := []struct {
		name                string
		prev, cur           CPUTimes
		busy, iowait, steal float64
	}{
		{name: "idle", prev: CPUTimes{Idle: 100}, cur: CPUTimes{Idle: 200}},
		{name: "full", prev: CPUTimes{User: 100}, cur: CPUTimes{User: 150, System: 50}, busy: 100},
		{name: "no time passed", prev: CPUTimes{User: 5}, cur: CPUTimes{User: 5}},
		{name: "iowait counted as not busy", prev: CPUTimes{}, cur: CPUTimes{User: 25, Idle: 50, IOWait: 25}, busy: 25, iowait: 25},
		{name: "steal is busy", prev: CPUTimes{}, cur: CPUTimes{Idle: 50, Steal: 50}, busy: 50, steal: 50},
		{name: "counter going backwards ignored", prev: CPUTimes{User: 100, Idle: 100, IOWait: 50}, cur: CPUTimes{User: 150, Idle: 150, IOWait: 40}, busy: 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, i, s := cpuPercent(tt.prev, tt.cur)
			if !approx(b, tt.busy) || !approx(i, tt.iowait) || !approx(s, tt.steal) {
				t.Errorf("got %v/%v/%v, want %v/%v/%v", b, i, s, tt.busy, tt.iowait, tt.steal)
			}
		})
	}
}

func TestNetExclude(t *testing.T) {
	c, err := New(DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		iface string
		want  bool
	}{
		{"lo", true}, {"veth1a2b", true}, {"cni0", true}, {"flannel.1", true}, {"cali123", true},
		{"docker0", true}, {"tap100i0", true}, {"fwbr100i0", true}, {"fwpr100p0", true}, {"fwln100i0", true},
		{"eth0", false}, {"ens3", false}, {"enp0s3", false}, {"bond0", false}, {"wg0", false}, {"lo0", false},
		{"vmbr0", false}, {"vlan10", false}, {"etap0", false},
	}
	for _, tt := range tests {
		if got := c.netExcluded(tt.iface); got != tt.want {
			t.Errorf("netExcluded(%q) = %v, want %v", tt.iface, got, tt.want)
		}
	}
}

func TestPhysicalDisk(t *testing.T) {
	c, err := New(DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		dev  string
		want bool
	}{
		{"sda", true}, {"sdaa", true}, {"vdb", true}, {"xvda", true}, {"nvme0n1", true}, {"mmcblk0", true},
		{"sda1", false}, {"nvme0n1p1", false}, {"mmcblk0p1", false}, {"dm-0", false}, {"loop0", false}, {"md0", false}, {"sr0", false},
	}
	for _, tt := range tests {
		if got := c.isPhysicalDisk(tt.dev); got != tt.want {
			t.Errorf("isPhysicalDisk(%q) = %v, want %v", tt.dev, got, tt.want)
		}
	}
}

func TestRun(t *testing.T) {
	root := newFixtureProc(t)
	c := newTestCollector(t, root, &fakeClock{t: time.Unix(1000, 0)})
	c.now = time.Now

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan *agentv1.MetricSample, 16)
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, 5*time.Millisecond, func(s *agentv1.MetricSample) { got <- s }) }()
	for range 2 {
		select {
		case s := <-got:
			if s.GetTime() == nil || s.MemTotalBytes == 0 {
				t.Errorf("incomplete sample %v", s)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no sample from Run")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestRunInvalidArgs(t *testing.T) {
	c, err := New(DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Run(context.Background(), 0, func(*agentv1.MetricSample) {}); err == nil {
		t.Error("want error for zero interval")
	}
	if err := c.Run(context.Background(), time.Second, nil); err == nil {
		t.Error("want error for nil sink")
	}
}

// TestCollectorRealProc smoke-tests against the host procfs when available.
func TestCollectorRealProc(t *testing.T) {
	if _, err := os.Stat("/proc/stat"); err != nil {
		t.Skip("no procfs")
	}
	opts := DefaultOptions()
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Collect(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("prime: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	s, err := c.Collect()
	if s == nil {
		t.Fatalf("no sample: %v", err)
	}
	if s.MemTotalBytes == 0 || s.ProcessCount == 0 || s.CpuPercent < 0 || s.CpuPercent > 100 {
		t.Errorf("implausible sample %v (err %v)", s, err)
	}
}

// TestCollectorSampleTimeOffset checks that the sample time follows the panel
// clock offset while rates keep using local time deltas.
func TestCollectorSampleTimeOffset(t *testing.T) {
	tests := []struct {
		name    string
		offsets []time.Duration // offset at the priming read and at the sample
	}{
		{"no offset", []time.Duration{0, 0}},
		{"local clock 6 minutes fast", []time.Duration{-6 * time.Minute, -6 * time.Minute}},
		{"offset learned between reads", []time.Duration{0, 2 * time.Hour}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newFixtureProc(t)
			t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			clk := &fakeClock{t: t0}
			opts := DefaultOptions()
			opts.ProcRoot = root
			opts.Statfs = fakeStatfs
			opts.Now = clk.Now
			opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
			var offset time.Duration
			opts.Offset = func() time.Duration { return offset }
			c, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			offset = tt.offsets[0]
			if _, err := c.Collect(); !errors.Is(err, ErrNotReady) {
				t.Fatalf("prime: %v", err)
			}
			writeProc(t, root, read2)
			clk.Add(10 * time.Second)
			offset = tt.offsets[1]
			s, _ := c.Collect()
			if s == nil {
				t.Fatal("no sample")
			}
			if want := t0.Add(10 * time.Second).Add(tt.offsets[1]); !s.GetTime().AsTime().Equal(want) {
				t.Errorf("time = %v, want %v", s.GetTime().AsTime(), want)
			}
			if s.GetNet()[0].GetRxBytesPerSec() != 1000 {
				t.Errorf("rate = %v, want 1000 (local delta of 10 s)", s.GetNet()[0].GetRxBytesPerSec())
			}
		})
	}
}

func TestCollectorSlowStatfsDoesNotHoldMutex(t *testing.T) {
	root := newFixtureProc(t)
	writeFile(t, filepath.Join(root, "self", "mounts"), "/dev/sda1 / ext4 rw 0 0\n")
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	clk := &fakeClock{t: t0}

	entered := make(chan struct{})
	release := make(chan struct{})
	var blockFirst atomic.Bool

	opts := DefaultOptions()
	opts.ProcRoot = root
	opts.Now = clk.Now
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Statfs = func(path string) (FSStat, error) {
		if path == "/" && blockFirst.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return FSStat{TotalBytes: 1000, FreeBytes: 400, InodesTotal: 100, InodesFree: 90}, nil
	}
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Collect(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("prime: %v", err)
	}

	// Start A at t+10s with eth0 rx=11000 (rate from t0: 1000 B/s) and stall it inside Statfs.
	writeProc(t, root, read2)
	clk.Add(10 * time.Second)
	type result struct {
		sample *agentv1.MetricSample
		err    error
	}
	resA := make(chan result, 1)
	go func() {
		s, err := c.Collect()
		resA <- result{s, err}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow statfs to start")
	}

	// Mutex must not be held while Statfs is blocked.
	if !c.mu.TryLock() {
		close(release)
		t.Fatal("collector mutex is held during Statfs")
	}
	c.mu.Unlock()

	// Start and complete B at t+20s while A is still blocked in Statfs.
	read3 := read2
	read3.netDev = strings.Replace(read2.netDev, "eth0: 11000 ", "eth0: 31000 ", 1)
	writeProc(t, root, read3)
	clk.Add(10 * time.Second)
	resB := make(chan result, 1)
	go func() {
		s, err := c.Collect()
		resB <- result{s, err}
	}()
	var b result
	select {
	case b = <-resB:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("concurrent Collect stalled behind slow Statfs")
	}
	if b.err != nil || b.sample == nil {
		close(release)
		t.Fatalf("concurrent Collect = %v, %v", b.sample, b.err)
	}
	if got := b.sample.GetNet()[0].GetRxBytesPerSec(); !approx(got, 1500) {
		t.Errorf("sample B eth0 rx rate = %v, want 1500", got)
	}
	if len(b.sample.GetDisks()) != 1 || b.sample.GetDisks()[0].GetMountpoint() != "/" {
		t.Errorf("sample B disks = %v, want /", b.sample.GetDisks())
	}

	// Unblock A and verify it completes with its own snapshot delta.
	close(release)
	var a result
	select {
	case a = <-resA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow Collect to finish")
	}
	if a.err != nil || a.sample == nil {
		t.Fatalf("slow Collect = %v, %v", a.sample, a.err)
	}
	if got := a.sample.GetNet()[0].GetRxBytesPerSec(); !approx(got, 1000) {
		t.Errorf("sample A eth0 rx rate = %v, want 1000", got)
	}

	// Verify A's late commit did not regress c.prev behind B's newer snapshot.
	read4 := read2
	read4.netDev = strings.Replace(read2.netDev, "eth0: 11000 ", "eth0: 41000 ", 1)
	writeProc(t, root, read4)
	clk.Add(10 * time.Second)
	sC, err := c.Collect()
	if err != nil || sC == nil {
		t.Fatalf("Collect C = %v, %v", sC, err)
	}
	if got := sC.GetNet()[0].GetRxBytesPerSec(); !approx(got, 1000) {
		t.Errorf("sample C eth0 rx rate = %v, want 1000 (must delta from B, not regressed A)", got)
	}
}

func TestCollectorConcurrentCollect(t *testing.T) {
	root := newFixtureProc(t)
	writeFile(t, filepath.Join(root, "self", "mounts"), "/dev/sda1 / ext4 rw 0 0\n")
	opts := DefaultOptions()
	opts.ProcRoot = root
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Statfs = func(path string) (FSStat, error) {
		time.Sleep(time.Millisecond)
		return FSStat{TotalBytes: 1000, FreeBytes: 400, InodesTotal: 100, InodesFree: 90}, nil
	}
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Collect(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("prime: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8*5)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				s, err := c.Collect()
				if err != nil {
					errs <- err
					return
				}
				if s == nil || len(s.GetDisks()) != 1 {
					errs <- errors.New("incomplete sample")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent Collect error: %v", err)
	}
}

func TestCollectorLongMountsAndProxmoxNet(t *testing.T) {
	root := newFixtureProc(t)
	longMounts := "overlay /var/lib/containerd/fs overlay rw,lowerdir=" + strings.Repeat("/layer:", 20000) + "/base 0 0\n" +
		"/dev/sda1 / ext4 rw 0 0\n" +
		"/dev/sdb1 /data xfs rw 0 0\n"
	writeFile(t, filepath.Join(root, "self", "mounts"), longMounts)

	proxmoxNet := `Inter-| Receive | Transmit
 face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed
    lo: 100 1 0 0 0 0 0 0 100 1 0 0 0 0 0 0
  eth0: 1000 1 0 0 0 0 0 0 2000 1 0 0 0 0 0 0
 vmbr0: 500 1 0 0 0 0 0 0 600 1 0 0 0 0 0 0
tap100i0: 99 1 0 0 0 0 0 0 99 1 0 0 0 0 0 0
fwbr100i0: 99 1 0 0 0 0 0 0 99 1 0 0 0 0 0 0
fwpr100p0: 99 1 0 0 0 0 0 0 99 1 0 0 0 0 0 0
fwln100i0: 99 1 0 0 0 0 0 0 99 1 0 0 0 0 0 0
`
	writeFile(t, filepath.Join(root, "net", "dev"), proxmoxNet)

	clk := &fakeClock{t: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)}
	c := newTestCollector(t, root, clk)
	if _, err := c.Collect(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("prime: %v", err)
	}
	clk.Add(10 * time.Second)
	s, err := c.Collect()
	if err != nil || s == nil {
		t.Fatalf("Collect = %v, %v", s, err)
	}
	if len(s.GetDisks()) != 2 || s.GetDisks()[0].GetMountpoint() != "/" || s.GetDisks()[1].GetMountpoint() != "/data" {
		t.Errorf("disks = %v, want / and /data", s.GetDisks())
	}
	var gotIfaces []string
	for _, nc := range s.GetNet() {
		gotIfaces = append(gotIfaces, nc.GetInterface())
	}
	wantIfaces := []string{"eth0", "vmbr0"}
	if strings.Join(gotIfaces, ",") != strings.Join(wantIfaces, ",") {
		t.Errorf("net interfaces = %v, want %v", gotIfaces, wantIfaces)
	}
}
