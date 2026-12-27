package nodes

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
)

type fakeMetrics struct {
	body []byte
	err  error
}

func (f fakeMetrics) GetRaw(context.Context, uuid.UUID, string) ([]byte, error) { return f.body, f.err }

func TestValidateLabels(t *testing.T) {
	c := DefaultConfig()
	tests := []struct {
		name   string
		set    map[string]string
		remove []string
		ok     bool
	}{
		{"set plain", map[string]string{"team": "a"}, nil, true},
		{"set prefixed", map[string]string{"example.org/zone": "eu-1"}, nil, true},
		{"node-role allowed", map[string]string{"node-role.kubernetes.io/ingress": ""}, nil, true},
		{"remove", nil, []string{"team"}, true},
		{"nothing", nil, nil, false},
		{"protected kubernetes.io", map[string]string{"kubernetes.io/hostname": "x"}, nil, false},
		{"protected subdomain", map[string]string{"topology.kubernetes.io/zone": "x"}, nil, false},
		{"protected k8s.io remove", nil, []string{"node.k8s.io/x"}, false},
		{"invalid key", map[string]string{"bad key": "x"}, nil, false},
		{"invalid value", map[string]string{"a": "has space"}, nil, false},
		{"value too long", map[string]string{"a": strings.Repeat("x", 64)}, nil, false},
		{"set and remove", map[string]string{"a": "1"}, []string{"a"}, false},
		{"lookalike domain not protected", map[string]string{"notkubernetes.io/x": "1"}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.ValidateLabels(tt.set, tt.remove)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, ok = %v", err, tt.ok)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("err %v not ErrInvalid", err)
			}
		})
	}
	many := map[string]string{}
	for i := range 65 {
		many["k"+strings.Repeat("x", i%5)+string(rune('a'+i%26))+string(rune('a'+i/26))] = "v"
	}
	if _, err := c.ValidateLabels(many, nil); err == nil {
		t.Error("too many changes accepted")
	}
}

