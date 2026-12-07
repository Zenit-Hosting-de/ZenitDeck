package metrics

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var testNow = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

// goodSample returns a plausible sample at time t.
func goodSample(t time.Time) *agentv1.MetricSample {
	return &agentv1.MetricSample{
		Time:                 timestamppb.New(t),
		CpuPercent:           42.5,
		CpuIowaitPercent:     1.5,
		CpuStealPercent:      0.25,
		Load1:                0.5,
		Load5:                0.4,
		Load15:               0.3,
		MemTotalBytes:        8 << 30,
		MemUsedBytes:         3 << 30,
		MemAvailableBytes:    5 << 30,
		SwapTotalBytes:       2 << 30,
		SwapUsedBytes:        1 << 20,
		DiskReadBytesPerSec:  1000,
		DiskWriteBytesPerSec: 2000,
		UptimeSeconds:        86400,
		ProcessCount:         123,
		Disks: []*agentv1.DiskUsage{
			{Mountpoint: "/", Device: "/dev/sda1", Fstype: "ext4", TotalBytes: 100 << 30, UsedBytes: 25 << 30, InodesTotal: 1000, InodesUsed: 10},
			{Mountpoint: "/var", Device: "/dev/sda2", Fstype: "xfs", TotalBytes: 200 << 30, UsedBytes: 150 << 30, InodesTotal: 2000, InodesUsed: 20},
		},
		Net: []*agentv1.NetCounters{
			{Interface: "eth0", RxBytesPerSec: 100, TxBytesPerSec: 50},
			{Interface: "eth1", RxBytesPerSec: 10, TxBytesPerSec: 5, RxErrors: 1},
		},
	}
}

