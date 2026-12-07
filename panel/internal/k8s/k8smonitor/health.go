package k8smonitor

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Health states.
const (
	StateUnknown     = "unknown"
	StateHealthy     = "healthy"
	StateWarning     = "warning"
	StateCritical    = "critical"
	StateUnreachable = "unreachable"
)

// Severities.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Problem kinds (equal to the alerts.Finding* kinds where those exist).
const (
	KindClusterUnreachable = "cluster_unreachable"
	KindNodeNotReady       = "node_not_ready"
	KindNodePressure       = "node_pressure"
	KindPodCrashLoop       = "pod_crashloop"
	KindPodImagePull       = "pod_image_pull"
	KindPodPending         = "pod_pending"
	KindPodFailed          = "pod_failed"
	KindPVCPending         = "pvc_pending"
	KindWarningEvents      = "warning_events"
	KindCertExpiry         = "cert_expiry"
	KindMetricsUnavailable = "metrics_unavailable"
)

// ProblemKinds lists all kinds.
var ProblemKinds = []string{KindClusterUnreachable, KindNodeNotReady, KindNodePressure, KindPodCrashLoop, KindPodImagePull,
	KindPodPending, KindPodFailed, KindPVCPending, KindWarningEvents, KindCertExpiry, KindMetricsUnavailable}

// SeverityRank orders severities (unknown = -1).
func SeverityRank(s string) int {
	switch s {
	case SeverityInfo:
		return 0
	case SeverityWarning:
		return 1
	case SeverityCritical:
		return 2
	}
	return -1
}

