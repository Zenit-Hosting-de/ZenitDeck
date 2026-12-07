package k8smonitor

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
)

// BackgroundClients returns the read-only background clientset of a
// cluster (nodes.TunnelClients).
type BackgroundClients interface {
	Background(clusterID uuid.UUID) (kubernetes.Interface, error)
}

// ClusterInfo is a monitored cluster.
type ClusterInfo struct {
	ID           uuid.UUID
	Name         string
	Distribution string
	// Connected: the cluster agent's tunnel is up.
	Connected bool
}

// Collector reads one snapshot of a cluster.
type Collector struct {
	Cfg     Config
	Clients BackgroundClients
	// Metrics reads metrics.k8s.io (k8smetrics.TunnelGetter); nil = no usage.
	Metrics k8smetrics.Getter
}

const pageSize = 500

// Collect reads a snapshot. Failures of the API server make the snapshot
// unreachable; failures of single optional parts (certificates, events,
// metrics) are tolerated.
func (c *Collector) Collect(ctx context.Context, cl ClusterInfo, now time.Time) Snapshot {
	s := Snapshot{ClusterID: cl.ID, ClusterName: cl.Name, Time: now, AgentConnected: cl.Connected}
	if !cl.Connected {
		s.Err = "agent not connected"
		return s
	}
	cs, err := c.Clients.Background(cl.ID)
	if err != nil {
		s.Err = err.Error()
		return s
	}
	v, err := cs.Discovery().ServerVersion()
	if err != nil {
		s.Err = "API server: " + err.Error()
		return s
	}
	s.Reachable, s.Version = true, v.GitVersion

	var errs []error
	nodes, trunc, err := listAll(ctx, c.Cfg.MaxNodes, func(o metav1.ListOptions) ([]corev1.Node, string, error) {
		l, err := cs.CoreV1().Nodes().List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.Continue, nil
	})
	if err != nil {
		// The API server answered the version but not the node list: the
		// background identity or the API server is broken.
		s.Reachable, s.Err = false, "list nodes: "+err.Error()
		return s
	}
	s.Nodes, s.Truncated = nodes, trunc
	if trunc {
		s.Incomplete = append(s.Incomplete, KindNodeNotReady, KindNodePressure)
	}
	s.Distribution = DetectDistribution(ctx, cs, cl.Distribution, nodes)

	pods, trunc, err := listAll(ctx, c.Cfg.MaxPods, func(o metav1.ListOptions) ([]corev1.Pod, string, error) {
		l, err := cs.CoreV1().Pods("").List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.Continue, nil
	})
	errs = append(errs, err)
	s.Pods, s.Truncated = pods, s.Truncated || trunc
	if err != nil || trunc {
		s.Incomplete = append(s.Incomplete, KindPodCrashLoop, KindPodImagePull, KindPodPending, KindPodFailed)
	}

	pvcs, trunc, err := listAll(ctx, c.Cfg.MaxPVCs, func(o metav1.ListOptions) ([]corev1.PersistentVolumeClaim, string, error) {
		l, err := cs.CoreV1().PersistentVolumeClaims("").List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.Continue, nil
	})
	errs = append(errs, err)
	s.PVCs, s.Truncated = pvcs, s.Truncated || trunc
	if err != nil || trunc {
		s.Incomplete = append(s.Incomplete, KindPVCPending)
	}

	events, trunc, err := listAll(ctx, c.Cfg.MaxEvents, func(o metav1.ListOptions) ([]corev1.Event, string, error) {
		o.FieldSelector = "type=" + corev1.EventTypeWarning
		l, err := cs.CoreV1().Events("").List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.Continue, nil
	})
	errs = append(errs, err)
	s.Truncated = s.Truncated || trunc
	if err != nil || trunc {
		s.Incomplete = append(s.Incomplete, KindWarningEvents)
	}
	s.WarningEvents = CountWarningEvents(events, now, c.Cfg.WarningEventsWindow.Duration)

	if c.Cfg.Certificates {
		var complete bool
		s.Certificates, complete = CollectCertificates(ctx, cs, s.Distribution)
		if !complete {
			s.Incomplete = append(s.Incomplete, KindCertExpiry)
		}
	}

	if c.Cfg.Metrics && c.Metrics != nil {
		s.MetricsChecked = true
		s.NodeUsage, s.MetricsErr = k8smetrics.Nodes(ctx, c.Metrics, cl.ID)
		if s.MetricsErr == nil && c.Cfg.PodMetrics {
			pu, err := k8smetrics.Pods(ctx, c.Metrics, cl.ID)
			if err == nil {
				s.PodUsage = limitPodUsage(pu, c.Cfg.MaxPods)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		s.Err = "partial collection: " + err.Error()
	}
	return s
}

// listAll pages through a list up to max items.
func listAll[T any](ctx context.Context, maxItems int, list func(metav1.ListOptions) ([]T, string, error)) ([]T, bool, error) {
	var out []T
	cont := ""
	for {
		if err := ctx.Err(); err != nil {
			return out, false, err
		}
		limit := int64(min(pageSize, maxItems-len(out)+1))
		items, next, err := list(metav1.ListOptions{Limit: limit, Continue: cont})
		if err != nil {
			return out, false, err
		}
		out = append(out, items...)
		if len(out) > maxItems {
			return out[:maxItems], true, nil
		}
		if next == "" {
			return out, false, nil
		}
		cont = next
	}
}

// CountWarningEvents counts the warning events last seen within the window
// (client-side type filter: fake clientsets ignore field selectors).
func CountWarningEvents(events []corev1.Event, now time.Time, window time.Duration) int {
	n := 0
	from := now.Add(-window)
	for i := range events {
		e := &events[i]
		if e.Type != corev1.EventTypeWarning {
			continue
		}
		t := e.LastTimestamp.Time
		if e.Series != nil && !e.Series.LastObservedTime.IsZero() {
			t = e.Series.LastObservedTime.Time
		}
		if t.IsZero() {
			t = e.EventTime.Time
		}
		if t.IsZero() {
			t = e.CreationTimestamp.Time
		}
		if !t.Before(from) && !t.After(now.Add(time.Minute)) {
			n++
		}
	}
	return n
}

func limitPodUsage(m map[k8smetrics.PodKey]k8smetrics.Usage, n int) map[k8smetrics.PodKey]k8smetrics.Usage {
	if len(m) <= n {
		return m
	}
	out := make(map[k8smetrics.PodKey]k8smetrics.Usage, n)
	for k, v := range m {
		if len(out) == n {
			break
		}
		out[k] = v
	}
	return out
}