func TestValidatorCheck(t *testing.T) {
	v := validator{cfg: DefaultConfig(), now: testNow}
	tests := []struct {
		name    string
		mod     func(s *agentv1.MetricSample)
		wantErr string
	}{
		{"valid", func(*agentv1.MetricSample) {}, ""},
		{"no disks or nets", func(s *agentv1.MetricSample) { s.Disks, s.Net = nil, nil }, ""},
		{"nil time", func(s *agentv1.MetricSample) { s.Time = nil }, "time"},
		{"invalid time", func(s *agentv1.MetricSample) { s.Time = &timestamppb.Timestamp{Nanos: -1} }, "time"},
		{"slightly in the future", func(s *agentv1.MetricSample) { s.Time = timestamppb.New(testNow.Add(4 * time.Minute)) }, ""},
		{"far future", func(s *agentv1.MetricSample) { s.Time = timestamppb.New(testNow.Add(6 * time.Minute)) }, "future"},
		{"buffered within window", func(s *agentv1.MetricSample) { s.Time = timestamppb.New(testNow.Add(-70 * time.Minute)) }, ""},
		{"too old", func(s *agentv1.MetricSample) { s.Time = timestamppb.New(testNow.Add(-2 * time.Hour)) }, "older"},
		{"cpu negative", func(s *agentv1.MetricSample) { s.CpuPercent = -1 }, "cpu_percent"},
		{"cpu nan", func(s *agentv1.MetricSample) { s.CpuPercent = math.NaN() }, "cpu_percent"},
		{"cpu way above 100", func(s *agentv1.MetricSample) { s.CpuPercent = 250 }, "cpu_percent"},
		{"cpu rounding above 100", func(s *agentv1.MetricSample) { s.CpuPercent = 100.4 }, ""},
		{"iowait inf", func(s *agentv1.MetricSample) { s.CpuIowaitPercent = math.Inf(1) }, "cpu_iowait_percent"},
		{"steal", func(s *agentv1.MetricSample) { s.CpuStealPercent = 101.5 }, "cpu_steal_percent"},
		{"load negative", func(s *agentv1.MetricSample) { s.Load5 = -0.1 }, "load5"},
		{"load huge", func(s *agentv1.MetricSample) { s.Load15 = 1e7 }, "load15"},
		{"disk read rate nan", func(s *agentv1.MetricSample) { s.DiskReadBytesPerSec = math.NaN() }, "disk_read"},
		{"mem overflow int64", func(s *agentv1.MetricSample) { s.MemTotalBytes = math.MaxUint64 }, "mem_total_bytes"},
		{"mem used above total", func(s *agentv1.MetricSample) { s.MemUsedBytes = s.MemTotalBytes + 1 }, "memory"},
		{"mem available above total", func(s *agentv1.MetricSample) { s.MemAvailableBytes = s.MemTotalBytes + 1 }, "memory"},
		{"swap used above total", func(s *agentv1.MetricSample) { s.SwapUsedBytes = s.SwapTotalBytes + 1 }, "swap"},
		{"uptime overflow", func(s *agentv1.MetricSample) { s.UptimeSeconds = math.MaxInt64 + 1 }, "uptime"},
		{"process count overflow", func(s *agentv1.MetricSample) { s.ProcessCount = math.MaxInt32 + 1 }, "process_count"},
		{"too many disks", func(s *agentv1.MetricSample) {
			for i := 0; i < 70; i++ {
				s.Disks = append(s.Disks, &agentv1.DiskUsage{Mountpoint: "/m" + strings.Repeat("x", i)})
			}
		}, "too many disks"},
		{"too many interfaces", func(s *agentv1.MetricSample) {
			for i := 0; i < 70; i++ {
				s.Net = append(s.Net, &agentv1.NetCounters{Interface: "if" + strings.Repeat("x", i)})
			}
		}, "too many network"},
		{"nil disk", func(s *agentv1.MetricSample) { s.Disks = append(s.Disks, nil) }, "nil disk"},
		{"empty mountpoint", func(s *agentv1.MetricSample) { s.Disks[0].Mountpoint = "" }, "mountpoint is empty"},
		{"nul in device", func(s *agentv1.MetricSample) { s.Disks[0].Device = "/dev/sd\x00a" }, "UTF-8"},
		{"invalid utf8 fstype", func(s *agentv1.MetricSample) { s.Disks[0].Fstype = "\xff" }, "UTF-8"},
		{"long mountpoint", func(s *agentv1.MetricSample) { s.Disks[0].Mountpoint = "/" + strings.Repeat("a", 2000) }, "too long"},
		{"disk used above total", func(s *agentv1.MetricSample) { s.Disks[0].UsedBytes = s.Disks[0].TotalBytes + 1 }, "used exceeds"},
		{"inodes used above total", func(s *agentv1.MetricSample) { s.Disks[0].InodesUsed = 2000 }, "used exceeds"},
		{"disk size overflow", func(s *agentv1.MetricSample) { s.Disks[0].TotalBytes = math.MaxUint64 }, "out of range"},
		{"nil net", func(s *agentv1.MetricSample) { s.Net = append(s.Net, nil) }, "nil network"},
		{"empty interface", func(s *agentv1.MetricSample) { s.Net[0].Interface = "" }, "interface is empty"},
		{"rx negative", func(s *agentv1.MetricSample) { s.Net[0].RxBytesPerSec = -5 }, "rx_bytes_per_sec"},
		{"tx inf", func(s *agentv1.MetricSample) { s.Net[0].TxBytesPerSec = math.Inf(1) }, "tx_bytes_per_sec"},
		{"net errors overflow", func(s *agentv1.MetricSample) { s.Net[0].TxErrors = math.MaxUint64 }, "error counter"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := goodSample(testNow.Add(-10 * time.Second))
			tt.mod(s)
			_, err := v.check(s)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
	if _, err := v.check(nil); err == nil {
		t.Error("nil sample must be rejected")
	}
}

func TestValidatorDerivedValues(t *testing.T) {
	v := validator{cfg: DefaultConfig(), now: testNow}
	ts := testNow.Add(-10*time.Second + 1234*time.Nanosecond)
	s := goodSample(ts)
	s.CpuPercent = 100.3
	// Duplicate mountpoint and interface: only the first entry counts.
	s.Disks = append(s.Disks, &agentv1.DiskUsage{Mountpoint: "/", TotalBytes: 10, UsedBytes: 10})
	s.Disks = append(s.Disks, &agentv1.DiskUsage{Mountpoint: "/empty"}) // total 0 is ignored for the percentage
	s.Net = append(s.Net, &agentv1.NetCounters{Interface: "eth0", RxBytesPerSec: 1e6})

	got, err := v.check(s)
	if err != nil {
		t.Fatal(err)
	}
	if want := ts.Truncate(time.Microsecond); !got.time.Equal(want) {
		t.Errorf("time = %v, want %v", got.time, want)
	}
	if got.cpu != 100 {
		t.Errorf("cpu = %v, want clamped 100", got.cpu)
	}
	if got.netRx != 110 || got.netTx != 55 {
		t.Errorf("net = %v/%v, want 110/55", got.netRx, got.netTx)
	}
	if got.diskUsedPercentMax != 75 {
		t.Errorf("disk used max = %v, want 75", got.diskUsedPercentMax)
	}
	if len(got.disks) != 3 || len(got.nets) != 2 {
		t.Errorf("disks/nets = %d/%d, want 3/2", len(got.disks), len(got.nets))
	}

	n := got.normalized()
	if n.GetCpuPercent() != 100 || !n.GetTime().AsTime().Equal(got.time) || len(n.GetDisks()) != 3 || len(n.GetNet()) != 2 {
		t.Errorf("normalized sample wrong: %v", n)
	}
	// The input is not modified.
	if s.GetCpuPercent() != 100.3 || len(s.GetDisks()) != 4 {
		t.Error("input sample was modified")
	}
	n.Disks[0].Mountpoint = "changed"
	if s.Disks[0].Mountpoint != "/" {
		t.Error("normalized sample shares disks with the input")
	}
}

func TestIngestWithoutDatabase(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxSamplesPerBatch = 3
	in := NewIngester(nil, NewHub(1), cfg, nil)
	in.now = func() time.Time { return testNow }
	id := uuid.New()

	tests := []struct {
		name         string
		batch        *agentv1.MetricsBatch
		wantErr      error
		wantRejected int
	}{
		{"nil batch", nil, nil, 0},
		{"empty", &agentv1.MetricsBatch{}, nil, 0},
		{"too large", &agentv1.MetricsBatch{Samples: []*agentv1.MetricSample{goodSample(testNow), goodSample(testNow), goodSample(testNow), goodSample(testNow)}}, ErrBatchTooLarge, 0},
		{"all invalid", &agentv1.MetricsBatch{Samples: []*agentv1.MetricSample{{}, {CpuPercent: -1, Time: timestamppb.New(testNow)}}}, nil, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := in.Ingest(context.Background(), id, tt.batch)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if res.Rejected != tt.wantRejected || res.Accepted != 0 {
				t.Fatalf("result = %+v", res)
			}
			if tt.wantRejected > 0 && res.FirstError == nil {
				t.Fatal("FirstError not set")
			}
		})
	}
}

func TestBuildParams(t *testing.T) {
	v := validator{cfg: DefaultConfig(), now: testNow}
	var valid []validSample
	for i := 0; i < 3; i++ {
		s := goodSample(testNow.Add(time.Duration(-i) * 10 * time.Second))
		vs, err := v.check(s)
		if err != nil {
			t.Fatal(err)
		}
		valid = append(valid, vs)
	}
	id := uuid.New()
	p := buildParams(id, valid)
	if p.metrics.ServerID != id || len(p.metrics.Times) != 3 || len(p.metrics.Processes) != 3 || len(p.metrics.NetRx) != 3 {
		t.Fatalf("metrics params: %+v", p.metrics)
	}
	if len(p.disks.Times) != 6 || len(p.disks.Mountpoints) != 6 || len(p.disks.InodesUsed) != 6 {
		t.Fatalf("disk params: %+v", p.disks)
	}
	if len(p.nets.Times) != 6 || len(p.nets.TxErrors) != 6 {
		t.Fatalf("net params: %+v", p.nets)
	}
	if p.metrics.NetRx[0] != 110 || p.metrics.DiskUsedPercentMax[0] != 75 || p.metrics.MemTotal[0] != 8<<30 {
		t.Fatalf("derived values: rx %v disk %v mem %v", p.metrics.NetRx[0], p.metrics.DiskUsedPercentMax[0], p.metrics.MemTotal[0])
	}
}
