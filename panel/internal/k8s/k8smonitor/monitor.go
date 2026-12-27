package k8smonitor

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Store is the database access of the monitor (*sqlc.Queries).
type Store interface {
	ListK8sClustersForMonitoring(ctx context.Context) ([]sqlc.ListK8sClustersForMonitoringRow, error)
	UpsertK8sClusterHealth(ctx context.Context, arg sqlc.UpsertK8sClusterHealthParams) error
	ListK8sClusterHealth(ctx context.Context) ([]sqlc.K8sClusterHealth, error)
	InsertK8sMetrics(ctx context.Context, arg sqlc.InsertK8sMetricsParams) (int64, error)
	RangeK8sMetrics(ctx context.Context, arg sqlc.RangeK8sMetricsParams) ([]sqlc.RangeK8sMetricsRow, error)
	TopK8sMetricObjects(ctx context.Context, arg sqlc.TopK8sMetricObjectsParams) ([]sqlc.TopK8sMetricObjectsRow, error)
}

// SnapshotCollector reads a snapshot (*Collector).
type SnapshotCollector interface {
	Collect(ctx context.Context, cl ClusterInfo, now time.Time) Snapshot
}

// Deps are the dependencies of the monitor.
type Deps struct {
	Store     Store
	Collector SnapshotCollector
	// Connected reports whether the cluster agent's tunnel is up
	// (agentconn registry / k8s cluster service).
	Connected func(clusterID uuid.UUID) bool
	Log       *slog.Logger
	Now       func() time.Time
}

type entry struct {
	health Health
	// all problems (not truncated) for the alert rules.
	all []Problem
	// live: collected by this process (not loaded from the database).
	live bool
}

// Monitor collects and serves the cluster health.
type Monitor struct {
	cfg Config
	d   Deps

	mu     sync.RWMutex
	latest map[uuid.UUID]*entry
	subs   map[uuid.UUID]map[chan Health]struct{}
}

