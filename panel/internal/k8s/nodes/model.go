package nodes

import (
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Limits for untrusted cluster data (SECURITY.md 5.3).
const (
	maxText        = 256
	maxMessage     = 1024
	maxLabels      = 256
	maxAnnotations = 128
	maxAnnotation  = 4096
	maxConditions  = 32
	maxTaintsShown = 64
)

// MirrorAnnotation marks static pod mirrors.
const MirrorAnnotation = "kubernetes.io/config.mirror"

// Condition is a node condition.
type Condition struct {
	Type, Status, Reason, Message string
	LastTransition, LastHeartbeat time.Time
}

// Resources are parsed resource quantities.
type Resources struct {
	CPUCores              float64
	MemoryBytes           int64
	Pods                  int64
	EphemeralStorageBytes int64
}

// Usage is the current usage of a node (metrics.k8s.io).
type Usage struct {
	CPUCores      float64
	MemoryBytes   int64
	CPUPercent    float64
	MemoryPercent float64
	Time          time.Time
}

// LinkedServer is the ZenitDeck server of a node.
type LinkedServer struct {
	ServerID       uuid.UUID
	ServerName     string
	Role           string
	Status         string
	LastSeenAt     *time.Time
	AgentConnected bool
	HasMetrics     bool
	MetricsTime    time.Time
	CPUPercent     float64
	MemoryPercent  float64
	Load1          float64
	DiskUsedPctMax float64
}

// NodeView is a node as shown by the panel.
type NodeView struct {
	Name                    string
	Roles                   []string
	Ready                   bool
	Unschedulable           bool
	KubeletVersion          string
	KubeProxyVersion        string
	ContainerRuntimeVersion string
	OSImage                 string
	KernelVersion           string
	Architecture            string
	OperatingSystem         string
	InternalIP, ExternalIP  string
	Hostname                string
	Conditions              []Condition
	Taints                  []Taint
	Labels                  map[string]string
	Annotations             map[string]string
	Capacity, Allocatable   Resources
	Usage                   *Usage
	Server                  *LinkedServer
	CreatedAt               time.Time
	PodCIDR, ProviderID     string
	PodCount                int
}

// PodView is a pod on a node.
type PodView struct {
	Namespace, Name      string
	Phase, Reason        string
	Restarts             int
	Ready                bool
	OwnerKind, OwnerName string
	UsesEmptyDir         bool
	Mirror               bool
	CreatedAt            time.Time
}

func clean(s string) string { return textutil.Clean(s, maxText) }

// RolesOf returns the roles of node-role.kubernetes.io/<role> labels.
func RolesOf(labels map[string]string) []string {
	var out []string
	for k := range labels {
		if r, ok := strings.CutPrefix(k, "node-role.kubernetes.io/"); ok && r != "" {
			out = append(out, clean(r))
		}
	}
	if v := labels["kubernetes.io/role"]; v != "" && len(out) == 0 {
		out = append(out, clean(v))
	}
	sort.Strings(out)
	return out
}

// NodeReady reports whether the Ready condition is True.
func NodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func resourcesOf(l corev1.ResourceList) Resources {
	var r Resources
	if q, ok := l[corev1.ResourceCPU]; ok {
		r.CPUCores = float64(q.MilliValue()) / 1000
	}
	if q, ok := l[corev1.ResourceMemory]; ok {
		r.MemoryBytes = q.Value()
	}
	if q, ok := l[corev1.ResourcePods]; ok {
		r.Pods = q.Value()
	}
	if q, ok := l[corev1.ResourceEphemeralStorage]; ok {
		r.EphemeralStorageBytes = q.Value()
	}
	return r
}

func cleanMap(m map[string]string, maxEntries, maxValue int) map[string]string {
	out := make(map[string]string, min(len(m), maxEntries))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if len(out) >= maxEntries {
			break
		}
		out[textutil.Clean(k, 317)] = textutil.Clean(m[k], maxValue)
	}
	return out
}

