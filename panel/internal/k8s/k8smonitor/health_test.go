package k8smonitor

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
)

var (
	t0  = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	cID = uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
)

func tnode(name string, ready corev1.ConditionStatus, extra ...corev1.NodeCondition) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Conditions: append([]corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready, Reason: "KubeletReady",
				LastTransitionTime: metav1.NewTime(t0.Add(-time.Hour))}}, extra...),
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")},
			NodeInfo:    corev1.NodeSystemInfo{KubeletVersion: "v1.33.1+k3s1"},
		}}
}

type podMod func(*corev1.Pod)

func tpod(ns, name string, ph corev1.PodPhase, age time.Duration, mods ...podMod) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.NewTime(t0.Add(-age))},
		Spec: corev1.PodSpec{NodeName: "n1"}, Status: corev1.PodStatus{Phase: ph}}
	for _, m := range mods {
		m(&p)
	}
	return p
}

func waiting(reason string, restarts int32) podMod {
	return func(p *corev1.Pod) {
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{Name: "app", RestartCount: restarts,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "back-off"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1,
				StartedAt: metav1.NewTime(t0.Add(-time.Minute))}}})
	}
}

func unschedulable(p *corev1.Pod) {
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		Message: "0/3 nodes are available"}}
}

func tpvc(ns, name string, ph corev1.PersistentVolumeClaimPhase, age time.Duration) corev1.PersistentVolumeClaim {
	return corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.NewTime(t0.Add(-age))},
		Status: corev1.PersistentVolumeClaimStatus{Phase: ph}}
}

func base() Snapshot {
	return Snapshot{ClusterID: cID, ClusterName: "prod", Time: t0, AgentConnected: true, Reachable: true, Version: "v1.33.1+k3s1",
		Nodes: []corev1.Node{tnode("n1", corev1.ConditionTrue), tnode("n2", corev1.ConditionTrue)},
		Pods:  []corev1.Pod{tpod("app", "web", corev1.PodRunning, time.Hour)}}
}

