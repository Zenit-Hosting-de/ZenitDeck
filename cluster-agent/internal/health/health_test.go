package health

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func node(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}},
	}}
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name       string
		nodes      []runtime.Object
		nodesErr   error
		wantReach  bool
		wantNodes  uint32
		wantReady  uint32
		wantErrSub string
	}{
		{"healthy", []runtime.Object{node("a", corev1.ConditionTrue), node("b", corev1.ConditionFalse), node("c", corev1.ConditionTrue)}, nil, true, 3, 2, ""},
		{"nodes forbidden", nil, errors.New(strings.Repeat("forbidden ", 100)), true, 0, 0, "nodes: forbidden"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientset(tt.nodes...)
			client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.34.2+k3s1"}
			if tt.nodesErr != nil {
				client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.nodesErr
				})
			}
			now := time.Unix(1_800_000_000, 0)
			c := New(client, time.Second, func() time.Time { return now })
			if c.Last() != nil {
				t.Fatal("result before first check")
			}
			h := c.Check(context.Background())
			if h.GetApiServerReachable() != tt.wantReach || h.GetNodeCount() != tt.wantNodes || h.GetReadyNodeCount() != tt.wantReady {
				t.Fatalf("health %v", h)
			}
			if h.GetKubernetesVersion() != "v1.34.2+k3s1" || !h.GetCheckedAt().AsTime().Equal(now) {
				t.Fatalf("health %v", h)
			}
			if tt.wantErrSub != "" && (!strings.HasPrefix(h.GetError(), tt.wantErrSub) || len(h.GetError()) > MaxErrorBytes) {
				t.Fatalf("error %q", h.GetError())
			}
			if c.Last() != h {
				t.Fatal("result not cached")
			}
		})
	}
}

type ctxDiscovery struct {
	discovery.DiscoveryInterfaces
	gotCtx context.Context
}

func (d *ctxDiscovery) ServerVersionWithContext(ctx context.Context) (*version.Info, error) {
	d.gotCtx = ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &version.Info{GitVersion: "v1.34.2"}, nil
}

type ctxClientset struct {
	kubernetes.Interface
	disc *ctxDiscovery
}

func (c *ctxClientset) Discovery() discovery.DiscoveryInterfaces { return c.disc }

func TestCheckPassesContextToDiscovery(t *testing.T) {
	base := fake.NewClientset()
	disc := &ctxDiscovery{DiscoveryInterfaces: base.Discovery()}
	checker := New(&ctxClientset{Interface: base, disc: disc}, 250*time.Millisecond, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := checker.Check(ctx)
	if disc.gotCtx == nil {
		t.Fatal("ServerVersionWithContext was not called")
	}
	if _, hasDeadline := disc.gotCtx.Deadline(); !hasDeadline {
		t.Fatal("discovery call context missing checker timeout deadline")
	}
	if h.GetApiServerReachable() || !strings.Contains(h.GetError(), context.Canceled.Error()) {
		t.Fatalf("expected canceled discovery error, got %v", h)
	}
}