// ViewOf converts a node (untrusted cluster data).
func (c Config) ViewOf(n *corev1.Node, withAnnotations bool) NodeView {
	v := NodeView{
		Name:                    clean(n.Name),
		Roles:                   RolesOf(n.Labels),
		Ready:                   NodeReady(n),
		Unschedulable:           n.Spec.Unschedulable,
		KubeletVersion:          clean(n.Status.NodeInfo.KubeletVersion),
		KubeProxyVersion:        clean(n.Status.NodeInfo.KubeProxyVersion), //nolint:staticcheck // still reported by many distributions
		ContainerRuntimeVersion: clean(n.Status.NodeInfo.ContainerRuntimeVersion),
		OSImage:                 clean(n.Status.NodeInfo.OSImage),
		KernelVersion:           clean(n.Status.NodeInfo.KernelVersion),
		Architecture:            clean(n.Status.NodeInfo.Architecture),
		OperatingSystem:         clean(n.Status.NodeInfo.OperatingSystem),
		Labels:                  cleanMap(n.Labels, maxLabels, maxText),
		Capacity:                resourcesOf(n.Status.Capacity),
		Allocatable:             resourcesOf(n.Status.Allocatable),
		CreatedAt:               n.CreationTimestamp.Time,
		PodCIDR:                 clean(n.Spec.PodCIDR),
		ProviderID:              clean(n.Spec.ProviderID),
	}
	if withAnnotations {
		v.Annotations = cleanMap(n.Annotations, maxAnnotations, maxAnnotation)
	}
	for _, a := range n.Status.Addresses {
		switch a.Type {
		case corev1.NodeInternalIP:
			if v.InternalIP == "" {
				v.InternalIP = clean(a.Address)
			}
		case corev1.NodeExternalIP:
			if v.ExternalIP == "" {
				v.ExternalIP = clean(a.Address)
			}
		case corev1.NodeHostName:
			if v.Hostname == "" {
				v.Hostname = clean(a.Address)
			}
		}
	}
	for i, cd := range n.Status.Conditions {
		if i >= maxConditions {
			break
		}
		v.Conditions = append(v.Conditions, Condition{Type: clean(string(cd.Type)), Status: clean(string(cd.Status)),
			Reason: clean(cd.Reason), Message: textutil.Clean(cd.Message, maxMessage),
			LastTransition: cd.LastTransitionTime.Time, LastHeartbeat: cd.LastHeartbeatTime.Time})
	}
	for i, t := range n.Spec.Taints {
		if i >= maxTaintsShown {
			break
		}
		v.Taints = append(v.Taints, Taint{Key: clean(t.Key), Value: clean(t.Value), Effect: clean(string(t.Effect)),
			Protected: c.TaintProtected(t.Key)})
	}
	return v
}

// WithUsage sets the usage of v from metrics (percent of allocatable).
func (v *NodeView) WithUsage(u k8smetrics.Usage) {
	nu := &Usage{CPUCores: u.CPUCores, MemoryBytes: u.MemoryBytes, Time: u.Time}
	if v.Allocatable.CPUCores > 0 {
		nu.CPUPercent = u.CPUCores * 100 / v.Allocatable.CPUCores
	}
	if v.Allocatable.MemoryBytes > 0 {
		nu.MemoryPercent = float64(u.MemoryBytes) * 100 / float64(v.Allocatable.MemoryBytes)
	}
	v.Usage = nu
}

// ControllerOf returns the controlling owner reference (nil: unmanaged).
func ControllerOf(p *corev1.Pod) *OwnerRef {
	for _, o := range p.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			return &OwnerRef{Kind: o.Kind, Name: o.Name}
		}
	}
	return nil
}

// OwnerRef is the controlling owner of a pod.
type OwnerRef struct{ Kind, Name string }

// UsesEmptyDir reports whether a pod has emptyDir volumes.
func UsesEmptyDir(p *corev1.Pod) bool {
	for _, v := range p.Spec.Volumes {
		if v.EmptyDir != nil {
			return true
		}
	}
	return false
}

// IsMirror reports whether p is a static pod mirror.
func IsMirror(p *corev1.Pod) bool {
	_, ok := p.Annotations[MirrorAnnotation]
	return ok
}

// PodReason returns the waiting/terminated reason of the first unhealthy
// container (or the pod reason).
func PodReason(p *corev1.Pod) string {
	for _, cs := range append(append([]corev1.ContainerStatus(nil), p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return w.Reason
		}
		if t := cs.State.Terminated; t != nil && t.Reason != "" && t.ExitCode != 0 {
			return t.Reason
		}
	}
	return p.Status.Reason
}

// PodViewOf converts a pod.
func PodViewOf(p *corev1.Pod) PodView {
	v := PodView{Namespace: clean(p.Namespace), Name: clean(p.Name), Phase: clean(string(p.Status.Phase)),
		Reason: clean(PodReason(p)), UsesEmptyDir: UsesEmptyDir(p), Mirror: IsMirror(p), CreatedAt: p.CreationTimestamp.Time}
	ready := len(p.Status.ContainerStatuses) > 0
	for _, cs := range p.Status.ContainerStatuses {
		v.Restarts += int(cs.RestartCount)
		ready = ready && cs.Ready
	}
	v.Ready = ready
	if o := ControllerOf(p); o != nil {
		v.OwnerKind, v.OwnerName = clean(o.Kind), clean(o.Name)
	}
	return v
}
