package k8smonitor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Metric scopes (k8s_metrics.scope).
const (
	ScopeCluster = "cluster"
	ScopeNode    = "node"
	ScopePod     = "pod"
)

// Metric fields.
const (
	FieldCPUCores               = "cpu_cores"
	FieldMemoryBytes            = "memory_bytes"
	FieldCPUPercent             = "cpu_percent"
	FieldMemoryPercent          = "memory_percent"
	FieldNodesReady             = "nodes_ready"
	FieldPodsRunning            = "pods_running"
	FieldPodsFailing            = "pods_failing"
	FieldWarningEventsPerMinute = "warning_events_per_minute"
)

// fieldUnits are the units of the fields.
var fieldUnits = map[string]string{
	FieldCPUCores: "cores", FieldMemoryBytes: "bytes", FieldCPUPercent: "percent", FieldMemoryPercent: "percent",
	FieldNodesReady: "count", FieldPodsRunning: "count", FieldPodsFailing: "count", FieldWarningEventsPerMinute: "per_minute",
}

// scopeFields are the fields of a scope (first = default order).
var scopeFields = map[string][]string{
	ScopeCluster: {FieldCPUCores, FieldMemoryBytes, FieldCPUPercent, FieldMemoryPercent, FieldNodesReady, FieldPodsRunning,
		FieldPodsFailing, FieldWarningEventsPerMinute},
	ScopeNode: {FieldCPUCores, FieldMemoryBytes, FieldCPUPercent, FieldMemoryPercent},
	ScopePod:  {FieldCPUCores, FieldMemoryBytes},
}

// ErrInvalidQuery marks invalid query parameters.
var ErrInvalidQuery = errors.New("invalid metrics query")

// MetricsQuery is a range query of k8s_metrics.
type MetricsQuery struct {
	ClusterID uuid.UUID
	From, To  time.Time
	// Step (0 = automatic).
	Step  time.Duration
	Scope string
	// Objects: node names or "<namespace>/<pod>" (empty: the MaxSeries
	// busiest objects).
	Objects []string
	// Fields (empty: all fields of the scope).
	Fields []string
}

// Point is one value.
type Point struct {
	Time  time.Time
	Value float64
}

// Series is one field of one object.
type Series struct {
	Field  string
	Object string
	Unit   string
	Points []Point
}

// MetricsResult is the answer of QueryMetrics.
type MetricsResult struct {
	Series    []Series
	Step      time.Duration
	Truncated bool
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidQuery, fmt.Sprintf(format, a...))
}

// PlanStep validates the range and returns the step: at least the
// collection interval and coarse enough for MaxQueryPoints per series.
func (c Config) PlanStep(from, to time.Time, step time.Duration) (time.Duration, error) {
	if from.IsZero() || to.IsZero() || !to.After(from) {
		return 0, invalid("to must be after from")
	}
	if to.Sub(from) > c.MaxQueryRange.Duration {
		return 0, invalid("range longer than %s", c.MaxQueryRange.Duration)
	}
	if step < 0 || step > 31*24*time.Hour {
		return 0, invalid("invalid step")
	}
	minStep := max(c.Interval.Duration, time.Duration(math.Ceil(float64(to.Sub(from))/float64(c.MaxQueryPoints))))
	step = max(step, minStep)
	if r := step % time.Second; r != 0 {
		step += time.Second - r
	}
	return step, nil
}

// QueryMetrics runs a range query.
func (m *Monitor) QueryMetrics(ctx context.Context, q MetricsQuery) (MetricsResult, error) {
	fields, ok := scopeFields[q.Scope]
	if !ok {
		return MetricsResult{}, invalid("unknown scope %q", q.Scope)
	}
	if len(q.Fields) > 0 {
		for _, f := range q.Fields {
			if !slices.Contains(fields, f) {
				return MetricsResult{}, invalid("field %q not available for scope %s", f, q.Scope)
			}
		}
		fields = nil
		for _, f := range q.Fields {
			if !slices.Contains(fields, f) {
				fields = append(fields, f)
			}
		}
	}
	step, err := m.cfg.PlanStep(q.From, q.To, q.Step)
	if err != nil {
		return MetricsResult{}, err
	}
	res := MetricsResult{Step: step}
	objects := slices.Clone(q.Objects)
	switch {
	case q.Scope == ScopeCluster:
		objects = nil
	case len(objects) > m.cfg.MaxSeries:
		return MetricsResult{}, invalid("at most %d objects", m.cfg.MaxSeries)
	case len(objects) == 0:
		top, err := m.d.Store.TopK8sMetricObjects(ctx, sqlc.TopK8sMetricObjectsParams{K8sClusterID: q.ClusterID, Scope: q.Scope,
			FromTime: q.From, ToTime: q.To, MaxObjects: int32(m.cfg.MaxSeries + 1)})
		if err != nil {
			return MetricsResult{}, err
		}
		if len(top) > m.cfg.MaxSeries {
			top, res.Truncated = top[:m.cfg.MaxSeries], true
		}
		if len(top) == 0 {
			return res, nil
		}
		for _, t := range top {
			objects = append(objects, objectName(t.Namespace, t.Name))
		}
	}
	for _, o := range objects {
		if len(o) == 0 || len(o) > 317 {
			return MetricsResult{}, invalid("invalid object name")
		}
	}
	nObj := max(1, len(objects))
	perObj := int(q.To.Sub(q.From)/step) + 2
	rows, err := m.d.Store.RangeK8sMetrics(ctx, sqlc.RangeK8sMetricsParams{StepSeconds: step.Seconds(), K8sClusterID: q.ClusterID,
		Scope: q.Scope, FromTime: q.From, ToTime: q.To, Objects: orEmpty(objects), MaxRows: int32(min(nObj*perObj, 1_000_000))})
	if err != nil {
		return MetricsResult{}, err
	}
	res.Series = BuildSeries(rows, fields)
	return res, nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func objectName(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + "/" + name
}

// BuildSeries turns range rows (ordered by object, bucket) into series per
// object and field.
func BuildSeries(rows []sqlc.RangeK8sMetricsRow, fields []string) []Series {
	var out []Series
	idx := map[string]int{}
	for _, r := range rows {
		obj := objectName(r.Namespace, r.Name)
		for _, f := range fields {
			v, ok := fieldValue(r, f)
			if !ok {
				continue
			}
			k := obj + "\x00" + f
			i, seen := idx[k]
			if !seen {
				i = len(out)
				idx[k] = i
				out = append(out, Series{Field: f, Object: obj, Unit: fieldUnits[f]})
			}
			out[i].Points = append(out[i].Points, Point{Time: r.Bucket.UTC(), Value: v})
		}
	}
	return out
}

func fieldValue(r sqlc.RangeK8sMetricsRow, f string) (float64, bool) {
	switch f {
	case FieldCPUCores:
		return r.CpuCores, true
	case FieldMemoryBytes:
		return r.MemoryBytes, true
	case FieldCPUPercent:
		if r.CpuAllocatableCores <= 0 {
			return 0, false
		}
		return r.CpuCores / r.CpuAllocatableCores * 100, true
	case FieldMemoryPercent:
		if r.MemoryAllocatableBytes <= 0 {
			return 0, false
		}
		return r.MemoryBytes / r.MemoryAllocatableBytes * 100, true
	case FieldNodesReady:
		return r.NodesReady, true
	case FieldPodsRunning:
		return r.PodsRunning, true
	case FieldPodsFailing:
		return r.PodsFailing, true
	case FieldWarningEventsPerMinute:
		return r.WarningEventsPerMinute, true
	}
	return 0, false
}