func TestValidateTaints(t *testing.T) {
	c := DefaultConfig()
	tests := []struct {
		name string
		in   []Taint
		ok   bool
	}{
		{"none", nil, true},
		{"one", []Taint{{Key: "dedicated", Value: "db", Effect: "NoSchedule"}}, true},
		{"same key different effects", []Taint{{Key: "a", Effect: "NoSchedule"}, {Key: "a", Effect: "NoExecute"}}, true},
		{"duplicate", []Taint{{Key: "a", Effect: "NoSchedule"}, {Key: "a", Effect: "NoSchedule"}}, false},
		{"bad effect", []Taint{{Key: "a", Effect: "Never"}}, false},
		{"protected", []Taint{{Key: "node.kubernetes.io/unschedulable", Effect: "NoSchedule"}}, false},
		{"bad key", []Taint{{Key: "-a", Effect: "NoSchedule"}}, false},
		{"bad value", []Taint{{Key: "a", Value: "x y", Effect: "NoSchedule"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.ValidateTaints(tt.in)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*Config)
		ok   bool
	}{
		{"defaults", func(*Config) {}, true},
		{"drain above max", func(c *Config) { c.DrainTimeout.Duration = 3 * time.Hour }, false},
		{"zero poll", func(c *Config) { c.PollInterval.Duration = 0 }, false},
		{"bad domain", func(c *Config) { c.ProtectedLabelDomains = []string{"Kubernetes.IO"} }, false},
		{"max taints", func(c *Config) { c.MaxTaints = 0 }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mut(&c)
			if err := c.Validate(); (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestListAndGetNodes(t *testing.T) {
	c := newCluster(
		node("cp-1", true, map[string]string{"node-role.kubernetes.io/control-plane": "", "kubernetes.io/hostname": "cp-1"},
			corev1.Taint{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}),
		node("w-1", false, nil, corev1.Taint{Key: "dedicated", Value: "db", Effect: corev1.TaintEffectNoSchedule}),
		pod("app", "web", "w-1", owned("ReplicaSet"), withEmptyDir),
		pod("app", "done", "w-1", owned("Job"), phase(corev1.PodSucceeded)),
	)
	sid := uuid.New()
	st := &fakeStore{mode: "full", servers: []sqlc.ListK8sNodeServersRow{{NodeName: "w-1", Role: "worker", ServerID: sid,
		ServerName: "srv-w1", Status: "online", HasMetrics: true, MetricsTime: time.Now(), Cpu: 12.5, MemTotal: 100, MemUsed: 25}}}
	s := newService(t, c, st, true)
	s.d.Metrics = fakeMetrics{body: []byte(`{"items":[{"metadata":{"name":"cp-1"},"usage":{"cpu":"500m","memory":"1Gi"}}]}`)}
	l, err := s.ListNodes(context.Background(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Nodes) != 2 || !l.MetricsAvailable {
		t.Fatalf("list = %+v", l)
	}
	cp, w := l.Nodes[0], l.Nodes[1]
	if cp.Name != "cp-1" || !cp.Ready || !slices.Equal(cp.Roles, []string{"control-plane"}) || cp.Usage == nil ||
		cp.Usage.CPUPercent != 25 || cp.Usage.MemoryPercent != 25 || cp.Allocatable.CPUCores != 2 || cp.Capacity.Pods != 110 {
		t.Errorf("cp = %+v", cp)
	}
	if !cp.Taints[0].Protected {
		t.Error("node-role taint must be protected")
	}
	if w.Ready || w.Server == nil || w.Server.ServerID != sid || w.Server.MemoryPercent != 25 || !w.Server.AgentConnected || w.PodCount != 1 {
		t.Errorf("w = %+v server %+v", w, w.Server)
	}
	if w.Taints[0].Protected {
		t.Error("user taint must not be protected")
	}

	// metrics-server missing: graceful.
	s.d.Metrics = fakeMetrics{err: &k8smetrics.StatusError{Code: 404}}
	l, err = s.ListNodes(context.Background(), uuid.New())
	if err != nil || l.MetricsAvailable || !strings.Contains(l.MetricsError, "not available") {
		t.Fatalf("list = %+v, err %v", l, err)
	}

	d, err := s.GetNode(context.Background(), uuid.New(), "w-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Pods) != 2 || d.Node.PodCount != 1 {
		t.Fatalf("detail = %+v", d)
	}
	for _, p := range d.Pods {
		if p.Name == "web" && (!p.UsesEmptyDir || p.OwnerKind != "ReplicaSet") {
			t.Errorf("pod = %+v", p)
		}
	}
	if _, err := s.GetNode(context.Background(), uuid.New(), "missing"); !errors.Is(err, ErrNodeNotFound) {
		t.Errorf("err = %v", err)
	}
	if len(c.actors) != 0 {
		t.Errorf("reads impersonated: %v", c.actors)
	}
}

func TestListAndGetNodesForUser(t *testing.T) {
	ctx := context.Background()
	ro := Actor{Username: "rita", Role: "readonly"}
	op := Actor{Username: "otto", Role: "operator"}

	n := node("w-1", true, map[string]string{"env": "prod"})
	n.Annotations = map[string]string{"secret-note": "internal"}
	p := pod("other-ns", "db", "w-1", owned("StatefulSet"))

	t.Run("missing actor fails closed", func(t *testing.T) {
		c := newCluster(n, p)
		s := newService(t, c, &fakeStore{mode: "full"}, true)
		if _, err := s.ListNodesForUser(ctx, uuid.New(), Actor{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("ListNodesForUser err = %v, want ErrForbidden", err)
		}
		if _, err := s.GetNodeForUser(ctx, uuid.New(), Actor{Username: "rita"}, "w-1"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("GetNodeForUser err = %v, want ErrForbidden", err)
		}
		if len(c.actors) != 0 {
			t.Fatalf("unexpected client creation: %v", c.actors)
		}
	})

	t.Run("node RBAC forbidden leaks nothing", func(t *testing.T) {
		c := newCluster(n, p)
		c.user.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("rbac"))
		})
		c.user.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "w-1", errors.New("rbac"))
		})
		s := newService(t, c, &fakeStore{mode: "readonly"}, true)
		s.d.Metrics = fakeMetrics{body: []byte(`{"items":[{"metadata":{"name":"w-1"},"usage":{"cpu":"500m","memory":"1Gi"}}]}`)}
		if _, err := s.ListNodesForUser(ctx, uuid.New(), ro); !errors.Is(err, ErrForbidden) {
			t.Fatalf("ListNodesForUser err = %v, want ErrForbidden", err)
		}
		if _, err := s.GetNodeForUser(ctx, uuid.New(), ro, "w-1"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("GetNodeForUser err = %v, want ErrForbidden", err)
		}
		if len(c.actors) != 2 || c.actors[0] != ro || c.actors[1] != ro {
			t.Fatalf("actors = %+v, want [%+v %+v]", c.actors, ro, ro)
		}
	})

	t.Run("pod list forbidden omits pods without falling back to background", func(t *testing.T) {
		c := newCluster(n, p)
		c.user.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("rbac"))
		})
		s := newService(t, c, &fakeStore{mode: "readonly"}, true)
		l, err := s.ListNodesForUser(ctx, uuid.New(), op)
		if err != nil {
			t.Fatalf("ListNodesForUser err = %v", err)
		}
		if len(l.Nodes) != 1 || l.Nodes[0].PodCount != 0 {
			t.Fatalf("list = %+v, want 1 node with PodCount=0", l.Nodes)
		}
		d, err := s.GetNodeForUser(ctx, uuid.New(), op, "w-1")
		if err != nil {
			t.Fatalf("GetNodeForUser err = %v", err)
		}
		if len(d.Pods) != 0 || d.Node.PodCount != 0 || d.Node.Annotations["secret-note"] != "internal" {
			t.Fatalf("detail = %+v, want no pods and node annotations", d)
		}
		if len(c.bg.Actions()) != 0 {
			t.Fatalf("background client used for user read: %v", c.bg.Actions())
		}
	})

	t.Run("authorized user gets nodes and pods via impersonation", func(t *testing.T) {
		c := newCluster(n, p)
		s := newService(t, c, &fakeStore{mode: "readonly"}, true)
		l, err := s.ListNodesForUser(ctx, uuid.New(), op)
		if err != nil || len(l.Nodes) != 1 || l.Nodes[0].PodCount != 1 {
			t.Fatalf("list = %+v err = %v", l.Nodes, err)
		}
		d, err := s.GetNodeForUser(ctx, uuid.New(), op, "w-1")
		if err != nil || len(d.Pods) != 1 || d.Node.PodCount != 1 {
			t.Fatalf("detail = %+v err = %v", d, err)
		}
		if len(c.bg.Actions()) != 0 || len(c.actors) != 2 {
			t.Fatalf("bg=%d actors=%v", len(c.bg.Actions()), c.actors)
		}
	})
}

