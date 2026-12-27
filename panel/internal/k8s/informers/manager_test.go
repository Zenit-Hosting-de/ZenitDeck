package informers

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func newManager(t *testing.T, cfg Config, fc *fakeClients) (*Manager, *clock) {
	t.Helper()
	m, err := NewManager(cfg, fc, nil)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	m.now = clk.now
	t.Cleanup(m.Shutdown)
	return m, clk
}

func running(m *Manager, cluster uuid.UUID) map[schema.GroupVersionResource]InformerStat {
	out := map[schema.GroupVersionResource]InformerStat{}
	for _, s := range m.Stats() {
		if s.ClusterID == cluster {
			out[s.GVR] = s
		}
	}
	return out
}

func TestManagerRefcountAndIdleTeardown(t *testing.T) {
	fc := &fakeClients{dyn: newFakeDynamic(obj("apps/v1", "Deployment", "a", "web", nil))}
	cfg := testConfig()
	cfg.IdleTimeout = D(5 * time.Minute)
	m, clk := newManager(t, cfg, fc)
	cluster := uuid.New()
	ctx := context.Background()

	s1, err := m.Subscribe(ctx, cluster, deploymentsGVR, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := m.Subscribe(ctx, cluster, deploymentsGVR, Filter{Namespace: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s1.Initial) != 1 || len(s2.Initial) != 1 {
		t.Fatalf("initial = %d/%d, want 1/1", len(s1.Initial), len(s2.Initial))
	}

	steps := []struct {
		name        string
		do          func()
		wantRunning bool
		wantRefs    int
	}{
		{"two subscribers", func() {}, true, 2},
		{"one closed, long time passes", func() { s1.Close(); s1.Close(); clk.add(time.Hour); m.Sweep() }, true, 1},
		{"last closed", func() { s2.Close() }, true, 0},
		{"idle shorter than timeout", func() { clk.add(4 * time.Minute); m.Sweep() }, true, 0},
		{"idle reached timeout", func() { clk.add(time.Minute); m.Sweep() }, false, 0},
	}
	for _, st := range steps {
		st.do()
		r := running(m, cluster)
		got, ok := r[deploymentsGVR]
		if ok != st.wantRunning {
			t.Fatalf("%s: running = %v, want %v", st.name, ok, st.wantRunning)
		}
		if ok && got.Refs != st.wantRefs {
			t.Fatalf("%s: refs = %d, want %d", st.name, got.Refs, st.wantRefs)
		}
		// The always-on informers never stop.
		for _, gvr := range []schema.GroupVersionResource{podsGVR, nodesGVR, namespacesGVR, eventsGVR} {
			if s, ok := r[gvr]; !ok || !s.AlwaysOn {
				t.Fatalf("%s: always-on %s not running", st.name, gvr)
			}
		}
	}
	if m.Subscribers() != 0 {
		t.Fatalf("subscribers = %d", m.Subscribers())
	}

	// A new subscription restarts the informer.
	s3, err := m.Subscribe(ctx, cluster, deploymentsGVR, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if r := running(m, cluster); r[deploymentsGVR].Refs != 1 {
		t.Fatalf("restarted informer refs = %d", r[deploymentsGVR].Refs)
	}
}

func TestManagerListDoesNotKeepReference(t *testing.T) {
	fc := &fakeClients{dyn: newFakeDynamic(obj("v1", "ConfigMap", "a", "x", nil), obj("v1", "ConfigMap", "b", "y", nil))}
	m, clk := newManager(t, testConfig(), fc)
	cluster := uuid.New()
	items, err := m.List(context.Background(), cluster, configmapsGVR, Filter{Namespace: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].GetName() != "y" {
		t.Fatalf("items = %v", names(items))
	}
	if r := running(m, cluster); r[configmapsGVR].Refs != 0 {
		t.Fatalf("refs = %d after List", r[configmapsGVR].Refs)
	}
	clk.add(6 * time.Minute)
	m.Sweep()
	if _, ok := running(m, cluster)[configmapsGVR]; ok {
		t.Fatal("informer still running after idle timeout")
	}
}

func names(items []*unstructured.Unstructured) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.GetNamespace()+"/"+i.GetName())
	}
	return out
}

func TestSubscribeFilterAndEvents(t *testing.T) {
	seed := []runtime.Object{
		obj("v1", "Pod", "a", "p1", map[string]string{"app": "web"}),
		obj("v1", "Pod", "a", "p2", map[string]string{"app": "db"}),
		obj("v1", "Pod", "b", "p3", map[string]string{"app": "web"}),
	}
	tests := []struct {
		name        string
		filter      string
		ns          string
		wantInitial []string
		// change is created in namespace changeNS with labels changeLabels.
		changeNS     string
		changeLabels map[string]string
		wantEvents   bool
	}{
		{"all", "", "", []string{"a/p1", "a/p2", "b/p3"}, "c", nil, true},
		{"namespace", "", "a", []string{"a/p1", "a/p2"}, "a", nil, true},
		{"namespace other change", "", "a", []string{"a/p1", "a/p2"}, "b", nil, false},
		{"selector", "app=web", "", []string{"a/p1", "b/p3"}, "c", map[string]string{"app": "web"}, true},
		{"selector no match", "app=web", "", []string{"a/p1", "b/p3"}, "c", map[string]string{"app": "db"}, false},
		{"namespace and selector", "app in (db)", "a", []string{"a/p2"}, "a", map[string]string{"app": "db"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeClients{dyn: newFakeDynamic(seed...)}
			m, _ := newManager(t, testConfig(), fc)
			cluster := uuid.New()
			sel, err := ParseLabelSelector(tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			s, err := m.Subscribe(context.Background(), cluster, podsGVR, Filter{Namespace: tc.ns, Selector: sel})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if got := names(s.Initial); fmt.Sprint(got) != fmt.Sprint(tc.wantInitial) {
				t.Fatalf("initial = %v, want %v", got, tc.wantInitial)
			}
			waitWatch(t, fc.dyn, podsGVR)
			ri := fc.dyn.Resource(podsGVR).Namespace(tc.changeNS)
			o := obj("v1", "Pod", tc.changeNS, "new", tc.changeLabels)
			if _, err := ri.Create(context.Background(), o, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			o.SetAnnotations(map[string]string{"x": "1"})
			if _, err := ri.Update(context.Background(), o, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := ri.Delete(context.Background(), "new", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if !tc.wantEvents {
				select {
				case ev := <-s.Events():
					t.Fatalf("unexpected event %v %s", ev.Type, ev.Object.GetName())
				case <-time.After(200 * time.Millisecond):
				}
				return
			}
			for _, want := range []EventType{Added, Modified, Deleted} {
				select {
				case ev := <-s.Events():
					if ev.Type != want || ev.Object.GetName() != "new" {
						t.Fatalf("event = %v %s, want %v new", ev.Type, ev.Object.GetName(), want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("no %v event", want)
				}
			}
		})
	}
}

func TestManagerRefusals(t *testing.T) {
	tests := []struct {
		name    string
		gvr     schema.GroupVersionResource
		setup   func(*Config, *fakeClients)
		wantErr error
	}{
		{"secrets never cached", SecretsGVR, nil, ErrSecretsNotCached},
		{"secrets other version", schema.GroupVersionResource{Version: "v2", Resource: "secrets"}, nil, ErrSecretsNotCached},
		{"invalid gvr", schema.GroupVersionResource{Version: "v1", Resource: "Pods/../x"}, nil, ErrInvalidGVR},
		{"too many informers", deploymentsGVR, func(c *Config, _ *fakeClients) { c.MaxInformersPerCluster = len(c.AlwaysOn) + 1 }, ErrTooManyInformers},
		{"too many watchers", configmapsGVR, func(c *Config, _ *fakeClients) { c.MaxSubscribers = 1 }, ErrTooManyWatchers},
		{"client error", configmapsGVR, func(_ *Config, f *fakeClients) { f.dynErr = errors.New("no tunnel") }, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			fc := &fakeClients{dyn: newFakeDynamic()}
			if tc.setup != nil {
				tc.setup(&cfg, fc)
			}
			m, _ := newManager(t, cfg, fc)
			cluster := uuid.New()
			if tc.name == "too many informers" || tc.name == "too many watchers" {
				// Occupy the last slot first.
				s, err := m.Subscribe(context.Background(), cluster, configmapsGVR, Filter{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			_, err := m.Subscribe(context.Background(), cluster, tc.gvr, Filter{})
			if err == nil {
				t.Fatal("Subscribe succeeded")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	fc := &fakeClients{dyn: newFakeDynamic()}
	cfg := testConfig()
	cfg.SubscriberBuffer = 16
	m, _ := newManager(t, cfg, fc)
	cluster := uuid.New()
	s, err := m.Subscribe(context.Background(), cluster, configmapsGVR, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	waitWatch(t, fc.dyn, configmapsGVR)
	for i := range 40 {
		if _, err := fc.dyn.Resource(configmapsGVR).Namespace("a").Create(context.Background(),
			obj("v1", "ConfigMap", "a", fmt.Sprintf("c%d", i), nil), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("slow subscriber not dropped")
	}
	if !errors.Is(s.Err(), ErrSlowSubscriber) {
		t.Fatalf("err = %v", s.Err())
	}
	s.Close()
	if m.Subscribers() != 0 {
		t.Fatalf("subscribers = %d", m.Subscribers())
	}
}

func TestStopClusterAndShutdownEndSubscriptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Manager, uuid.UUID)
		want error
	}{
		{"stop cluster", func(m *Manager, id uuid.UUID) { m.StopCluster(id) }, ErrClusterStopped},
		{"shutdown", func(m *Manager, _ uuid.UUID) { m.Shutdown() }, ErrManagerStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeClients{dyn: newFakeDynamic()}
			m, _ := newManager(t, testConfig(), fc)
			cluster := uuid.New()
			if err := m.StartCluster(cluster); err != nil {
				t.Fatal(err)
			}
			if n := len(running(m, cluster)); n != 4 {
				t.Fatalf("always-on informers = %d, want 4", n)
			}
			s, err := m.Subscribe(context.Background(), cluster, configmapsGVR, Filter{})
			if err != nil {
				t.Fatal(err)
			}
			tc.stop(m, cluster)
			<-s.Done()
			if !errors.Is(s.Err(), tc.want) {
				t.Fatalf("err = %v, want %v", s.Err(), tc.want)
			}
			s.Close()
			if n := len(running(m, cluster)); n != 0 {
				t.Fatalf("informers after stop = %d", n)
			}
		})
	}
}

func TestStopClusterPreventsResurrectionAndInvalidatesCaches(t *testing.T) {
	fc := &fakeClients{dyn: newFakeDynamic(), disc: fakeDiscovery(coreList), kube: ssarFake(new(atomic.Int32), func(*authorizationv1.ResourceAttributes) (bool, error) { return true, nil })}
	cfg := testConfig()
	m, clk := newManager(t, cfg, fc)
	disc := NewDiscovery(cfg, fc)
	acc := NewAccessChecker(cfg, fc)
	m.SetDiscovery(disc)
	m.SetAccessChecker(acc)

	c1, c2 := uuid.New(), uuid.New()
	ctx := context.Background()
	if err := m.StartCluster(c1); err != nil {
		t.Fatal(err)
	}
	if _, err := disc.Get(ctx, c1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := disc.Get(ctx, c2, false); err != nil {
		t.Fatal(err)
	}
	if err := acc.Check(ctx, AccessRequest{ClusterID: c1, User: User{Name: "alice", Roles: []string{"readonly"}}, Verb: "list", GVR: podsGVR}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Check(ctx, AccessRequest{ClusterID: c2, User: User{Name: "alice", Roles: []string{"readonly"}}, Verb: "list", GVR: podsGVR}); err != nil {
		t.Fatal(err)
	}

	m.StopCluster(c1)

	if err := m.StartCluster(c1); !errors.Is(err, ErrClusterStopped) {
		t.Fatalf("StartCluster after StopCluster = %v, want ErrClusterStopped", err)
	}
	if _, err := m.List(ctx, c1, configmapsGVR, Filter{}); !errors.Is(err, ErrClusterStopped) {
		t.Fatalf("List after StopCluster = %v, want ErrClusterStopped", err)
	}
	if _, err := m.Subscribe(ctx, c1, configmapsGVR, Filter{}); !errors.Is(err, ErrClusterStopped) {
		t.Fatalf("Subscribe after StopCluster = %v, want ErrClusterStopped", err)
	}
	if n := len(running(m, c1)); n != 0 {
		t.Fatalf("cluster resurrected with %d informers", n)
	}

	disc.mu.Lock()
	_, c1Disc := disc.entries[c1]
	_, c2Disc := disc.entries[c2]
	disc.mu.Unlock()
	if c1Disc || !c2Disc {
		t.Fatalf("discovery entries after StopCluster: c1=%v c2=%v, want false/true", c1Disc, c2Disc)
	}
	acc.mu.Lock()
	accLen := len(acc.entries)
	acc.mu.Unlock()
	if accLen != 1 {
		t.Fatalf("access cache entries after StopCluster = %d, want 1 (only c2)", accLen)
	}

	// Tombstones expire cleanly on Sweep so deletedClusters stays bounded.
	clk.add(deletedClusterTTL + time.Second)
	m.Sweep()
	m.mu.Lock()
	_, stillTombstoned := m.deletedClusters[c1]
	m.mu.Unlock()
	if stillTombstoned {
		t.Fatal("expired deleted cluster tombstone not pruned by Sweep")
	}
}

func TestManagerRunSweeps(t *testing.T) {
	fc := &fakeClients{dyn: newFakeDynamic()}
	cfg := testConfig()
	cfg.SweepInterval = D(time.Second)
	cfg.IdleTimeout = D(10 * time.Second)
	m, err := NewManager(cfg, fc, nil)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Now()}
	m.now = clk.now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	cluster := uuid.New()
	if _, err := m.List(ctx, cluster, configmapsGVR, Filter{}); err != nil {
		t.Fatal(err)
	}
	clk.add(time.Minute)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := running(m, cluster)[configmapsGVR]; !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not sweep the idle informer")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if _, err := m.Subscribe(context.Background(), cluster, configmapsGVR, Filter{}); !errors.Is(err, ErrManagerStopped) {
		t.Fatalf("Subscribe after stop: %v", err)
	}
}

func TestStripManagedFields(t *testing.T) {
	o := obj("v1", "ConfigMap", "a", "x", nil)
	o.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl"}})
	fc := &fakeClients{dyn: newFakeDynamic(o)}
	m, _ := newManager(t, testConfig(), fc)
	items, err := m.List(context.Background(), uuid.New(), configmapsGVR, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].GetManagedFields() != nil {
		t.Fatalf("managedFields kept: %v", items)
	}
}
