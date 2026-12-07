package metrics

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// Store answers metric queries from the database.
type Store struct {
	q   *sqlc.Queries
	cfg Config
	now func() time.Time
}

// NewStore returns a store on the given connection (usually *pgxpool.Pool).
func NewStore(db sqlc.DBTX, cfg Config) *Store {
	return &Store{q: sqlc.New(db), cfg: cfg, now: time.Now}
}

// Latest returns the newest sample (not older than LatestMaxAge) per server,
// including filesystems and interfaces. No ids means all registered servers.
// Servers without a recent sample are missing from the map.
func (s *Store) Latest(ctx context.Context, serverIDs []uuid.UUID) (map[uuid.UUID]*agentv1.MetricSample, error) {
	since := s.now().Add(-s.cfg.LatestMaxAge.Duration)
	var (
		rows []sqlc.ServerMetric
		err  error
	)
	if len(serverIDs) == 0 {
		rows, err = s.q.LatestServerMetricsAll(ctx, since)
	} else {
		rows, err = s.q.LatestServerMetrics(ctx, sqlc.LatestServerMetricsParams{ServerIds: serverIDs, Since: since})
	}
	if err != nil {
		return nil, fmt.Errorf("latest metrics: %w", err)
	}
	out := make(map[uuid.UUID]*agentv1.MetricSample, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(rows))
	times := make([]time.Time, len(rows))
	for i, r := range rows {
		ids[i], times[i] = r.ServerID, r.Time
		out[r.ServerID] = sampleFromRow(r)
	}
	disks, err := s.q.DiskMetricsAt(ctx, sqlc.DiskMetricsAtParams{ServerIds: ids, Times: times})
	if err != nil {
		return nil, fmt.Errorf("latest disk metrics: %w", err)
	}
	for _, d := range disks {
		if m, ok := out[d.ServerID]; ok {
			m.Disks = append(m.Disks, &agentv1.DiskUsage{
				Mountpoint:  d.Mountpoint,
				Device:      d.Device,
				Fstype:      d.Fstype,
				TotalBytes:  uint64(d.Total),
				UsedBytes:   uint64(d.Used),
				InodesTotal: uint64(d.InodesTotal),
				InodesUsed:  uint64(d.InodesUsed),
			})
		}
	}
	nets, err := s.q.NetMetricsAt(ctx, sqlc.NetMetricsAtParams{ServerIds: ids, Times: times})
	if err != nil {
		return nil, fmt.Errorf("latest net metrics: %w", err)
	}
	for _, n := range nets {
		if m, ok := out[n.ServerID]; ok {
			m.Net = append(m.Net, &agentv1.NetCounters{
				Interface:     n.Interface,
				RxBytesPerSec: n.Rx,
				TxBytesPerSec: n.Tx,
				RxErrors:      uint64(n.RxErrors),
				TxErrors:      uint64(n.TxErrors),
			})
		}
	}
	return out, nil
}

// sampleFromRow converts a stored row; values were range checked on ingestion,
// so the unsigned conversions are lossless.
func sampleFromRow(r sqlc.ServerMetric) *agentv1.MetricSample {
	return &agentv1.MetricSample{
		Time:                 timestamppb.New(r.Time),
		CpuPercent:           r.Cpu,
		CpuIowaitPercent:     r.CpuIowait,
		CpuStealPercent:      r.CpuSteal,
		Load1:                r.Load1,
		Load5:                r.Load5,
		Load15:               r.Load15,
		MemTotalBytes:        uint64(r.MemTotal),
		MemUsedBytes:         uint64(r.MemUsed),
		MemAvailableBytes:    uint64(r.MemAvailable),
		SwapTotalBytes:       uint64(r.SwapTotal),
		SwapUsedBytes:        uint64(r.SwapUsed),
		DiskReadBytesPerSec:  r.DiskRead,
		DiskWriteBytesPerSec: r.DiskWrite,
		UptimeSeconds:        uint64(r.Uptime),
		ProcessCount:         uint32(r.Processes),
	}
}

// RangeQuery is a QueryRange request.
type RangeQuery struct {
	ServerID uuid.UUID
	From, To time.Time     // zero: see PlanRange
	Step     time.Duration // zero: automatic
	// Fields to return; empty means all.
	Fields       []apiv1.MetricField
	IncludeDisks bool
}