// Problem is one problem of a cluster.
type Problem struct {
	Kind      string    `json:"kind"`
	Severity  string    `json:"severity"`
	Namespace string    `json:"namespace,omitempty"`
	Name      string    `json:"name,omitempty"`
	Node      string    `json:"node,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Message   string    `json:"message,omitempty"`
	Since     time.Time `json:"since,omitzero"`
	// Value: restarts (pods), days left (certificates), events per minute.
	Value float64 `json:"value,omitempty"`
}

// Certificate is a certificate found by the expiry heuristics.
type Certificate struct {
	Source   string    `json:"source"`
	Subject  string    `json:"subject"`
	NotAfter time.Time `json:"not_after"`
	DaysLeft int       `json:"days_left"`
	IsCA     bool      `json:"is_ca"`
}

// Health is the classified state of a cluster (stored as JSON in
// k8s_cluster_health.health).
type Health struct {
	ClusterID              uuid.UUID      `json:"cluster_id"`
	ClusterName            string         `json:"cluster_name"`
	State                  string         `json:"state"`
	CheckedAt              time.Time      `json:"checked_at"`
	AgentConnected         bool           `json:"agent_connected"`
	APIServerReachable     bool           `json:"api_server_reachable"`
	Error                  string         `json:"error,omitempty"`
	KubernetesVersion      string         `json:"kubernetes_version,omitempty"`
	Distribution           string         `json:"distribution,omitempty"`
	NodesTotal             int            `json:"nodes_total"`
	NodesReady             int            `json:"nodes_ready"`
	NodesUnschedulable     int            `json:"nodes_unschedulable"`
	PodsTotal              int            `json:"pods_total"`
	PodsRunning            int            `json:"pods_running"`
	PodsPending            int            `json:"pods_pending"`
	PodsFailing            int            `json:"pods_failing"`
	PVCsPending            int            `json:"pvcs_pending"`
	WarningEventsPerMinute float64        `json:"warning_events_per_minute"`
	MetricsAvailable       bool           `json:"metrics_available"`
	MetricsError           string         `json:"metrics_error,omitempty"`
	CPUUsageCores          float64        `json:"cpu_usage_cores"`
	CPUAllocatableCores    float64        `json:"cpu_allocatable_cores"`
	MemoryUsageBytes       int64          `json:"memory_usage_bytes"`
	MemoryAllocatableBytes int64          `json:"memory_allocatable_bytes"`
	Certificates           []Certificate  `json:"certificates,omitempty"`
	Problems               []Problem      `json:"problems,omitempty"`
	ProblemCounts          map[string]int `json:"problem_counts,omitempty"`
	ProblemsTotal          int            `json:"problems_total"`
	// Truncated: lists were cut at the configured limits.
	Truncated bool `json:"truncated,omitempty"`
	// Incomplete lists the problem kinds that could not be fully evaluated
	// (cluster unreachable, a list failed or was truncated): their absence
	// does not mean the condition is gone.
	Incomplete []string `json:"incomplete_kinds,omitempty"`
}

// Snapshot is the raw data of one collection.
type Snapshot struct {
	ClusterID      uuid.UUID
	ClusterName    string
	Time           time.Time
	AgentConnected bool
	// Reachable: the API server answered.
	Reachable    bool
	Err          string
	Version      string
	Distribution string
	Nodes        []corev1.Node
	Pods         []corev1.Pod
	PVCs         []corev1.PersistentVolumeClaim
	// WarningEvents are the warning events last seen within the window.
	WarningEvents int
	Certificates  []Certificate
	// MetricsChecked: metrics.k8s.io was queried (MetricsErr nil = available).
	MetricsChecked bool
	MetricsErr     error
	NodeUsage      map[string]k8smetrics.Usage
	PodUsage       map[k8smetrics.PodKey]k8smetrics.Usage
	Truncated      bool
	// Incomplete are the problem kinds whose data failed or was truncated.
	Incomplete []string
}

// Pod waiting reasons classified as problems.
var podReasonKinds = map[string]string{
	"CrashLoopBackOff":           KindPodCrashLoop,
	"ImagePullBackOff":           KindPodImagePull,
	"ErrImagePull":               KindPodImagePull,
	"InvalidImageName":           KindPodImagePull,
	"ErrImageNeverPull":          KindPodImagePull,
	"CreateContainerConfigError": KindPodFailed,
	"CreateContainerError":       KindPodFailed,
	"RunContainerError":          KindPodFailed,
}

var pressureConditions = []corev1.NodeConditionType{corev1.NodeMemoryPressure, corev1.NodeDiskPressure, corev1.NodePIDPressure,
	corev1.NodeNetworkUnavailable}

func clip(s string, n int) string { return textutil.Clean(s, n) }

// Classify turns a snapshot into the cluster health. It is pure (the clock
// is the snapshot time). All problems are returned as the second value (for
// the alert rules); Health.Problems is cut at MaxProblems.
func Classify(cfg Config, s Snapshot) (Health, []Problem) {
	h := Health{ClusterID: s.ClusterID, ClusterName: s.ClusterName, CheckedAt: s.Time, AgentConnected: s.AgentConnected,
		APIServerReachable: s.Reachable, Error: clip(s.Err, 500), KubernetesVersion: clip(s.Version, 64),
		Distribution: s.Distribution, Truncated: s.Truncated, ProblemCounts: map[string]int{}}
	var all []Problem
	add := func(p Problem) {
		p.Message, p.Reason = clip(p.Message, 500), clip(p.Reason, 128)
		all = append(all, p)
	}
	if !s.AgentConnected || !s.Reachable {
		msg := s.Err
		if !s.AgentConnected {
			msg = "Agent-Verbindung zum Cluster getrennt"
		}
		add(Problem{Kind: KindClusterUnreachable, Severity: SeverityCritical, Message: msg})
		h.State = StateUnreachable
		for _, k := range ProblemKinds {
			if k != KindClusterUnreachable {
				h.Incomplete = append(h.Incomplete, k)
			}
		}
		return finish(cfg, h, all)
	}
	for _, k := range s.Incomplete {
		if !slices.Contains(h.Incomplete, k) {
			h.Incomplete = append(h.Incomplete, k)
		}
	}

	// Nodes.
	for i := range s.Nodes {
		n := &s.Nodes[i]
		h.NodesTotal++
		if n.Spec.Unschedulable {
			h.NodesUnschedulable++
		}
		ready := false
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady {
				if c.Status == corev1.ConditionTrue {
					ready = true
				} else {
					add(Problem{Kind: KindNodeNotReady, Severity: SeverityCritical, Name: n.Name, Node: n.Name, Reason: c.Reason,
						Message: c.Message, Since: c.LastTransitionTime.UTC()})
				}
			}
			if slices.Contains(pressureConditions, c.Type) && c.Status == corev1.ConditionTrue {
				add(Problem{Kind: KindNodePressure, Severity: SeverityWarning, Name: n.Name, Node: n.Name, Reason: string(c.Type),
					Message: c.Message, Since: c.LastTransitionTime.UTC()})
			}
		}
		if ready {
			h.NodesReady++
		} else if !slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool { return c.Type == corev1.NodeReady }) {
			add(Problem{Kind: KindNodeNotReady, Severity: SeverityCritical, Name: n.Name, Node: n.Name, Reason: "NoReadyCondition"})
		}
		h.CPUAllocatableCores += float64(n.Status.Allocatable.Cpu().MilliValue()) / 1000
		h.MemoryAllocatableBytes += n.Status.Allocatable.Memory().Value()
	}

	// Pods.
	for i := range s.Pods {
		p := &s.Pods[i]
		h.PodsTotal++
		failing := false
		switch p.Status.Phase {
		case corev1.PodRunning:
			h.PodsRunning++
		case corev1.PodPending:
			h.PodsPending++
		case corev1.PodFailed:
			failing = true
			add(Problem{Kind: KindPodFailed, Severity: SeverityInfo, Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName,
				Reason: p.Status.Reason, Message: p.Status.Message, Since: p.CreationTimestamp.UTC()})
		}
		if pr, ok := podProblem(p); ok {
			failing = true
			add(pr)
		} else if p.Status.Phase == corev1.PodPending && !p.CreationTimestamp.IsZero() &&
			s.Time.Sub(p.CreationTimestamp.Time) > cfg.PendingTooLong.Duration {
			reason, msg := "Pending", ""
			for _, c := range p.Status.Conditions {
				if c.Type == corev1.PodScheduled && c.Status != corev1.ConditionTrue {
					reason, msg = cmp.Or(c.Reason, "Unschedulable"), c.Message
				}
			}
			failing = true
			add(Problem{Kind: KindPodPending, Severity: SeverityWarning, Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName,
				Reason: reason, Message: msg, Since: p.CreationTimestamp.UTC()})
		}
		if failing {
			h.PodsFailing++
		}
	}

	// PVCs.
	for i := range s.PVCs {
		c := &s.PVCs[i]
		if c.Status.Phase != corev1.ClaimPending {
			continue
		}
		h.PVCsPending++
		if !c.CreationTimestamp.IsZero() && s.Time.Sub(c.CreationTimestamp.Time) > cfg.PendingTooLong.Duration {
			add(Problem{Kind: KindPVCPending, Severity: SeverityWarning, Namespace: c.Namespace, Name: c.Name, Reason: "Pending",
				Message: storageClassMsg(c), Since: c.CreationTimestamp.UTC()})
		}
	}

	// Warning events.
	if w := cfg.WarningEventsWindow.Minutes(); w > 0 {
		h.WarningEventsPerMinute = float64(s.WarningEvents) / w
		if h.WarningEventsPerMinute > cfg.WarningEventsPerMinute {
			add(Problem{Kind: KindWarningEvents, Severity: SeverityWarning, Value: h.WarningEventsPerMinute,
				Message: fmt.Sprintf("%.1f Warnungs-Events pro Minute", h.WarningEventsPerMinute)})
		}
	}

	// Certificates.
	h.Certificates = slices.Clone(s.Certificates)
	for i := range h.Certificates {
		c := &h.Certificates[i]
		c.DaysLeft = int(c.NotAfter.Sub(s.Time).Hours() / 24)
		if c.NotAfter.Before(s.Time) {
			c.DaysLeft = -int(s.Time.Sub(c.NotAfter).Hours()/24) - 1
		}
		sev := ""
		switch {
		case c.DaysLeft < cfg.CertCriticalDays:
			sev = SeverityCritical
		case c.DaysLeft < cfg.CertWarnDays:
			sev = SeverityWarning
		}
		if sev != "" {
			add(Problem{Kind: KindCertExpiry, Severity: sev, Name: c.Source, Reason: "Expiry", Value: float64(c.DaysLeft),
				Message: fmt.Sprintf("%s läuft am %s ab", c.Subject, c.NotAfter.UTC().Format("2006-01-02"))})
		}
	}
	slices.SortFunc(h.Certificates, func(a, b Certificate) int { return a.NotAfter.Compare(b.NotAfter) })

	// Metrics.
	if s.MetricsChecked {
		if s.MetricsErr != nil {
			h.MetricsError = clip(s.MetricsErr.Error(), 300)
			add(Problem{Kind: KindMetricsUnavailable, Severity: SeverityInfo, Message: h.MetricsError})
		} else {
			h.MetricsAvailable = true
			for _, u := range s.NodeUsage {
				h.CPUUsageCores += u.CPUCores
				h.MemoryUsageBytes += u.MemoryBytes
			}
		}
	}

	h.State = StateHealthy
	for _, p := range all {
		switch p.Severity {
		case SeverityCritical:
			h.State = StateCritical
		case SeverityWarning:
			if h.State == StateHealthy {
				h.State = StateWarning
			}
		}
	}
	return finish(cfg, h, all)
}

func finish(cfg Config, h Health, all []Problem) (Health, []Problem) {
	slices.SortStableFunc(all, func(a, b Problem) int {
		return cmp.Or(-cmp.Compare(SeverityRank(a.Severity), SeverityRank(b.Severity)), cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	for _, p := range all {
		h.ProblemCounts[p.Kind]++
	}
	h.ProblemsTotal = len(all)
	h.Problems = all
	if len(all) > cfg.MaxProblems {
		h.Problems = slices.Clone(all[:cfg.MaxProblems])
		h.Truncated = true
	}
	return h, all
}

// podProblem returns the first container problem of a pod (waiting reason).
func podProblem(p *corev1.Pod) (Problem, bool) {
	statuses := append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...)
	var restarts int32
	for _, cs := range statuses {
		restarts += cs.RestartCount
	}
	for _, cs := range statuses {
		w := cs.State.Waiting
		if w == nil {
			continue
		}
		kind, ok := podReasonKinds[w.Reason]
		if !ok {
			continue
		}
		msg := w.Message
		if t := cs.LastTerminationState.Terminated; t != nil && kind == KindPodCrashLoop {
			msg = strings.TrimSpace(fmt.Sprintf("Container %s: zuletzt beendet mit %s (Exit-Code %d). %s", cs.Name, t.Reason, t.ExitCode, msg))
		} else if msg != "" {
			msg = "Container " + cs.Name + ": " + msg
		}
		since := p.CreationTimestamp.UTC()
		if t := cs.LastTerminationState.Terminated; t != nil && !t.StartedAt.IsZero() {
			since = t.StartedAt.UTC()
		}
		sev := SeverityWarning
		return Problem{Kind: kind, Severity: sev, Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName, Reason: w.Reason,
			Message: msg, Since: since, Value: float64(restarts)}, true
	}
	return Problem{}, false
}

func storageClassMsg(c *corev1.PersistentVolumeClaim) string {
	if c.Spec.StorageClassName != nil && *c.Spec.StorageClassName != "" {
		return "StorageClass " + *c.Spec.StorageClassName
	}
	return ""
}
