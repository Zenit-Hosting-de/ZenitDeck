package metrics

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/logthrottle"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	// DefaultMaxTrackedServers bounds Ingester's per-server state map (budgets
	// and reject-log throttles) even if Forget is missed.
	DefaultMaxTrackedServers = 10000
	serverStateIdleTTL       = 30 * time.Minute
	serverStateGCEvery       = 10 * time.Minute
	maxRejectedLogErrLen     = 512
)

// TxBeginner is satisfied by *pgxpool.Pool and pgx.Tx.
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

type serverState struct {
	id        uuid.UUID
	limiter   *rate.Limiter
	rejectLog *logthrottle.Window
	seen      time.Time
}

// Ingester validates and stores MetricsBatch messages of agents and publishes
// the newest sample to the hub.
type Ingester struct {
	db         TxBeginner
	hub        *Hub
	cfg        Config
	log        *slog.Logger
	now        func() time.Time
	maxServers int

	mu         sync.Mutex
	servers    map[uuid.UUID]*list.Element // value: *serverState
	serversLRU *list.List                  // front: most recently seen
	lastGC     time.Time
}

// NewIngester returns an ingester. hub may be nil.
func NewIngester(db TxBeginner, hub *Hub, cfg Config, log *slog.Logger) *Ingester {
	return &Ingester{
		db:         db,
		hub:        hub,
		cfg:        cfg,
		log:        log,
		now:        time.Now,
		maxServers: DefaultMaxTrackedServers,
		servers:    map[uuid.UUID]*list.Element{},
		serversLRU: list.New(),
	}
}

func (in *Ingester) serverStateLocked(serverID uuid.UUID, now time.Time) *serverState {
	if in.lastGC.IsZero() {
		in.lastGC = now
	} else if now.Before(in.lastGC) {
		in.lastGC = now
	} else if now.Sub(in.lastGC) > serverStateGCEvery {
		in.gcServersLocked(now)
	}
	if el, ok := in.servers[serverID]; ok {
		in.serversLRU.MoveToFront(el)
		st := el.Value.(*serverState)
		st.seen = now
		return st
	}
	limit := max(in.maxServers, 1)
	for len(in.servers) >= limit {
		back := in.serversLRU.Back()
		if back == nil {
			break
		}
		in.removeServerLocked(back)
	}
	st := &serverState{id: serverID, seen: now}
	el := in.serversLRU.PushFront(st)
	in.servers[serverID] = el
	return st
}

// gcServersLocked removes idle entries whose ingest budget has refilled and
// whose reject-log window has elapsed, so GC cannot grant fresh quota early.
func (in *Ingester) gcServersLocked(now time.Time) {
	idleTTL := max(serverStateIdleTTL, in.cfg.RejectedLogInterval.Duration)
	for el := in.serversLRU.Back(); el != nil; {
		st := el.Value.(*serverState)
		if now.Sub(st.seen) <= idleTTL {
			break
		}
		prev := el.Prev()
		if st.limiter == nil || st.limiter.TokensAt(now) >= float64(in.cfg.IngestBurstRows) {
			in.removeServerLocked(el)
		}
		el = prev
	}
	in.lastGC = now
}

func (in *Ingester) removeServerLocked(el *list.Element) {
	in.serversLRU.Remove(el)
	delete(in.servers, el.Value.(*serverState).id)
}

// allowRows takes n rows from the server's ingest budget.
func (in *Ingester) allowRows(serverID uuid.UUID, n int, now time.Time) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	st := in.serverStateLocked(serverID, now)
	if st.limiter == nil {
		st.limiter = rate.NewLimiter(rate.Limit(float64(in.cfg.IngestRowsPerMinute)/60), in.cfg.IngestBurstRows)
	}
	return st.limiter.AllowN(now, n)
}

// Forget drops the ingest budget and reject-log window of a deleted server.
func (in *Ingester) Forget(serverID uuid.UUID) {
	in.mu.Lock()
	if el, ok := in.servers[serverID]; ok {
		in.removeServerLocked(el)
	}
	in.mu.Unlock()
}

