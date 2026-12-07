package nodes

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

var podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

// cluster is a fake cluster: user is the impersonated clientset (it owns the
// object tracker), bg a read-only view of the same objects (writes fail).
type cluster struct {
	user *fake.Clientset
	bg   *fake.Clientset

	mu sync.Mutex
	// blocked: eviction attempts refused with 429 per pod (-1 = always).
	blocked   map[string]int
	evictions map[string]int
	forbidden bool
	actors    []Actor
}

func newCluster(objs ...runtime.Object) *cluster {
	c := &cluster{user: fake.NewClientset(objs...), blocked: map[string]int{}, evictions: map[string]int{}}
	c.bg = &fake.Clientset{}
	reaction := k8stesting.ObjectReaction(c.user.Tracker())
	c.bg.AddReactor("*", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		switch a.GetVerb() {
		case "get", "list", "watch":
			return reaction(a)
		}
		return true, nil, errors.New("background identity is read-only")
	})
	c.user.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ev := a.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		key := a.GetNamespace() + "/" + ev.Name
		c.mu.Lock()
		defer c.mu.Unlock()
		c.evictions[key]++
		if c.forbidden {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods/eviction"}, ev.Name, errors.New("rbac"))
		}
		if n := c.blocked[key]; n != 0 {
			if n > 0 {
				c.blocked[key] = n - 1
			}
			return true, nil, apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
		}
		if err := c.user.Tracker().Delete(podsGVR, a.GetNamespace(), ev.Name); err != nil {
			return true, nil, err
		}
		return true, nil, nil
	})
	return c
}

func (c *cluster) evictionCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.evictions {
		n += v
	}
	return n
}

// Clients implements Clients.
func (c *cluster) Background(uuid.UUID) (kubernetes.Interface, error) { return c.bg, nil }

func (c *cluster) ForUser(_ uuid.UUID, a Actor) (kubernetes.Interface, error) {
	c.mu.Lock()
	c.actors = append(c.actors, a)
	c.mu.Unlock()
	return c.user, nil
}

func (c *cluster) node(t *testing.T, name string) *corev1.Node {
	t.Helper()
	n, err := c.user.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// --- objects -------------------------------------------------------------------

func node(name string, ready bool, labels map[string]string, taints ...corev1.Taint) *corev1.Node {
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Taints: taints},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st, Reason: "KubeletReady"}},
			Capacity: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi"),
				corev1.ResourcePods: resource.MustParse("110")},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi"),
				corev1.ResourcePods: resource.MustParse("110")},
			NodeInfo:  corev1.NodeSystemInfo{KubeletVersion: "v1.33.1", ContainerRuntimeVersion: "containerd://2.0", OSImage: "Debian 12"},
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}, {Type: corev1.NodeHostName, Address: name}},
		},
	}
}

type podOpt func(*corev1.Pod)

func owned(kind string) podOpt {
	return func(p *corev1.Pod) {
		yes := true
		p.OwnerReferences = []metav1.OwnerReference{{Kind: kind, Name: "owner", Controller: &yes, APIVersion: "apps/v1"}}
	}
}

func withEmptyDir(p *corev1.Pod) {
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
}

func mirror(p *corev1.Pod) { p.Annotations = map[string]string{MirrorAnnotation: "x"} }

func phase(ph corev1.PodPhase) podOpt { return func(p *corev1.Pod) { p.Status.Phase = ph } }

func pod(ns, name, nodeName string, opts ...podOpt) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("uid-" + uidOf(ns, name))},
		Spec: corev1.PodSpec{NodeName: nodeName}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	for _, o := range opts {
		o(p)
	}
	return p
}

func uidOf(ns, name string) string { return ns + "-" + name }

// --- store, users, audit -------------------------------------------------------

type fakeStore struct {
	mode    string
	missing bool
	servers []sqlc.ListK8sNodeServersRow
}

func (f *fakeStore) GetK8sClusterMode(_ context.Context, id uuid.UUID) (sqlc.GetK8sClusterModeRow, error) {
	if f.missing {
		return sqlc.GetK8sClusterModeRow{}, pgx.ErrNoRows
	}
	return sqlc.GetK8sClusterModeRow{ID: id, Name: "prod", AgentMode: f.mode, Status: "online"}, nil
}

func (f *fakeStore) ListK8sNodeServers(context.Context, uuid.UUID) ([]sqlc.ListK8sNodeServersRow, error) {
	return f.servers, nil
}

type fakeUsers map[string]Actor

func (f fakeUsers) ResolveActor(_ context.Context, u string) (Actor, error) {
	a, ok := f[u]
	if !ok {
		return Actor{}, ErrActorDisabled
	}
	return a, nil
}

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (f *fakeAudit) Write(_ context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return nil
}

func (f *fakeAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return f.Write(ctx, e)
}

// progress records drain progress.
type progress struct {
	mu    sync.Mutex
	lines []string
	last  int
}

func (p *progress) Progress(msg string, pct int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lines, p.last = append(p.lines, msg), pct
}

func (p *progress) Log(msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lines = append(p.lines, msg)
}

// testConfig has short intervals.
func testConfig() Config {
	c := DefaultConfig()
	c.EvictionRetryInterval = k8sconfig.D(5 * time.Millisecond)
	c.PollInterval = k8sconfig.D(5 * time.Millisecond)
	c.DrainTimeout = k8sconfig.D(5 * time.Second)
	return c
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newService(t *testing.T, c *cluster, st *fakeStore, connected bool) *Service {
	t.Helper()
	s, err := NewService(DefaultConfig(), Deps{Store: st, Clients: c, ClusterConnected: func(uuid.UUID) bool { return connected },
		ServerConnected: func(uuid.UUID) bool { return true }, Log: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	s.cfg = testConfig()
	return s
}
