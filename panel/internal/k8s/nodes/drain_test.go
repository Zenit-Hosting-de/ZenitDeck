package nodes

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestDrain(t *testing.T) {
	base := func() []runtime.Object {
		return []runtime.Object{
			node("n1", true, nil), node("n2", true, nil),
			pod("app", "web-1", "n1", owned("ReplicaSet")),
			pod("app", "web-2", "n1", owned("ReplicaSet")),
			pod("kube-system", "proxy-x", "n1", owned("DaemonSet")),
			pod("kube-system", "apiserver-n1", "n1", mirror),
			pod("app", "other", "n2", owned("ReplicaSet")),
		}
	}
	tests := []struct {
		name          string
		objs          []runtime.Object
		opts          DrainOptions
		setup         func(c *cluster)
		node          string
		wantErr       error
		wantEvicted   []string
		wantDS        []string
		wantMirror    []string
		wantRemaining []string
		wantBlocked   []string
		// maxEvictions bounds the eviction calls (0 = no check).
		noEvictions bool
	}{
		{name: "evicts managed pods, ignores DaemonSet and mirror pods", objs: base(), node: "n1",
			wantEvicted: []string{"app/web-1", "app/web-2"}, wantDS: []string{"kube-system/proxy-x"},
			wantMirror: []string{"kube-system/apiserver-n1"}},
		{name: "PodDisruptionBudget refusals are retried", objs: base(), node: "n1",
			setup:       func(c *cluster) { c.blocked["app/web-1"] = 3 },
			wantEvicted: []string{"app/web-1", "app/web-2"}, wantDS: []string{"kube-system/proxy-x"},
			wantMirror: []string{"kube-system/apiserver-n1"}},
		{name: "PodDisruptionBudget never allows: timeout", objs: base(), node: "n1",
			opts:        DrainOptions{Timeout: 150 * time.Millisecond},
			setup:       func(c *cluster) { c.blocked["app/web-2"] = -1 },
			wantErr:     ErrDrainTimeout,
			wantEvicted: []string{"app/web-1"}, wantDS: []string{"kube-system/proxy-x"},
			wantMirror:    []string{"kube-system/apiserver-n1"},
			wantRemaining: []string{"app/web-2"}},
		{name: "emptyDir without flag refused before any eviction",
			objs: []runtime.Object{node("n1", true, nil), pod("app", "a", "n1", owned("ReplicaSet")),
				pod("app", "cache", "n1", owned("StatefulSet"), withEmptyDir)},
			node: "n1", wantErr: ErrDrainBlocked, wantBlocked: []string{"app/cache"}, noEvictions: true},
		{name: "emptyDir with flag evicted",
			objs: []runtime.Object{node("n1", true, nil), pod("app", "cache", "n1", owned("StatefulSet"), withEmptyDir)},
			opts: DrainOptions{DeleteEmptyDirData: true}, node: "n1", wantEvicted: []string{"app/cache"}},
		{name: "unmanaged pod without force refused",
			objs: []runtime.Object{node("n1", true, nil), pod("default", "bare", "n1")},
			node: "n1", wantErr: ErrDrainBlocked, wantBlocked: []string{"default/bare"}, noEvictions: true},
		{name: "unmanaged pod with force evicted",
			objs: []runtime.Object{node("n1", true, nil), pod("default", "bare", "n1")},
			opts: DrainOptions{Force: true}, node: "n1", wantEvicted: []string{"default/bare"}},
		{name: "finished pods are removed without flags",
			objs: []runtime.Object{node("n1", true, nil), pod("default", "done", "n1", phase(corev1.PodSucceeded), withEmptyDir)},
			node: "n1", wantEvicted: []string{"default/done"}},
		{name: "DaemonSet pod with emptyDir does not block",
			objs: []runtime.Object{node("n1", true, nil), pod("kube-system", "logs", "n1", owned("DaemonSet"), withEmptyDir)},
			node: "n1", wantDS: []string{"kube-system/logs"}},
		{name: "empty node", objs: []runtime.Object{node("n1", true, nil)}, node: "n1"},
		{name: "unknown node", objs: []runtime.Object{node("n1", true, nil)}, node: "nx", wantErr: ErrNodeNotFound},
		{name: "invalid node name", objs: base(), node: "N1;", wantErr: ErrInvalid},
		{name: "eviction forbidden", objs: base(), node: "n1", setup: func(c *cluster) { c.forbidden = true },
			wantErr: errAny, wantEvicted: []string{}, wantDS: []string{"kube-system/proxy-x"},
			wantMirror: []string{"kube-system/apiserver-n1"}, wantRemaining: []string{"app/web-1", "app/web-2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(tt.objs...)
			if tt.setup != nil {
				tt.setup(c)
			}
			d := NewDrainer(testConfig())
			pr := &progress{}
			res, err := d.Drain(context.Background(), c.user, tt.node, tt.opts, pr)
			switch {
			case errors.Is(tt.wantErr, errAny):
				if err == nil {
					t.Fatal("want error")
				}
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
			case err != nil:
				t.Fatalf("err = %v (log %v)", err, pr.lines)
			}
			if errors.Is(tt.wantErr, ErrNodeNotFound) || errors.Is(tt.wantErr, ErrInvalid) {
				return
			}
			check := func(what string, got, want []string) {
				t.Helper()
				g, w := slices.Clone(got), slices.Clone(want)
				slices.Sort(g)
				slices.Sort(w)
				if len(g) != len(w) || (len(g) > 0 && !slices.Equal(g, w)) {
					t.Errorf("%s = %v, want %v", what, got, want)
				}
			}
			check("evicted", res.Evicted, tt.wantEvicted)
			check("daemonset", res.SkippedDaemonSet, tt.wantDS)
			check("mirror", res.SkippedMirror, tt.wantMirror)
			check("remaining", res.Remaining, tt.wantRemaining)
			check("blocked", res.Blocked, tt.wantBlocked)
			if tt.noEvictions && c.evictionCount() != 0 {
				t.Errorf("evictions = %d, want none", c.evictionCount())
			}
			if !c.node(t, tt.node).Spec.Unschedulable {
				t.Error("node not cordoned")
			}
			// DaemonSet and mirror pods stay.
			for _, k := range append(slices.Clone(tt.wantDS), tt.wantMirror...) {
				ns, name, _ := strings.Cut(k, "/")
				if _, err := c.user.CoreV1().Pods(ns).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
					t.Errorf("%s deleted: %v", k, err)
				}
			}
			// Pods on other nodes are untouched.
			if _, err := c.user.CoreV1().Pods("app").Get(context.Background(), "other", metav1.GetOptions{}); err != nil && len(tt.objs) == len(base()) {
				t.Errorf("pod on other node deleted: %v", err)
			}
		})
	}
}