// New validates the configuration and returns a monitor.
func New(cfg Config, d Deps) (*Monitor, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Store == nil || d.Collector == nil || d.Log == nil {
		return nil, errors.New("k8smonitor: store, collector and logger are required")
	}
	if d.Connected == nil {
		d.Connected = func(uuid.UUID) bool { return false }
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Monitor{cfg: cfg, d: d, latest: map[uuid.UUID]*entry{}, subs: map[uuid.UUID]map[chan Health]struct{}{}}, nil
}

// Config returns the configuration.
func (m *Monitor) Config() Config { return m.cfg }

// Load reads the persisted health (call before serving).
func (m *Monitor) Load(ctx context.Context) error {
	rows, err := m.d.Store.ListK8sClusterHealth(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range rows {
		var h Health
		if err := json.Unmarshal(r.Health, &h); err != nil {
			m.d.Log.Warn("k8s health: invalid stored document", "cluster", r.K8sClusterID, "err", err)
			continue
		}
		h.ClusterID, h.State, h.CheckedAt = r.K8sClusterID, r.State, r.CheckedAt
		if _, ok := m.latest[r.K8sClusterID]; !ok {
			m.latest[r.K8sClusterID] = &entry{health: h, all: h.Problems}
		}
	}
	return nil
}

// Run loads the stored health and collects every interval until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	if err := m.Load(ctx); err != nil && ctx.Err() == nil {
		m.d.Log.Warn("k8s monitoring: load stored health", "err", err)
	}
	if !m.cfg.Enabled {
		return
	}
	t := time.NewTicker(m.cfg.Interval.Duration)
	defer t.Stop()
	for {
		if err := m.Tick(ctx); err != nil && ctx.Err() == nil {
			m.d.Log.Warn("k8s monitoring round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick collects all clusters once (Concurrency in parallel).
func (m *Monitor) Tick(ctx context.Context) error {
	clusters, err := m.d.Store.ListK8sClustersForMonitoring(ctx)
	if err != nil {
		return err
	}
	present := map[uuid.UUID]bool{}
	sem := make(chan struct{}, m.cfg.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for _, c := range clusters {
		present[c.ID] = true
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := m.collectOne(ctx, ClusterInfo{ID: c.ID, Name: c.Name, Distribution: c.Distribution, Connected: m.d.Connected(c.ID)}); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	m.mu.Lock()
	for id := range m.latest {
		if !present[id] {
			delete(m.latest, id)
			m.closeSubsLocked(id)
		}
	}
	m.mu.Unlock()
	return errors.Join(errs...)
}

func (m *Monitor) collectOne(ctx context.Context, cl ClusterInfo) error {
	cctx, cancel := context.WithTimeout(ctx, m.cfg.CollectTimeout.Duration)
	defer cancel()
	now := m.d.Now().UTC()
	snap := m.d.Collector.Collect(cctx, cl, now)
	h, all := Classify(m.cfg, snap)

	m.mu.Lock()
	m.latest[cl.ID] = &entry{health: h, all: all, live: true}
	for ch := range m.subs[cl.ID] {
		select {
		case ch <- h:
		default: // slow watcher: replace the queued value
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- h:
			default:
			}
		}
	}
	m.mu.Unlock()

	doc, err := json.Marshal(h)
	if err != nil {
		return err
	}
	var errs []error
	if err := m.d.Store.UpsertK8sClusterHealth(ctx, sqlc.UpsertK8sClusterHealthParams{K8sClusterID: cl.ID, State: h.State,
		CheckedAt: h.CheckedAt, Health: doc}); err != nil {
		errs = append(errs, err)
	}
	if p, ok := MetricRows(snap, h); ok {
		if _, err := m.d.Store.InsertK8sMetrics(ctx, p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// MetricRows builds the k8s_metrics rows of a collection: one cluster row
// (counts; usage when metrics are available), one row per node and pod with
// usage. Unreachable clusters write nothing (gaps in the charts).
func MetricRows(s Snapshot, h Health) (sqlc.InsertK8sMetricsParams, bool) {
	if !s.Reachable || !s.AgentConnected {
		return sqlc.InsertK8sMetricsParams{}, false
	}
	p := sqlc.InsertK8sMetricsParams{Time: s.Time, K8sClusterID: s.ClusterID}
	add := func(scope, ns, name string, cpu float64, mem int64, cpuAlloc float64, memAlloc int64, nt, nr, pr, pf int, ev float64) {
		p.Scopes = append(p.Scopes, scope)
		p.Namespaces = append(p.Namespaces, ns)
		p.Names = append(p.Names, name)
		p.CpuCores = append(p.CpuCores, cpu)
		p.MemoryBytes = append(p.MemoryBytes, mem)
		p.CpuAllocatableCores = append(p.CpuAllocatableCores, cpuAlloc)
		p.MemoryAllocatableBytes = append(p.MemoryAllocatableBytes, memAlloc)
		p.NodesTotal = append(p.NodesTotal, int32(nt))
		p.NodesReady = append(p.NodesReady, int32(nr))
		p.PodsRunning = append(p.PodsRunning, int32(pr))
		p.PodsFailing = append(p.PodsFailing, int32(pf))
		p.WarningEventsPerMinute = append(p.WarningEventsPerMinute, ev)
	}
	add(ScopeCluster, "", "", h.CPUUsageCores, h.MemoryUsageBytes, h.CPUAllocatableCores, h.MemoryAllocatableBytes,
		h.NodesTotal, h.NodesReady, h.PodsRunning, h.PodsFailing, h.WarningEventsPerMinute)
	if h.MetricsAvailable {
		alloc := map[string][2]float64{}
		for i := range s.Nodes {
			n := &s.Nodes[i]
			alloc[n.Name] = [2]float64{float64(n.Status.Allocatable.Cpu().MilliValue()) / 1000, float64(n.Status.Allocatable.Memory().Value())}
		}
		names := make([]string, 0, len(s.NodeUsage))
		for n := range s.NodeUsage {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			u, a := s.NodeUsage[n], alloc[n]
			add(ScopeNode, "", n, u.CPUCores, u.MemoryBytes, a[0], int64(a[1]), 0, 0, 0, 0, 0)
		}
		for k, u := range s.PodUsage {
			add(ScopePod, k.Namespace, k.Name, u.CPUCores, u.MemoryBytes, 0, 0, 0, 0, 0, 0, 0)
		}
	}
	return p, true
}

// Health returns the latest health of a cluster (ok false: never collected).
func (m *Monitor) Health(id uuid.UUID) (Health, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e := m.latest[id]
	if e == nil {
		return Health{ClusterID: id, State: StateUnknown}, false
	}
	return e.health, true
}

// All returns the latest health of all clusters.
func (m *Monitor) All() []Health {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Health, 0, len(m.latest))
	for _, e := range m.latest {
		out = append(out, e.health)
	}
	slices.SortFunc(out, func(a, b Health) int { return compareStr(a.ClusterName, b.ClusterName) })
	return out
}

// ProblemFilter filters Problems.
type ProblemFilter struct {
	MinSeverity string
	Kinds       []string
}

// Problems returns the problems of a cluster (the stored, possibly
// truncated list) with checked time and truncation.
func (m *Monitor) Problems(id uuid.UUID, f ProblemFilter) ([]Problem, time.Time, bool) {
	m.mu.RLock()
	e := m.latest[id]
	m.mu.RUnlock()
	if e == nil {
		return nil, time.Time{}, false
	}
	minRank := SeverityRank(f.MinSeverity)
	var out []Problem
	for _, p := range e.health.Problems {
		if SeverityRank(p.Severity) < minRank || (len(f.Kinds) > 0 && !slices.Contains(f.Kinds, p.Kind)) {
			continue
		}
		out = append(out, p)
	}
	return out, e.health.CheckedAt, e.health.Truncated
}

// Subscribe returns a channel receiving every new health of the cluster
// (buffer 1: a slow reader sees the newest) and a cancel function.
func (m *Monitor) Subscribe(id uuid.UUID) (<-chan Health, func()) {
	ch := make(chan Health, 1)
	m.mu.Lock()
	if m.subs[id] == nil {
		m.subs[id] = map[chan Health]struct{}{}
	}
	m.subs[id][ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.subs[id], ch)
		if len(m.subs[id]) == 0 {
			delete(m.subs, id)
		}
		m.mu.Unlock()
	}
}

// closeSubsLocked closes and removes all subscriber channels of id.
// Callers must hold m.mu. Removing the entry under m.mu guarantees each
// channel is closed at most once even if ForgetCluster, Tick and cancel race,
// and prevents collectOne from sending on a closed channel.
func (m *Monitor) closeSubsLocked(id uuid.UUID) {
	for ch := range m.subs[id] {
		close(ch)
	}
	delete(m.subs, id)
}

// ForgetCluster removes the cached health and closes and removes all
// subscriber channels of a deleted cluster.
func (m *Monitor) ForgetCluster(id uuid.UUID) {
	m.mu.Lock()
	delete(m.latest, id)
	m.closeSubsLocked(id)
	m.mu.Unlock()
}

// K8sClusterStates implements alerts.K8sSource: the problems of every
// cluster collected by this process within stale_after.
func (m *Monitor) K8sClusterStates(context.Context) ([]alerts.K8sClusterState, error) {
	now := m.d.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]alerts.K8sClusterState, 0, len(m.latest))
	for id, e := range m.latest {
		st := alerts.K8sClusterState{ClusterID: id, ClusterName: e.health.ClusterName,
			Known: e.live && now.Sub(e.health.CheckedAt) <= m.cfg.StaleAfter.Duration,
			// Problem and finding kinds share their names.
			Incomplete: slices.Clone(e.health.Incomplete)}
		for _, p := range e.all {
			f := alerts.K8sFinding{Kind: p.Kind, Namespace: p.Namespace, Name: p.Name, Reason: p.Reason, Message: p.Message, Value: p.Value}
			switch p.Kind {
			case KindNodeNotReady, KindPodPending, KindPVCPending:
				f.Since = p.Since // reliable start of the condition
			}
			st.Findings = append(st.Findings, f)
		}
		out = append(out, st)
	}
	return out, nil
}

func compareStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