// bucketRow is the common shape of the three range queries.
type bucketRow = sqlc.RangeServerMetricsRawRow

// field describes one series of server_metrics.
type field struct {
	name string
	unit string
	get  func(*bucketRow) float64
}

// Units.
const (
	UnitPercent        = "percent"
	UnitBytes          = "bytes"
	UnitBytesPerSecond = "bytes_per_second"
	UnitSeconds        = "seconds"
	UnitLoad           = "load"
)

var fields = map[apiv1.MetricField]field{
	apiv1.MetricField_METRIC_FIELD_CPU:                   {"cpu", UnitPercent, func(r *bucketRow) float64 { return r.Cpu }},
	apiv1.MetricField_METRIC_FIELD_LOAD1:                 {"load1", UnitLoad, func(r *bucketRow) float64 { return r.Load1 }},
	apiv1.MetricField_METRIC_FIELD_LOAD5:                 {"load5", UnitLoad, func(r *bucketRow) float64 { return r.Load5 }},
	apiv1.MetricField_METRIC_FIELD_LOAD15:                {"load15", UnitLoad, func(r *bucketRow) float64 { return r.Load15 }},
	apiv1.MetricField_METRIC_FIELD_MEM_USED:              {"mem_used", UnitBytes, func(r *bucketRow) float64 { return r.MemUsed }},
	apiv1.MetricField_METRIC_FIELD_MEM_TOTAL:             {"mem_total", UnitBytes, func(r *bucketRow) float64 { return r.MemTotal }},
	apiv1.MetricField_METRIC_FIELD_SWAP_USED:             {"swap_used", UnitBytes, func(r *bucketRow) float64 { return r.SwapUsed }},
	apiv1.MetricField_METRIC_FIELD_DISK_USED_PERCENT_MAX: {"disk_used_percent_max", UnitPercent, func(r *bucketRow) float64 { return r.DiskUsedPercentMax }},
	apiv1.MetricField_METRIC_FIELD_NET_RX:                {"net_rx", UnitBytesPerSecond, func(r *bucketRow) float64 { return r.NetRx }},
	apiv1.MetricField_METRIC_FIELD_NET_TX:                {"net_tx", UnitBytesPerSecond, func(r *bucketRow) float64 { return r.NetTx }},
	apiv1.MetricField_METRIC_FIELD_DISK_READ:             {"disk_read", UnitBytesPerSecond, func(r *bucketRow) float64 { return r.DiskRead }},
	apiv1.MetricField_METRIC_FIELD_DISK_WRITE:            {"disk_write", UnitBytesPerSecond, func(r *bucketRow) float64 { return r.DiskWrite }},
	apiv1.MetricField_METRIC_FIELD_UPTIME:                {"uptime", UnitSeconds, func(r *bucketRow) float64 { return r.Uptime }},
}

// allFields is the default field list in enum order.
var allFields = func() []apiv1.MetricField {
	var out []apiv1.MetricField
	for f := apiv1.MetricField(1); ; f++ {
		if _, ok := fields[f]; !ok {
			return out
		}
		out = append(out, f)
	}
}()