// errAny marks "some error" in tables.
var errAny = errors.New("any error")

func TestDrainProgressPerPod(t *testing.T) {
	c := newCluster(node("n1", true, nil), pod("a", "p1", "n1", owned("ReplicaSet")), pod("a", "p2", "n1", owned("ReplicaSet")))
	c.blocked["a/p1"] = 1
	pr := &progress{}
	if _, err := NewDrainer(testConfig()).Drain(context.Background(), c.user, "n1", DrainOptions{}, pr); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(pr.lines, "\n")
	for _, want := range []string{"cordon n1", "evicting a/p1", "evicting a/p2", "blocked by a PodDisruptionBudget",
		"evicted a/p1", "evicted a/p2", "node n1 drained"} {
		if !strings.Contains(joined, want) {
			t.Errorf("progress lacks %q:\n%s", want, joined)
		}
	}
	if pr.last != 100 {
		t.Errorf("last percent = %d", pr.last)
	}
}

func TestSetUnschedulable(t *testing.T) {
	c := newCluster(node("n1", true, nil))
	ctx := context.Background()
	if _, err := SetUnschedulable(ctx, c.user, "n1", true); err != nil {
		t.Fatal(err)
	}
	if !c.node(t, "n1").Spec.Unschedulable {
		t.Fatal("not cordoned")
	}
	if _, err := SetUnschedulable(ctx, c.user, "n1", false); err != nil {
		t.Fatal(err)
	}
	if c.node(t, "n1").Spec.Unschedulable {
		t.Fatal("still cordoned")
	}
	if _, err := SetUnschedulable(ctx, c.user, "missing", true); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("err = %v", err)
	}
}