func TestClassify(t *testing.T) {
	cfg := Defaults()
	tests := []struct {
		name      string
		mod       func(s *Snapshot)
		wantState string
		wantKinds []string // problem kinds in order
		check     func(t *testing.T, h Health)
	}{
		{name: "healthy", mod: func(*Snapshot) {}, wantState: StateHealthy, check: func(t *testing.T, h Health) {
			if h.NodesReady != 2 || h.NodesTotal != 2 || h.PodsRunning != 1 || h.CPUAllocatableCores != 4 {
				t.Errorf("counts = %+v", h)
			}
		}},
		{name: "agent offline", mod: func(s *Snapshot) { s.AgentConnected, s.Reachable = false, false },
			wantState: StateUnreachable, wantKinds: []string{KindClusterUnreachable}},
		{name: "api server down", mod: func(s *Snapshot) { s.Reachable, s.Err = false, "API server: EOF" },
			wantState: StateUnreachable, wantKinds: []string{KindClusterUnreachable}, check: func(t *testing.T, h Health) {
				if h.Problems[0].Message != "API server: EOF" {
					t.Errorf("message = %q", h.Problems[0].Message)
				}
			}},
		{name: "node not ready", mod: func(s *Snapshot) { s.Nodes[1] = tnode("n2", corev1.ConditionUnknown) },
			wantState: StateCritical, wantKinds: []string{KindNodeNotReady}, check: func(t *testing.T, h Health) {
				if h.NodesReady != 1 || !h.Problems[0].Since.Equal(t0.Add(-time.Hour)) {
					t.Errorf("health = %+v", h)
				}
			}},
		{name: "node pressure", mod: func(s *Snapshot) {
			s.Nodes[0] = tnode("n1", corev1.ConditionTrue, corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue})
		}, wantState: StateWarning, wantKinds: []string{KindNodePressure}},
		{name: "crashloop and image pull", mod: func(s *Snapshot) {
			s.Pods = append(s.Pods, tpod("app", "a", corev1.PodRunning, time.Hour, waiting("CrashLoopBackOff", 7)),
				tpod("app", "b", corev1.PodPending, time.Minute, waiting("ImagePullBackOff", 0)))
		}, wantState: StateWarning, wantKinds: []string{KindPodCrashLoop, KindPodImagePull}, check: func(t *testing.T, h Health) {
			if h.PodsFailing != 2 || h.Problems[0].Value != 7 || h.Problems[0].Reason != "CrashLoopBackOff" {
				t.Errorf("health = %+v", h.Problems)
			}
		}},
		{name: "pending too long only", mod: func(s *Snapshot) {
			s.Pods = append(s.Pods, tpod("app", "new", corev1.PodPending, time.Minute, unschedulable),
				tpod("app", "old", corev1.PodPending, time.Hour, unschedulable))
		}, wantState: StateWarning, wantKinds: []string{KindPodPending}, check: func(t *testing.T, h Health) {
			if h.Problems[0].Name != "old" || h.Problems[0].Reason != "Unschedulable" || h.PodsPending != 2 {
				t.Errorf("problems = %+v", h.Problems)
			}
		}},
		{name: "failed pod is info", mod: func(s *Snapshot) {
			s.Pods = append(s.Pods, tpod("app", "job", corev1.PodFailed, time.Hour))
		}, wantState: StateHealthy, wantKinds: []string{KindPodFailed}},
		{name: "pvc pending", mod: func(s *Snapshot) {
			s.PVCs = []corev1.PersistentVolumeClaim{tpvc("db", "fresh", corev1.ClaimPending, time.Minute),
				tpvc("db", "stuck", corev1.ClaimPending, time.Hour), tpvc("db", "ok", corev1.ClaimBound, time.Hour)}
		}, wantState: StateWarning, wantKinds: []string{KindPVCPending}, check: func(t *testing.T, h Health) {
			if h.PVCsPending != 2 || h.Problems[0].Name != "stuck" {
				t.Errorf("health = %+v", h)
			}
		}},
		{name: "warning event rate", mod: func(s *Snapshot) { s.WarningEvents = 200 }, wantState: StateWarning,
			wantKinds: []string{KindWarningEvents}, check: func(t *testing.T, h Health) {
				if h.WarningEventsPerMinute != 20 {
					t.Errorf("rate = %v", h.WarningEventsPerMinute)
				}
			}},
		{name: "warning event rate below threshold", mod: func(s *Snapshot) { s.WarningEvents = 50 }, wantState: StateHealthy},
		{name: "certificates", mod: func(s *Snapshot) {
			s.Certificates = []Certificate{{Source: "cluster-ca", Subject: "ca", NotAfter: t0.Add(3650 * 24 * time.Hour)},
				{Source: "apiserver-serving", Subject: "k3s", NotAfter: t0.Add(20*24*time.Hour + time.Hour)},
				{Source: "client-ca", Subject: "client", NotAfter: t0.Add(2 * 24 * time.Hour)}}
		}, wantState: StateCritical, wantKinds: []string{KindCertExpiry, KindCertExpiry}, check: func(t *testing.T, h Health) {
			if h.Problems[0].Severity != SeverityCritical || h.Problems[0].Value != 2 || h.Problems[1].Value != 20 ||
				h.Certificates[0].Source != "client-ca" {
				t.Errorf("problems = %+v certs = %+v", h.Problems, h.Certificates)
			}
		}},
		{name: "expired certificate", mod: func(s *Snapshot) {
			s.Certificates = []Certificate{{Source: "x", Subject: "x", NotAfter: t0.Add(-36 * time.Hour)}}
		}, wantState: StateCritical, wantKinds: []string{KindCertExpiry}, check: func(t *testing.T, h Health) {
			if h.Certificates[0].DaysLeft != -2 {
				t.Errorf("days left = %d", h.Certificates[0].DaysLeft)
			}
		}},
		{name: "metrics missing is info", mod: func(s *Snapshot) { s.MetricsChecked, s.MetricsErr = true, k8smetrics.ErrUnavailable },
			wantState: StateHealthy, wantKinds: []string{KindMetricsUnavailable}, check: func(t *testing.T, h Health) {
				if h.MetricsAvailable || h.MetricsError == "" {
					t.Errorf("metrics = %v %q", h.MetricsAvailable, h.MetricsError)
				}
			}},
		{name: "metrics summed", mod: func(s *Snapshot) {
			s.MetricsChecked = true
			s.NodeUsage = map[string]k8smetrics.Usage{"n1": {CPUCores: 0.5, MemoryBytes: 100}, "n2": {CPUCores: 1, MemoryBytes: 50}}
		}, wantState: StateHealthy, check: func(t *testing.T, h Health) {
			if !h.MetricsAvailable || h.CPUUsageCores != 1.5 || h.MemoryUsageBytes != 150 {
				t.Errorf("usage = %+v", h)
			}
		}},
		{name: "critical sorted first", mod: func(s *Snapshot) {
			s.PVCs = []corev1.PersistentVolumeClaim{tpvc("db", "stuck", corev1.ClaimPending, time.Hour)}
			s.Nodes[0] = tnode("n1", corev1.ConditionFalse)
		}, wantState: StateCritical, wantKinds: []string{KindNodeNotReady, KindPVCPending}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := base()
			tt.mod(&s)
			h, all := Classify(cfg, s)
			if h.State != tt.wantState {
				t.Errorf("state = %s, want %s (problems %+v)", h.State, tt.wantState, h.Problems)
			}
			var kinds []string
			for _, p := range h.Problems {
				kinds = append(kinds, p.Kind)
			}
			if !slices.Equal(kinds, tt.wantKinds) {
				t.Errorf("kinds = %v, want %v", kinds, tt.wantKinds)
			}
			if len(all) != h.ProblemsTotal || len(h.ProblemCounts) > len(all) {
				t.Errorf("totals = %d %v", h.ProblemsTotal, h.ProblemCounts)
			}
			if tt.check != nil {
				tt.check(t, h)
			}
		})
	}
}