func TestWritesImpersonatedAndGuarded(t *testing.T) {
	actor := Actor{Username: "alice", Role: "operator"}
	ctx := context.Background()
	tests := []struct {
		name      string
		mode      string
		missing   bool
		connected bool
		wantErr   error
	}{
		{"full connected", "full", false, true, nil},
		{"readonly", "readonly", false, true, ErrReadonly},
		{"offline", "full", false, false, ErrClusterOffline},
		{"unknown cluster", "full", true, true, ErrClusterNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(node("n1", true, map[string]string{"team": "a", "kubernetes.io/hostname": "n1"},
				corev1.Taint{Key: "node.kubernetes.io/not-ready", Effect: corev1.TaintEffectNoExecute},
				corev1.Taint{Key: "old", Effect: corev1.TaintEffectNoSchedule}))
			s := newService(t, c, &fakeStore{mode: tt.mode, missing: tt.missing}, tt.connected)
			id := uuid.New()

			_, err := s.SetSchedulable(ctx, id, actor, "n1", true)
			if !errors.Is(err, tt.wantErr) && (tt.wantErr != nil || err != nil) {
				t.Fatalf("cordon err = %v, want %v", err, tt.wantErr)
			}
			ch, _ := s.cfg.ValidateLabels(map[string]string{"zone": "b"}, []string{"team"})
			_, lerr := s.SetLabels(ctx, id, actor, "n1", ch)
			desired, _ := s.cfg.ValidateTaints([]Taint{{Key: "dedicated", Value: "gpu", Effect: "NoSchedule"}})
			_, terr := s.SetTaints(ctx, id, actor, "n1", desired)
			if tt.wantErr != nil {
				if !errors.Is(lerr, tt.wantErr) || !errors.Is(terr, tt.wantErr) {
					t.Fatalf("labels err %v, taints err %v", lerr, terr)
				}
				if len(c.actors) != 0 {
					t.Errorf("client created despite error: %v", c.actors)
				}
				return
			}
			if lerr != nil || terr != nil {
				t.Fatalf("labels err %v, taints err %v", lerr, terr)
			}
			n := c.node(t, "n1")
			if !n.Spec.Unschedulable {
				t.Error("not cordoned")
			}
			if n.Labels["zone"] != "b" || n.Labels["team"] != "" || n.Labels["kubernetes.io/hostname"] != "n1" {
				t.Errorf("labels = %v", n.Labels)
			}
			var keys []string
			for _, tn := range n.Spec.Taints {
				keys = append(keys, tn.Key)
			}
			if !slices.Equal(keys, []string{"node.kubernetes.io/not-ready", "dedicated"}) {
				t.Errorf("taints = %v", keys)
			}
			for _, a := range c.actors {
				if a != actor {
					t.Errorf("actor = %+v", a)
				}
			}
			if len(c.actors) != 3 {
				t.Errorf("user clients = %d, want 3", len(c.actors))
			}
			if _, err := s.SetSchedulable(ctx, id, actor, "n1", false); err != nil || c.node(t, "n1").Spec.Unschedulable {
				t.Errorf("uncordon err %v", err)
			}
		})
	}
}