// resolveFields validates and de-duplicates the requested fields.
func resolveFields(req []apiv1.MetricField) ([]apiv1.MetricField, error) {
	if len(req) == 0 {
		return allFields, nil
	}
	out := make([]apiv1.MetricField, 0, len(req))
	seen := map[apiv1.MetricField]bool{}
	for _, f := range req {
		if _, ok := fields[f]; !ok {
			return nil, fmt.Errorf("unknown metric field %v", f)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out, nil
}

// Range returns one series per requested field (and per mountpoint with
// IncludeDisks) together with the plan that was used. Buckets without data are
// omitted from the series.
func (s *Store) Range(ctx context.Context, rq RangeQuery) ([]*apiv1.Series, Plan, error) {
	fl, err := resolveFields(rq.Fields)
	if err != nil {
		return nil, Plan{}, err
	}
	p, err := PlanRange(s.now(), rq.From, rq.To, rq.Step, s.cfg)
	if err != nil {
		return nil, Plan{}, err
	}
	rows, err := s.rangeRows(ctx, rq.ServerID, p)
	if err != nil {
		return nil, p, err
	}
	series := make([]*apiv1.Series, 0, len(fl))
	for _, f := range fl {
		meta := fields[f]
		sr := &apiv1.Series{Name: meta.name, Unit: meta.unit, Points: make([]*apiv1.Point, len(rows))}
		for i := range rows {
			sr.Points[i] = &apiv1.Point{Time: timestamppb.New(rows[i].Bucket), Value: meta.get(&rows[i])}
		}
		series = append(series, sr)
	}
	if rq.IncludeDisks {
		ds, err := s.diskSeries(ctx, rq.ServerID, p)
		if err != nil {
			return nil, p, err
		}
		series = append(series, ds...)
	}
	return series, p, nil
}

func (s *Store) rangeRows(ctx context.Context, id uuid.UUID, p Plan) ([]bucketRow, error) {
	step := p.Step.Seconds()
	switch p.Source {
	case SourceRaw:
		rows, err := s.q.RangeServerMetricsRaw(ctx, sqlc.RangeServerMetricsRawParams{StepSeconds: step, ServerID: id, FromTime: p.From, ToTime: p.To})
		if err != nil {
			return nil, fmt.Errorf("range query (raw): %w", err)
		}
		return rows, nil
	case Source1m:
		rows, err := s.q.RangeServerMetrics1m(ctx, sqlc.RangeServerMetrics1mParams{StepSeconds: step, ServerID: id, FromTime: p.From, ToTime: p.To})
		if err != nil {
			return nil, fmt.Errorf("range query (1m): %w", err)
		}
		out := make([]bucketRow, len(rows))
		for i, r := range rows {
			out[i] = bucketRow(r)
		}
		return out, nil
	default:
		rows, err := s.q.RangeServerMetrics1h(ctx, sqlc.RangeServerMetrics1hParams{StepSeconds: step, ServerID: id, FromTime: p.From, ToTime: p.To})
		if err != nil {
			return nil, fmt.Errorf("range query (1h): %w", err)
		}
		out := make([]bucketRow, len(rows))
		for i, r := range rows {
			out[i] = bucketRow(r)
		}
		return out, nil
	}
}

// DiskSeriesName returns the series name of a mountpoint.
func DiskSeriesName(mountpoint string) string {
	return "disk_used_percent{mountpoint=" + mountpoint + "}"
}

func (s *Store) diskSeries(ctx context.Context, id uuid.UUID, p Plan) ([]*apiv1.Series, error) {
	type point struct {
		mount string
		t     time.Time
		v     float64
	}
	var pts []point
	from := alignDown(p.From, p.DiskStep)
	if p.DiskSource == SourceRaw {
		rows, err := s.q.RangeDiskUsedPercentRaw(ctx, sqlc.RangeDiskUsedPercentRawParams{StepSeconds: p.DiskStep.Seconds(), ServerID: id, FromTime: from, ToTime: p.To})
		if err != nil {
			return nil, fmt.Errorf("disk range query (raw): %w", err)
		}
		for _, r := range rows {
			pts = append(pts, point{r.Mountpoint, r.Bucket, r.UsedPercent})
		}
	} else {
		rows, err := s.q.RangeDiskUsedPercent1h(ctx, sqlc.RangeDiskUsedPercent1hParams{StepSeconds: p.DiskStep.Seconds(), ServerID: id, FromTime: from, ToTime: p.To})
		if err != nil {
			return nil, fmt.Errorf("disk range query (1h): %w", err)
		}
		for _, r := range rows {
			pts = append(pts, point{r.Mountpoint, r.Bucket, r.UsedPercent})
		}
	}
	// Rows are ordered by mountpoint, then bucket.
	var out []*apiv1.Series
	var cur *apiv1.Series
	curMount := ""
	for _, pt := range pts {
		if cur == nil || pt.mount != curMount {
			cur = &apiv1.Series{Name: DiskSeriesName(pt.mount), Unit: UnitPercent}
			curMount = pt.mount
			out = append(out, cur)
		}
		cur.Points = append(cur.Points, &apiv1.Point{Time: timestamppb.New(pt.t), Value: pt.v})
	}
	return out, nil
}
