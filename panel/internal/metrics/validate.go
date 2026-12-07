package metrics

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Limits for single values. They only catch garbage (overflow, NaN, unit
// mix-ups); real hosts are far below.
const (
	maxLoad          = 1e6
	maxRate          = 1e15 // bytes per second (1 PB/s)
	percentTolerance = 1.0  // rounding slack above 100 %, clamped to 100
	maxMountpointLen = 1024
	maxNameLen       = 256
)

// ErrBatchTooLarge is returned for batches with more than MaxSamplesPerBatch
// samples or more than MaxBatchBytes.
var ErrBatchTooLarge = errors.New("metrics batch too large")

// ErrRateLimited is returned for batches beyond the per server ingest budget.
var ErrRateLimited = errors.New("metrics ingest budget of the server exceeded")

// validSample is a checked sample with derived values, ready to be stored.
type validSample struct {
	time               time.Time
	s                  *agentv1.MetricSample // original, not modified
	cpu, iowait, steal float64               // clamped to 0..100
	netRx, netTx       float64
	diskUsedPercentMax float64
	disks              []*agentv1.DiskUsage
	nets               []*agentv1.NetCounters
}

// validator checks samples against the configured limits.
type validator struct {
	cfg Config
	now time.Time
}

// check validates one sample. Percentages slightly above 100 are clamped and
// duplicate mountpoints / interfaces dropped in the result; the input is never
// modified.
func (v validator) check(s *agentv1.MetricSample) (validSample, error) {
	if s == nil {
		return validSample{}, errors.New("nil sample")
	}
	if s.GetTime() == nil || !s.GetTime().IsValid() {
		return validSample{}, errors.New("missing or invalid time")
	}
	// PostgreSQL stores microseconds; truncate so that stored and published
	// samples carry the same time.
	t := s.GetTime().AsTime().Truncate(time.Microsecond)
	if t.After(v.now.Add(v.cfg.MaxFutureSkew.Duration)) {
		return validSample{}, fmt.Errorf("time %s is too far in the future", t.Format(time.RFC3339))
	}
	if t.Before(v.now.Add(-v.cfg.MaxSampleAge.Duration)) {
		return validSample{}, fmt.Errorf("time %s is older than %s", t.Format(time.RFC3339), v.cfg.MaxSampleAge)
	}

	cpu, err := percent("cpu_percent", s.GetCpuPercent())
	if err != nil {
		return validSample{}, err
	}
	iowait, err := percent("cpu_iowait_percent", s.GetCpuIowaitPercent())
	if err != nil {
		return validSample{}, err
	}
	steal, err := percent("cpu_steal_percent", s.GetCpuStealPercent())
	if err != nil {
		return validSample{}, err
	}
	for _, l := range []struct {
		name string
		v    float64
	}{{"load1", s.GetLoad1()}, {"load5", s.GetLoad5()}, {"load15", s.GetLoad15()}} {
		if err := bounded(l.name, l.v, maxLoad); err != nil {
			return validSample{}, err
		}
	}
	for _, r := range []struct {
		name string
		v    float64
	}{{"disk_read_bytes_per_sec", s.GetDiskReadBytesPerSec()}, {"disk_write_bytes_per_sec", s.GetDiskWriteBytesPerSec()}} {
		if err := bounded(r.name, r.v, maxRate); err != nil {
			return validSample{}, err
		}
	}
	for _, b := range []struct {
		name string
		v    uint64
	}{
		{"mem_total_bytes", s.GetMemTotalBytes()},
		{"mem_used_bytes", s.GetMemUsedBytes()},
		{"mem_available_bytes", s.GetMemAvailableBytes()},
		{"swap_total_bytes", s.GetSwapTotalBytes()},
		{"swap_used_bytes", s.GetSwapUsedBytes()},
		{"uptime_seconds", s.GetUptimeSeconds()},
	} {
		if b.v > math.MaxInt64 {
			return validSample{}, fmt.Errorf("%s out of range", b.name)
		}
	}
	if s.GetMemUsedBytes() > s.GetMemTotalBytes() || s.GetMemAvailableBytes() > s.GetMemTotalBytes() {
		return validSample{}, errors.New("memory used/available exceeds total")
	}
	if s.GetSwapUsedBytes() > s.GetSwapTotalBytes() {
		return validSample{}, errors.New("swap used exceeds total")
	}
	if s.GetProcessCount() > math.MaxInt32 {
		return validSample{}, errors.New("process_count out of range")
	}

	if len(s.GetDisks()) > v.cfg.MaxDisks {
		return validSample{}, fmt.Errorf("too many disks (%d > %d)", len(s.GetDisks()), v.cfg.MaxDisks)
	}
	if len(s.GetNet()) > v.cfg.MaxInterfaces {
		return validSample{}, fmt.Errorf("too many network interfaces (%d > %d)", len(s.GetNet()), v.cfg.MaxInterfaces)
	}

	out := validSample{time: t, s: s, cpu: cpu, iowait: iowait, steal: steal}

	seenMount := make(map[string]struct{}, len(s.GetDisks()))
	for _, d := range s.GetDisks() {
		if d == nil {
			return validSample{}, errors.New("nil disk entry")
		}
		if err := text("disk mountpoint", d.GetMountpoint(), maxMountpointLen, true); err != nil {
			return validSample{}, err
		}
		if err := text("disk device", d.GetDevice(), maxNameLen, false); err != nil {
			return validSample{}, err
		}
		if err := text("disk fstype", d.GetFstype(), maxNameLen, false); err != nil {
			return validSample{}, err
		}
		if d.GetTotalBytes() > math.MaxInt64 || d.GetInodesTotal() > math.MaxInt64 {
			return validSample{}, fmt.Errorf("disk %q: size out of range", d.GetMountpoint())
		}
		if d.GetUsedBytes() > d.GetTotalBytes() || d.GetInodesUsed() > d.GetInodesTotal() {
			return validSample{}, fmt.Errorf("disk %q: used exceeds total", d.GetMountpoint())
		}
		if _, dup := seenMount[d.GetMountpoint()]; dup {
			continue // keep the first entry of a mountpoint
		}
		seenMount[d.GetMountpoint()] = struct{}{}
		out.disks = append(out.disks, d)
		if d.GetTotalBytes() > 0 {
			out.diskUsedPercentMax = math.Max(out.diskUsedPercentMax, float64(d.GetUsedBytes())*100/float64(d.GetTotalBytes()))
		}
	}

	seenIf := make(map[string]struct{}, len(s.GetNet()))
	for _, n := range s.GetNet() {
		if n == nil {
			return validSample{}, errors.New("nil network entry")
		}
		if err := text("network interface", n.GetInterface(), maxNameLen, true); err != nil {
			return validSample{}, err
		}
		if err := bounded("rx_bytes_per_sec", n.GetRxBytesPerSec(), maxRate); err != nil {
			return validSample{}, fmt.Errorf("interface %q: %w", n.GetInterface(), err)
		}
		if err := bounded("tx_bytes_per_sec", n.GetTxBytesPerSec(), maxRate); err != nil {
			return validSample{}, fmt.Errorf("interface %q: %w", n.GetInterface(), err)
		}
		if n.GetRxErrors() > math.MaxInt64 || n.GetTxErrors() > math.MaxInt64 {
			return validSample{}, fmt.Errorf("interface %q: error counter out of range", n.GetInterface())
		}
		if _, dup := seenIf[n.GetInterface()]; dup {
			continue
		}
		seenIf[n.GetInterface()] = struct{}{}
		out.nets = append(out.nets, n)
		// The agent decides which interfaces it reports (it is expected to skip
		// loopback); the panel sums everything it gets.
		out.netRx += n.GetRxBytesPerSec()
		out.netTx += n.GetTxBytesPerSec()
	}
	return out, nil
}

func percent(name string, v float64) (float64, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100+percentTolerance {
		return 0, fmt.Errorf("%s out of range: %v", name, v)
	}
	return math.Min(v, 100), nil
}

func bounded(name string, v, upper float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > upper {
		return fmt.Errorf("%s out of range: %v", name, v)
	}
	return nil
}

// text rejects strings PostgreSQL cannot store (invalid UTF-8, NUL) and
// unreasonably long ones.
func text(name, s string, maxLen int, required bool) error {
	switch {
	case required && s == "":
		return fmt.Errorf("%s is empty", name)
	case len(s) > maxLen:
		return fmt.Errorf("%s is too long", name)
	case !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0:
		return fmt.Errorf("%s is not valid UTF-8 text", name)
	}
	return nil
}

// normalized returns a copy of the sample as stored: truncated time, clamped
// percentages, without duplicate disks / interfaces.
func (v validSample) normalized() *agentv1.MetricSample {
	c := proto.Clone(v.s).(*agentv1.MetricSample)
	c.Time = timestamppb.New(v.time)
	c.CpuPercent, c.CpuIowaitPercent, c.CpuStealPercent = v.cpu, v.iowait, v.steal
	c.Disks = make([]*agentv1.DiskUsage, len(v.disks))
	for i, d := range v.disks {
		c.Disks[i] = proto.Clone(d).(*agentv1.DiskUsage)
	}
	c.Net = make([]*agentv1.NetCounters, len(v.nets))
	for i, n := range v.nets {
		c.Net[i] = proto.Clone(n).(*agentv1.NetCounters)
	}
	return c
}