func TestStepExecutor(t *testing.T) {
	users := fakeUsers{"alice": {Username: "alice", Role: "admin"}}
	ctx := context.Background()
	newX := func(c *cluster, mode string) *StepExecutor {
		s := newService(t, c, &fakeStore{mode: mode}, true)
		x, err := NewStepExecutor(s, NewDrainer(s.cfg), users)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	tests := []struct {
		name    string
		op      clustertypes.K8sOperation
		actor   string
		mode    string
		objs    func() *cluster
		wantErr error
		check   func(t *testing.T, c *cluster)
	}{
		{name: "cordon", op: clustertypes.K8sOperation{Op: kubedist.K8sOpCordon, Node: "n1"}, actor: "alice", mode: "full",
			check: func(t *testing.T, c *cluster) {
				if !c.node(t, "n1").Spec.Unschedulable {
					t.Error("not cordoned")
				}
			}},
		{name: "drain", op: clustertypes.K8sOperation{Op: kubedist.K8sOpDrain, Node: "n1", Timeout: time.Second}, actor: "alice", mode: "full",
			check: func(t *testing.T, c *cluster) {
				if c.evictionCount() != 1 {
					t.Errorf("evictions = %d", c.evictionCount())
				}
			}},
		{name: "drain refuses emptyDir by default", op: clustertypes.K8sOperation{Op: kubedist.K8sOpDrain, Node: "n1"}, actor: "alice", mode: "full",
			objs: func() *cluster {
				return newCluster(node("n1", true, nil), pod("a", "x", "n1", owned("ReplicaSet"), withEmptyDir))
			}, wantErr: ErrDrainBlocked},
		{name: "uncordon", op: clustertypes.K8sOperation{Op: kubedist.K8sOpUncordon, Node: "n1"}, actor: "alice", mode: "full"},
		{name: "delete node idempotent", op: clustertypes.K8sOperation{Op: kubedist.K8sOpDeleteNode, Node: "gone"}, actor: "alice", mode: "full"},
		{name: "wait ready", op: clustertypes.K8sOperation{Op: kubedist.K8sOpWaitNodeReady, Node: "n1", Timeout: time.Second}, mode: "readonly"},
		{name: "wait ready times out", op: clustertypes.K8sOperation{Op: kubedist.K8sOpWaitNodeReady, Node: "n2", Timeout: 50 * time.Millisecond},
			mode: "full", wantErr: errAny},
		{name: "disabled actor", op: clustertypes.K8sOperation{Op: kubedist.K8sOpCordon, Node: "n1"}, actor: "bob", mode: "full", wantErr: ErrActorDisabled},
		{name: "readonly cluster", op: clustertypes.K8sOperation{Op: kubedist.K8sOpCordon, Node: "n1"}, actor: "alice", mode: "readonly", wantErr: ErrReadonly},
		{name: "unknown op", op: clustertypes.K8sOperation{Op: "reboot", Node: "n1"}, actor: "alice", mode: "full", wantErr: errAny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(node("n1", true, nil), node("n2", false, nil), pod("a", "p", "n1", owned("ReplicaSet")))
			if tt.objs != nil {
				c = tt.objs()
			}
			x := newX(c, tt.mode)
			_, err := x.ExecuteK8sOp(ctx, uuid.New(), tt.actor, tt.op, nil)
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
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, c)
			}
			if tt.op.Op == kubedist.K8sOpWaitNodeReady && len(c.actors) != 0 {
				t.Error("wait-node-ready must not impersonate")
			}
		})
	}

	// DeleteNode (provisioning.NodeDeleter) needs the actor in the context.
	c := newCluster(node("n1", true, nil))
	x := newX(c, "full")
	if err := x.DeleteNode(ctx, uuid.New(), "n1"); err == nil {
		t.Error("DeleteNode without actor accepted")
	}
	if err := x.DeleteNode(WithActor(ctx, "alice"), uuid.New(), "n1"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.ExecuteStep(ctx, uuid.New(), "alice", kubedist.Step{Kind: kubedist.StepAgent, NodeName: "n1"}, nil); err == nil {
		t.Error("agent step accepted")
	}
	if _, err := x.ExecuteStep(ctx, uuid.New(), "alice", kubedist.Step{Kind: kubedist.StepUncordon, NodeName: "n1"}, nil); !errors.Is(err, ErrNodeNotFound) {
		t.Errorf("uncordon deleted node: err = %v", err)
	}
}

