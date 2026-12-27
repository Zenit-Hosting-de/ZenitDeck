// Package k8smetrics reads resource usage from the metrics.k8s.io API
// (metrics-server) of a cluster through the tunnel, with the panel's
// read-only background identity. A cluster without metrics-server answers
// 404/503 for the API group; callers treat that as "metrics unavailable"
// (ErrUnavailable), not as an error of the cluster.
//
// The responses are decoded into local types (no dependency on
// k8s.io/metrics) and treated as untrusted: sizes are bounded and quantities
// that do not parse are skipped.
package k8smetrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// API paths of metrics.k8s.io.
const (
	NodesPath = "/apis/metrics.k8s.io/v1beta1/nodes"
	PodsPath  = "/apis/metrics.k8s.io/v1beta1/pods"
)

// MaxResponseBytes bounds a metrics response (large clusters: ~1 KiB per pod).
const MaxResponseBytes = 64 << 20

// ErrUnavailable means the metrics API is not served (metrics-server missing
// or not ready).
var ErrUnavailable = errors.New("metrics.k8s.io is not available (metrics-server missing or not ready)")

// Getter performs GET requests against the API server of a cluster.
type Getter interface {
	// GetRaw returns the body of a successful (200) response. Other status
	// codes return *StatusError.
	GetRaw(ctx context.Context, clusterID uuid.UUID, path string) ([]byte, error)
}

// StatusError is a non-200 response.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("metrics API answered HTTP %d", e.Code) }

// TunnelGetter implements Getter with the background (read-only) identity of
// a tunnel factory.
type TunnelGetter struct{ Factory *tunnel.Factory }

// GetRaw implements Getter.
func (g TunnelGetter) GetRaw(ctx context.Context, clusterID uuid.UUID, path string) ([]byte, error) {
	if g.Factory == nil {
		return nil, errors.New("tunnel factory unavailable")
	}
	cfg := g.Factory.BackgroundConfig(clusterID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Host+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := cfg.Transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, &StatusError{Code: resp.StatusCode}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxResponseBytes {
		return nil, errors.New("metrics response too large")
	}
	return b, nil
}

// Usage is the usage of a node or pod (sum over its containers).
type Usage struct {
	CPUCores    float64
	MemoryBytes int64
	Time        time.Time
}

// PodKey identifies a pod.
type PodKey struct{ Namespace, Name string }

type objectMeta struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

type usageMap map[string]string

type nodeMetricsList struct {
	Items []struct {
		Metadata  objectMeta `json:"metadata"`
		Timestamp time.Time  `json:"timestamp"`
		Usage     usageMap   `json:"usage"`
	} `json:"items"`
}

type podMetricsList struct {
	Items []struct {
		Metadata   objectMeta `json:"metadata"`
		Timestamp  time.Time  `json:"timestamp"`
		Containers []struct {
			Name  string   `json:"name"`
			Usage usageMap `json:"usage"`
		} `json:"containers"`
	} `json:"items"`
}

var (
	maxCPUQuantity = resource.NewQuantity(math.MaxInt64/1000, resource.DecimalSI)
	maxMemQuantity = resource.NewQuantity(math.MaxInt64, resource.DecimalSI)
)

func (u usageMap) parse() (cpu float64, mem int64, ok bool) {
	c, err1 := resource.ParseQuantity(u["cpu"])
	m, err2 := resource.ParseQuantity(u["memory"])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	if c.Sign() < 0 || m.Sign() < 0 || c.Cmp(*maxCPUQuantity) > 0 || m.Cmp(*maxMemQuantity) > 0 {
		return 0, 0, false
	}
	cpu = float64(c.MilliValue()) / 1000
	if math.IsNaN(cpu) || math.IsInf(cpu, 0) {
		return 0, 0, false
	}
	return cpu, m.Value(), true
}

// ParseNodes decodes a NodeMetricsList.
func ParseNodes(b []byte) (map[string]Usage, error) {
	var l nodeMetricsList
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("decode node metrics: %w", err)
	}
	out := make(map[string]Usage, len(l.Items))
	for _, it := range l.Items {
		cpu, mem, ok := it.Usage.parse()
		if !ok || it.Metadata.Name == "" || !textutil.IsClean(it.Metadata.Name) || cpu < 0 || mem < 0 {
			continue
		}
		out[it.Metadata.Name] = Usage{CPUCores: cpu, MemoryBytes: mem, Time: it.Timestamp}
	}
	return out, nil
}

// ParsePods decodes a PodMetricsList (container usage summed per pod).
func ParsePods(b []byte) (map[PodKey]Usage, error) {
	var l podMetricsList
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("decode pod metrics: %w", err)
	}
	out := make(map[PodKey]Usage, len(l.Items))
	for _, it := range l.Items {
		if it.Metadata.Name == "" || it.Metadata.Namespace == "" ||
			!textutil.IsClean(it.Metadata.Name) || !textutil.IsClean(it.Metadata.Namespace) {
			continue
		}
		var u Usage
		u.Time = it.Timestamp
		for _, c := range it.Containers {
			cpu, mem, ok := c.Usage.parse()
			if !ok || cpu < 0 || mem < 0 {
				continue
			}
			u.CPUCores += cpu
			if mem > math.MaxInt64-u.MemoryBytes {
				u.MemoryBytes = math.MaxInt64
			} else {
				u.MemoryBytes += mem
			}
		}
		out[PodKey{it.Metadata.Namespace, it.Metadata.Name}] = u
	}
	return out, nil
}

// classify maps "not served" answers to ErrUnavailable.
func classify(err error) error {
	var se *StatusError
	if errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusServiceUnavailable) {
		return ErrUnavailable
	}
	return err
}

// Nodes returns the usage per node.
func Nodes(ctx context.Context, g Getter, clusterID uuid.UUID) (map[string]Usage, error) {
	b, err := g.GetRaw(ctx, clusterID, NodesPath)
	if err != nil {
		return nil, classify(err)
	}
	return ParseNodes(b)
}

// Pods returns the usage per pod.
func Pods(ctx context.Context, g Getter, clusterID uuid.UUID) (map[PodKey]Usage, error) {
	b, err := g.GetRaw(ctx, clusterID, PodsPath)
	if err != nil {
		return nil, classify(err)
	}
	return ParsePods(b)
}