// logRejected is the only log site for rejected samples. Rejections are
// caused by agent input, so at most one record per server and
// metrics.rejected_log_interval is written; it carries the number of batches
// with rejections that were not logged since the previous record
// (suppressed_batches) and the rejected samples of all batches since then,
// including this one (rejected_total).
func (in *Ingester) logRejected(serverID uuid.UUID, res Result, now time.Time) {
	if in.log == nil {
		return
	}
	in.mu.Lock()
	st := in.serverStateLocked(serverID, now)
	if st.rejectLog == nil {
		st.rejectLog = logthrottle.New(in.cfg.RejectedLogInterval.Duration, 1)
	}
	w := st.rejectLog
	in.mu.Unlock()
	ok, suppressed, suppressedRejected := w.Allow(now, int64(res.Rejected))
	if !ok {
		return
	}
	firstErr := ""
	if res.FirstError != nil {
		firstErr = textutil.Clean(res.FirstError.Error(), maxRejectedLogErrLen)
	}
	in.log.Warn("metrics samples rejected", "server_id", serverID, "rejected", res.Rejected, "accepted", res.Accepted,
		"first_error", firstErr, "suppressed_batches", suppressed, "rejected_total", suppressedRejected+int64(res.Rejected))
}

// Result summarizes an ingested batch.
type Result struct {
	// Accepted samples passed validation (some may have been duplicates of
	// already stored samples, which are ignored).
	Accepted int
	// Rejected samples failed validation and were dropped.
	Rejected int
	// Inserted is the number of new server_metrics rows.
	Inserted int64
	// FirstError describes the first rejected sample.
	FirstError error
}