func TestDrainJobExecute(t *testing.T) {
	c := newCluster(node("n1", true, nil), pod("a", "p", "n1", owned("ReplicaSet")), pod("a", "b", "n1"))
	s := newService(t, c, &fakeStore{mode: "full"}, true)
	aud := &fakeAudit{}
	j := &DrainJobs{Svc: s, Drainer: NewDrainer(s.cfg), Users: fakeUsers{"alice": {Username: "alice", Role: "operator"}}, Audit: aud}
	cid := uuid.New()
	tests := []struct {
		name    string
		p       DrainPayload
		wantErr bool
		result  string
	}{
		{"unmanaged refused", DrainPayload{ClusterID: cid, Node: "n1", Actor: "alice", GracePeriodSeconds: -1}, true, "error"},
		{"forced", DrainPayload{ClusterID: cid, Node: "n1", Actor: "alice", Force: true, GracePeriodSeconds: -1, AuditID: "x"}, false, "ok"},
		{"unknown actor", DrainPayload{ClusterID: cid, Node: "n1", Actor: "mallory", GracePeriodSeconds: -1}, true, "error"},
		{"bad timeout", DrainPayload{ClusterID: cid, Node: "n1", Actor: "alice", TimeoutSeconds: 1 << 30}, true, "error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := len(aud.entries)
			_, err := j.execute(context.Background(), tt.p, uuid.New(), uuid.NullUUID{}, &progress{})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if len(aud.entries) != before+1 {
				t.Fatalf("audit entries = %d", len(aud.entries)-before)
			}
			e := aud.entries[len(aud.entries)-1]
			if e.Action != ActionDrainResult || e.Result != tt.result || e.TargetID != TargetID(cid, "n1") || e.Actor != tt.p.Actor {
				t.Errorf("entry = %+v", e)
			}
		})
	}
}