func TestClassifyTruncates(t *testing.T) {
	cfg := Defaults()
	cfg.MaxProblems = 10
	s := base()
	for i := range 25 {
		s.Pods = append(s.Pods, tpod("app", "p"+string(rune('a'+i)), corev1.PodRunning, time.Hour, waiting("CrashLoopBackOff", 1)))
	}
	h, all := Classify(cfg, s)
	if len(h.Problems) != 10 || len(all) != 25 || h.ProblemsTotal != 25 || h.ProblemCounts[KindPodCrashLoop] != 25 || !h.Truncated {
		t.Fatalf("problems %d all %d total %d counts %v truncated %v", len(h.Problems), len(all), h.ProblemsTotal, h.ProblemCounts, h.Truncated)
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mod  func(c *Config)
		ok   bool
	}{
		{name: "defaults", mod: func(*Config) {}, ok: true},
		{name: "interval", mod: func(c *Config) { c.Interval.Duration = time.Second }},
		{name: "cert days", mod: func(c *Config) { c.CertWarnDays = 3 }},
		{name: "compress after retention", mod: func(c *Config) { c.CompressAfter.Duration = 30 * 24 * time.Hour }},
		{name: "compression off", mod: func(c *Config) { c.CompressAfter.Duration = 0 }, ok: true},
		{name: "concurrency", mod: func(c *Config) { c.Concurrency = 0 }},
		{name: "stale before interval", mod: func(c *Config) { c.StaleAfter.Duration = time.Second }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Defaults()
			tt.mod(&c)
			if err := c.Validate(); (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