// Ingest validates the batch of the (authenticated) server and stores all valid
// samples in one transaction. Invalid samples are dropped individually; a batch
// with more than MaxSamplesPerBatch samples is rejected as a whole with
// ErrBatchTooLarge. The error is non-nil only for oversized batches and
// database failures.
func (in *Ingester) Ingest(ctx context.Context, serverID uuid.UUID, batch *agentv1.MetricsBatch) (Result, error) {
	var res Result
	samples := batch.GetSamples()
	if len(samples) == 0 {
		return res, nil
	}
	if len(samples) > in.cfg.MaxSamplesPerBatch {
		return res, fmt.Errorf("%w (%d > %d samples)", ErrBatchTooLarge, len(samples), in.cfg.MaxSamplesPerBatch)
	}
	if n := proto.Size(batch); n > in.cfg.MaxBatchBytes {
		return res, fmt.Errorf("%w (%d > %d bytes)", ErrBatchTooLarge, n, in.cfg.MaxBatchBytes)
	}

	now := in.now()
	v := validator{cfg: in.cfg, now: now}
	checked := make([]validSample, 0, len(samples))
	reject := func(err error) {
		res.Rejected++
		if res.FirstError == nil {
			res.FirstError = err
		}
	}
	for _, s := range samples {
		vs, err := v.check(s)
		if err != nil {
			reject(err)
			continue
		}
		checked = append(checked, vs)
	}
	// Samples closer together than MinSampleSpacing (including exact
	// duplicates) are dropped, keeping the earliest.
	sort.SliceStable(checked, func(i, j int) bool { return checked[i].time.Before(checked[j].time) })
	valid := make([]validSample, 0, len(checked))
	rows := 0
	for _, vs := range checked {
		if len(valid) > 0 {
			if prev := valid[len(valid)-1].time; vs.time.Sub(prev) < in.cfg.MinSampleSpacing.Duration || vs.time.Equal(prev) {
				reject(fmt.Errorf("sample time %s too close to the previous sample", vs.time.Format(time.RFC3339Nano)))
				continue
			}
		}
		valid = append(valid, vs)
		rows += 1 + len(vs.disks) + len(vs.nets)
	}
	res.Accepted = len(valid)
	if res.Rejected > 0 {
		in.logRejected(serverID, res, now)
	}
	if len(valid) == 0 {
		return res, nil
	}
	if !in.allowRows(serverID, rows, now) {
		res.Rejected, res.Accepted = len(samples), 0
		return res, fmt.Errorf("%w (%d rows)", ErrRateLimited, rows)
	}

	p := buildParams(serverID, valid)
	var inserted int64
	err := pgx.BeginFunc(ctx, in.db, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		n, err := q.InsertServerMetrics(ctx, p.metrics)
		if err != nil {
			return fmt.Errorf("insert server metrics: %w", err)
		}
		inserted = n
		if len(p.disks.Times) > 0 {
			if _, err := q.InsertServerDiskMetrics(ctx, p.disks); err != nil {
				return fmt.Errorf("insert disk metrics: %w", err)
			}
		}
		if len(p.nets.Times) > 0 {
			if _, err := q.InsertServerNetMetrics(ctx, p.nets); err != nil {
				return fmt.Errorf("insert net metrics: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	res.Inserted = inserted

	if in.hub != nil {
		newest := valid[0]
		for _, vs := range valid[1:] {
			if vs.time.After(newest.time) {
				newest = vs
			}
		}
		in.hub.Publish(serverID, newest.normalized())
	}
	return res, nil
}

type insertParams struct {
	metrics sqlc.InsertServerMetricsParams
	disks   sqlc.InsertServerDiskMetricsParams
	nets    sqlc.InsertServerNetMetricsParams
}

// buildParams converts validated samples into the column arrays of the batch
// inserts. Values were range checked, so the integer conversions cannot overflow.
func buildParams(serverID uuid.UUID, valid []validSample) insertParams {
	n := len(valid)
	m := sqlc.InsertServerMetricsParams{
		ServerID:           serverID,
		Times:              make([]time.Time, 0, n),
		Cpu:                make([]float64, 0, n),
		CpuIowait:          make([]float64, 0, n),
		CpuSteal:           make([]float64, 0, n),
		Load1:              make([]float64, 0, n),
		Load5:              make([]float64, 0, n),
		Load15:             make([]float64, 0, n),
		MemTotal:           make([]int64, 0, n),
		MemUsed:            make([]int64, 0, n),
		MemAvailable:       make([]int64, 0, n),
		SwapTotal:          make([]int64, 0, n),
		SwapUsed:           make([]int64, 0, n),
		NetRx:              make([]float64, 0, n),
		NetTx:              make([]float64, 0, n),
		DiskRead:           make([]float64, 0, n),
		DiskWrite:          make([]float64, 0, n),
		DiskUsedPercentMax: make([]float64, 0, n),
		Uptime:             make([]int64, 0, n),
		Processes:          make([]int32, 0, n),
	}
	d := sqlc.InsertServerDiskMetricsParams{ServerID: serverID}
	nt := sqlc.InsertServerNetMetricsParams{ServerID: serverID}
	for _, v := range valid {
		s := v.s
		m.Times = append(m.Times, v.time)
		m.Cpu = append(m.Cpu, v.cpu)
		m.CpuIowait = append(m.CpuIowait, v.iowait)
		m.CpuSteal = append(m.CpuSteal, v.steal)
		m.Load1 = append(m.Load1, s.GetLoad1())
		m.Load5 = append(m.Load5, s.GetLoad5())
		m.Load15 = append(m.Load15, s.GetLoad15())
		m.MemTotal = append(m.MemTotal, int64(s.GetMemTotalBytes()))
		m.MemUsed = append(m.MemUsed, int64(s.GetMemUsedBytes()))
		m.MemAvailable = append(m.MemAvailable, int64(s.GetMemAvailableBytes()))
		m.SwapTotal = append(m.SwapTotal, int64(s.GetSwapTotalBytes()))
		m.SwapUsed = append(m.SwapUsed, int64(s.GetSwapUsedBytes()))
		m.NetRx = append(m.NetRx, v.netRx)
		m.NetTx = append(m.NetTx, v.netTx)
		m.DiskRead = append(m.DiskRead, s.GetDiskReadBytesPerSec())
		m.DiskWrite = append(m.DiskWrite, s.GetDiskWriteBytesPerSec())
		m.DiskUsedPercentMax = append(m.DiskUsedPercentMax, v.diskUsedPercentMax)
		m.Uptime = append(m.Uptime, int64(s.GetUptimeSeconds()))
		m.Processes = append(m.Processes, int32(s.GetProcessCount()))

		for _, disk := range v.disks {
			d.Times = append(d.Times, v.time)
			d.Mountpoints = append(d.Mountpoints, disk.GetMountpoint())
			d.Devices = append(d.Devices, disk.GetDevice())
			d.Fstypes = append(d.Fstypes, disk.GetFstype())
			d.Totals = append(d.Totals, int64(disk.GetTotalBytes()))
			d.Used = append(d.Used, int64(disk.GetUsedBytes()))
			d.InodesTotal = append(d.InodesTotal, int64(disk.GetInodesTotal()))
			d.InodesUsed = append(d.InodesUsed, int64(disk.GetInodesUsed()))
		}
		for _, ni := range v.nets {
			nt.Times = append(nt.Times, v.time)
			nt.Interfaces = append(nt.Interfaces, ni.GetInterface())
			nt.Rx = append(nt.Rx, ni.GetRxBytesPerSec())
			nt.Tx = append(nt.Tx, ni.GetTxBytesPerSec())
			nt.RxErrors = append(nt.RxErrors, int64(ni.GetRxErrors()))
			nt.TxErrors = append(nt.TxErrors, int64(ni.GetTxErrors()))
		}
	}
	return insertParams{metrics: m, disks: d, nets: nt}
}
