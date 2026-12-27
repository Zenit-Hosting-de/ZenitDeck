package k8smonitor

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func pemCert(t *testing.T, cn string, notAfter time.Time, ca bool) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: notAfter.Add(-365 * 24 * time.Hour), NotAfter: notAfter, IsCA: ca, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

type bgClients struct {
	cs  kubernetes.Interface
	err error
}

func (b bgClients) Background(uuid.UUID) (kubernetes.Interface, error) { return b.cs, b.err }

type fakeMetrics struct {
	nodes, pods string
	err         error
}

func (f fakeMetrics) GetRaw(_ context.Context, _ uuid.UUID, path string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	if path == "/apis/metrics.k8s.io/v1beta1/nodes" {
		return []byte(f.nodes), nil
	}
	return []byte(f.pods), nil
}

func newFake(t *testing.T, secretsForbidden bool, objs ...runtime.Object) *fake.Clientset {
	cs := fake.NewClientset(objs...)
	cs.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.33.1+k3s1"}
	if secretsForbidden {
		cs.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "k3s-serving", errors.New("rbac"))
		})
	}
	return cs
}

// failing makes verb on resource fail with a transient error.
func failing(cs *fake.Clientset, verb, resource string) *fake.Clientset {
	cs.PrependReactor(verb, resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewTimeoutError("slow", 1)
	})
	return cs
}

func TestCollect(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	caPEM := pemCert(t, "k3s-server-ca", now.Add(3650*24*time.Hour), true)
	servingPEM := pemCert(t, "k3s", now.Add(5*24*time.Hour), false)
	objs := func() []runtime.Object {
		n := tnode("n1", corev1.ConditionTrue)
		p := tpod("app", "web", corev1.PodRunning, time.Hour)
		p.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
		return []runtime.Object{&n, &p,
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-root-ca.crt"}, Data: map[string]string{"ca.crt": caPEM}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "extension-apiserver-authentication"},
				Data: map[string]string{"client-ca-file": caPEM + "garbage"}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "k3s-serving"}, Data: map[string][]byte{"tls.crt": []byte(servingPEM)}},
			&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "e1"}, Type: corev1.EventTypeWarning, LastTimestamp: metav1.NewTime(now.Add(-time.Minute))},
			&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "e2"}, Type: corev1.EventTypeWarning, LastTimestamp: metav1.NewTime(now.Add(-time.Hour))},
			&corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "e3"}, Type: corev1.EventTypeNormal, LastTimestamp: metav1.NewTime(now)},
		}
	}
	nodesJSON := `{"items":[{"metadata":{"name":"n1"},"timestamp":"2026-12-07T12:00:00Z","usage":{"cpu":"500m","memory":"1Gi"}}]}`
	podsJSON := `{"items":[{"metadata":{"namespace":"app","name":"web"},"timestamp":"2026-12-07T12:00:00Z","containers":[{"name":"c","usage":{"cpu":"100m","memory":"10Mi"}}]}]}`
	tests := []struct {
		name          string
		cl            ClusterInfo
		clients       bgClients
		metrics       k8smetrics.Getter
		wantReachable bool
		wantCerts     []string
		wantMetrics   bool
		wantEvents    int
		// wantIncomplete are the problem kinds not fully evaluated.
		wantIncomplete []string
	}{
		{name: "full", cl: ClusterInfo{ID: cID, Name: "prod", Connected: true}, clients: bgClients{cs: newFake(t, false, objs()...)},
			metrics: fakeMetrics{nodes: nodesJSON, pods: podsJSON}, wantReachable: true,
			wantCerts: []string{"cluster-ca", "apiserver-serving"}, wantMetrics: true, wantEvents: 1},
		{name: "secrets forbidden, metrics-server missing", cl: ClusterInfo{ID: cID, Name: "prod", Connected: true},
			clients: bgClients{cs: newFake(t, true, objs()...)}, metrics: fakeMetrics{err: k8smetrics.ErrUnavailable},
			wantReachable: true, wantCerts: []string{"cluster-ca"}, wantEvents: 1},
		{name: "pod list and certificate source fail", cl: ClusterInfo{ID: cID, Name: "prod", Connected: true},
			clients:       bgClients{cs: failing(failing(newFake(t, false, objs()...), "list", "pods"), "get", "secrets")},
			wantReachable: true, wantCerts: []string{"cluster-ca"}, wantEvents: 1,
			wantIncomplete: []string{KindPodCrashLoop, KindPodImagePull, KindPodPending, KindPodFailed, KindCertExpiry}},
		{name: "agent offline", cl: ClusterInfo{ID: cID, Name: "prod"}, clients: bgClients{cs: newFake(t, false)}},
		{name: "client error", cl: ClusterInfo{ID: cID, Name: "prod", Connected: true}, clients: bgClients{err: errors.New("no tunnel")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Collector{Cfg: Defaults(), Clients: tt.clients, Metrics: tt.metrics}
			s := c.Collect(context.Background(), tt.cl, now)
			if s.Reachable != tt.wantReachable {
				t.Fatalf("reachable = %v (%s)", s.Reachable, s.Err)
			}
			if !tt.wantReachable {
				h, _ := Classify(Defaults(), s)
				if h.State != StateUnreachable || slices.Contains(h.Incomplete, KindClusterUnreachable) ||
					!slices.Contains(h.Incomplete, KindNodeNotReady) || !slices.Contains(h.Incomplete, KindCertExpiry) {
					t.Fatalf("state = %s, incomplete %v", h.State, h.Incomplete)
				}
				return
			}
			if !slices.Equal(s.Incomplete, tt.wantIncomplete) {
				t.Errorf("incomplete = %v, want %v", s.Incomplete, tt.wantIncomplete)
			}
			var srcs []string
			for _, c := range s.Certificates {
				srcs = append(srcs, c.Source)
			}
			if !slices.Equal(srcs, tt.wantCerts) {
				t.Errorf("cert sources = %v, want %v", srcs, tt.wantCerts)
			}
			if s.Distribution != DistK3s || s.Version != "v1.33.1+k3s1" || len(s.Nodes) != 1 || (len(s.Pods) != 1 && tt.wantIncomplete == nil) {
				t.Errorf("snapshot = %s %s %d %d", s.Distribution, s.Version, len(s.Nodes), len(s.Pods))
			}
			if s.WarningEvents != tt.wantEvents {
				t.Errorf("warning events = %d", s.WarningEvents)
			}
			h, _ := Classify(Defaults(), s)
			if h.MetricsAvailable != tt.wantMetrics {
				t.Errorf("metrics = %v (%s)", h.MetricsAvailable, h.MetricsError)
			}
			if tt.wantMetrics && (len(s.PodUsage) != 1 || h.CPUUsageCores != 0.5) {
				t.Errorf("usage = %v %v", s.PodUsage, h.CPUUsageCores)
			}
			if tt.name == "full" && h.ProblemCounts[KindCertExpiry] != 1 {
				t.Errorf("cert problems = %v", h.ProblemCounts)
			}
		})
	}
}

func TestListAllLimits(t *testing.T) {
	calls := 0
	items, trunc, err := listAll(context.Background(), 5, func(o metav1.ListOptions) ([]int, string, error) {
		calls++
		return []int{1, 2, 3}, "more", nil
	})
	if err != nil || !trunc || len(items) != 5 || calls != 2 {
		t.Fatalf("items %v trunc %v err %v calls %d", items, trunc, err, calls)
	}
}

// --- monitor ---------------------------------------------------------------------

type fakeStore struct {
	mu       sync.Mutex
	clusters []sqlc.ListK8sClustersForMonitoringRow
	health   map[uuid.UUID]sqlc.UpsertK8sClusterHealthParams
	metrics  []sqlc.InsertK8sMetricsParams
	rangeArg sqlc.RangeK8sMetricsParams
	rows     []sqlc.RangeK8sMetricsRow
	top      []sqlc.TopK8sMetricObjectsRow
}

func (f *fakeStore) ListK8sClustersForMonitoring(context.Context) ([]sqlc.ListK8sClustersForMonitoringRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.clusters), nil
}

func (f *fakeStore) UpsertK8sClusterHealth(_ context.Context, p sqlc.UpsertK8sClusterHealthParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.health[p.K8sClusterID] = p
	return nil
}

func (f *fakeStore) ListK8sClusterHealth(context.Context) ([]sqlc.K8sClusterHealth, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlc.K8sClusterHealth
	for id, h := range f.health {
		out = append(out, sqlc.K8sClusterHealth{K8sClusterID: id, State: h.State, CheckedAt: h.CheckedAt, Health: h.Health})
	}
	return out, nil
}

func (f *fakeStore) InsertK8sMetrics(_ context.Context, p sqlc.InsertK8sMetricsParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metrics = append(f.metrics, p)
	return int64(len(p.Scopes)), nil
}

func (f *fakeStore) RangeK8sMetrics(_ context.Context, p sqlc.RangeK8sMetricsParams) ([]sqlc.RangeK8sMetricsRow, error) {
	f.rangeArg = p
	return f.rows, nil
}

func (f *fakeStore) TopK8sMetricObjects(context.Context, sqlc.TopK8sMetricObjectsParams) ([]sqlc.TopK8sMetricObjectsRow, error) {
	return f.top, nil
}

type fakeCollector map[uuid.UUID]Snapshot

func (f fakeCollector) Collect(_ context.Context, cl ClusterInfo, now time.Time) Snapshot {
	s := f[cl.ID]
	s.ClusterID, s.ClusterName, s.Time, s.AgentConnected = cl.ID, cl.Name, now, cl.Connected
	return s
}

func TestMonitorTick(t *testing.T) {
	c2 := uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	st := &fakeStore{health: map[uuid.UUID]sqlc.UpsertK8sClusterHealthParams{},
		clusters: []sqlc.ListK8sClustersForMonitoringRow{{ID: cID, Name: "prod"}, {ID: c2, Name: "stage"}}}
	ok := base()
	ok.MetricsChecked = true
	ok.NodeUsage = map[string]k8smetrics.Usage{"n1": {CPUCores: 1, MemoryBytes: 2}}
	ok.PodUsage = map[k8smetrics.PodKey]k8smetrics.Usage{{Namespace: "app", Name: "web"}: {CPUCores: 0.1}}
	ok.Nodes[1] = tnode("n2", corev1.ConditionFalse)
	clk := t0
	m, err := New(Defaults(), Deps{Store: st, Collector: fakeCollector{cID: ok}, Log: quietLog(),
		Connected: func(id uuid.UUID) bool { return id == cID }, Now: func() time.Time { return clk }})
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel := m.Subscribe(cID)
	defer cancel()
	if err := m.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case h := <-ch:
		if h.State != StateCritical {
			t.Fatalf("watched state = %s", h.State)
		}
	default:
		t.Fatal("no health published")
	}
	h, found := m.Health(cID)
	if !found || h.NodesReady != 1 {
		t.Fatalf("health = %+v", h)
	}
	if h2, _ := m.Health(c2); h2.State != StateUnreachable {
		t.Fatalf("offline cluster state = %s", h2.State)
	}
	if st.health[cID].State != StateCritical || len(st.health) != 2 {
		t.Fatalf("stored = %v", st.health)
	}
	// Metrics: only the reachable cluster; cluster + node + pod rows.
	if len(st.metrics) != 1 || !slices.Equal(st.metrics[0].Scopes, []string{ScopeCluster, ScopeNode, ScopePod}) {
		t.Fatalf("metrics = %+v", st.metrics)
	}
	probs, _, _ := m.Problems(cID, ProblemFilter{MinSeverity: SeverityCritical})
	if len(probs) != 1 || probs[0].Kind != KindNodeNotReady {
		t.Fatalf("problems = %+v", probs)
	}

	states, _ := m.K8sClusterStates(context.Background())
	slices.SortFunc(states, func(a, b alerts.K8sClusterState) int { return compareStr(a.ClusterName, b.ClusterName) })
	if len(states) != 2 || !states[0].Known || states[0].Findings[0].Kind != alerts.FindingNodeNotReady ||
		states[1].Findings[0].Kind != alerts.FindingClusterUnreachable {
		t.Fatalf("states = %+v", states)
	}
	// The unreachable cluster cannot clear node, pod, PVC or certificate alerts.
	if len(states[0].Incomplete) != 0 || states[1].Evaluated(alerts.K8sKindNodeNotReady) ||
		states[1].Evaluated(alerts.K8sKindPodCrashLoop) || !states[1].Evaluated(alerts.K8sKindClusterUnreachable) {
		t.Fatalf("incomplete = %v / %v", states[0].Incomplete, states[1].Incomplete)
	}
	// Stale data is unknown.
	clk = clk.Add(time.Hour)
	states, _ = m.K8sClusterStates(context.Background())
	if states[0].Known || states[1].Known {
		t.Fatal("stale states known")
	}

	// A fresh monitor loads the stored health but reports it as not known
	// until it collected itself.
	m2, _ := New(Defaults(), Deps{Store: st, Collector: fakeCollector{}, Log: quietLog(), Now: func() time.Time { return t0 }})
	if err := m2.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h, ok := m2.Health(cID); !ok || h.State != StateCritical || h.NodesReady != 1 {
		t.Fatalf("loaded = %+v", h)
	}
	states, _ = m2.K8sClusterStates(context.Background())
	for _, s := range states {
		if s.Known {
			t.Fatal("loaded state known")
		}
	}

	// Removed clusters are dropped (including closing subscriber channels).
	c2Ch, cancelC2 := m.Subscribe(c2)
	st.mu.Lock()
	st.clusters = st.clusters[:1]
	st.mu.Unlock()
	_ = m.Tick(context.Background())
	if _, ok := m.Health(c2); ok {
		t.Fatal("removed cluster still present")
	}
	select {
	case _, ok := <-c2Ch:
		if ok {
			t.Fatal("removed cluster subscriber channel received unexpected value instead of closing")
		}
	default:
		t.Fatal("removed cluster subscriber channel was not closed by Tick")
	}
	m.mu.RLock()
	_, c2Sub := m.subs[c2]
	m.mu.RUnlock()
	if c2Sub {
		t.Fatal("removed cluster subscriber entry leaked in m.subs")
	}
	cancelC2()

	c1Ch, cancelC1 := m.Subscribe(cID)
	m.ForgetCluster(cID)
	if _, ok := m.Health(cID); ok {
		t.Fatal("forgotten cluster still present")
	}
	select {
	case _, ok := <-c1Ch:
		if ok {
			t.Fatal("forgotten cluster subscriber channel received unexpected value instead of closing")
		}
	default:
		t.Fatal("forgotten cluster subscriber channel was not closed by ForgetCluster")
	}
	m.mu.RLock()
	_, c1Sub := m.subs[cID]
	m.mu.RUnlock()
	if c1Sub {
		t.Fatal("forgotten cluster subscriber entry leaked in m.subs")
	}
	cancelC1()
}

func TestMonitorCloseSubsConcurrent(t *testing.T) {
	c2 := uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	rows := []sqlc.ListK8sClustersForMonitoringRow{{ID: cID, Name: "prod"}, {ID: c2, Name: "stage"}}
	st := &fakeStore{health: map[uuid.UUID]sqlc.UpsertK8sClusterHealthParams{}, clusters: slices.Clone(rows)}
	m, err := New(Defaults(), Deps{Store: st, Collector: fakeCollector{cID: base(), c2: base()}, Log: quietLog(),
		Connected: func(uuid.UUID) bool { return true }, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatal(err)
	}

	// Blocked watcher wakes up immediately on ForgetCluster.
	watchCh, cancelWatch := m.Subscribe(cID)
	defer cancelWatch()
	woke := make(chan bool, 1)
	go func() {
		_, ok := <-watchCh
		woke <- ok
	}()
	m.ForgetCluster(cID)
	select {
	case ok := <-woke:
		if ok {
			t.Fatal("watcher received health instead of close signal")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked watcher did not wake up on ForgetCluster")
	}

	// Concurrent Subscribe/cancel, ForgetCluster and Tick must never race or double-close.
	var wg sync.WaitGroup
	const iters = 200
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range iters {
				id := cID
				if i%2 == 1 {
					id = c2
				}
				ch, cancel := m.Subscribe(id)
				if i%3 == 0 {
					cancel()
					cancel()
					continue
				}
				select {
				case <-ch:
				default:
				}
				cancel()
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range iters {
				if i%2 == 0 {
					m.ForgetCluster(cID)
				} else {
					m.ForgetCluster(c2)
				}
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range iters {
				st.mu.Lock()
				switch i % 3 {
				case 0:
					st.clusters = slices.Clone(rows)
				case 1:
					st.clusters = slices.Clone(rows[:1])
				default:
					st.clusters = nil
				}
				st.mu.Unlock()
				_ = m.Tick(context.Background())
			}
		}()
	}
	wg.Wait()
}

func TestPlanStep(t *testing.T) {
	cfg := Defaults()
	tests := []struct {
		name     string
		from, to time.Time
		step     time.Duration
		want     time.Duration
		wantErr  bool
	}{
		{name: "minimum is interval", from: t0, to: t0.Add(time.Hour), want: time.Minute},
		{name: "explicit larger step", from: t0, to: t0.Add(time.Hour), step: 5 * time.Minute, want: 5 * time.Minute},
		{name: "points cap", from: t0, to: t0.Add(7 * 24 * time.Hour), step: time.Minute, want: 605 * time.Second},
		{name: "reversed", from: t0, to: t0.Add(-time.Hour), wantErr: true},
		{name: "too long", from: t0, to: t0.Add(40 * 24 * time.Hour), wantErr: true},
		{name: "negative step", from: t0, to: t0.Add(time.Hour), step: -1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.PlanStep(tt.from, tt.to, tt.step)
			if (err != nil) != tt.wantErr || (!tt.wantErr && got != tt.want) {
				t.Fatalf("step = %v err = %v, want %v", got, err, tt.want)
			}
		})
	}
}

func TestQueryMetrics(t *testing.T) {
	st := &fakeStore{health: map[uuid.UUID]sqlc.UpsertK8sClusterHealthParams{},
		top: []sqlc.TopK8sMetricObjectsRow{{Name: "n1"}, {Name: "n2"}},
		rows: []sqlc.RangeK8sMetricsRow{
			{Bucket: t0, Name: "n1", CpuCores: 1, CpuAllocatableCores: 4, MemoryBytes: 10},
			{Bucket: t0.Add(time.Minute), Name: "n1", CpuCores: 2, CpuAllocatableCores: 4, MemoryBytes: 20},
			{Bucket: t0, Name: "n2", CpuCores: 1},
		}}
	m, _ := New(Defaults(), Deps{Store: st, Collector: fakeCollector{}, Log: quietLog()})
	tests := []struct {
		name       string
		q          MetricsQuery
		wantErr    bool
		wantSeries []string // object|field
		wantObjs   []string
	}{
		{name: "node top objects, cpu percent skips missing allocatable",
			q:          MetricsQuery{ClusterID: cID, From: t0, To: t0.Add(time.Hour), Scope: ScopeNode, Fields: []string{FieldCPUPercent, FieldCPUPercent}},
			wantSeries: []string{"n1|cpu_percent"}, wantObjs: []string{"n1", "n2"}},
		{name: "explicit objects", q: MetricsQuery{ClusterID: cID, From: t0, To: t0.Add(time.Hour), Scope: ScopeNode,
			Objects: []string{"n1"}, Fields: []string{FieldCPUCores}},
			wantSeries: []string{"n1|cpu_cores", "n2|cpu_cores"}, wantObjs: []string{"n1"}},
		{name: "field not in scope", q: MetricsQuery{ClusterID: cID, From: t0, To: t0.Add(time.Hour), Scope: ScopePod,
			Fields: []string{FieldNodesReady}}, wantErr: true},
		{name: "unknown scope", q: MetricsQuery{ClusterID: cID, From: t0, To: t0.Add(time.Hour), Scope: "x"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := m.QueryMetrics(context.Background(), tt.q)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidQuery) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			var got []string
			for _, s := range res.Series {
				got = append(got, s.Object+"|"+s.Field)
			}
			if !slices.Equal(got, tt.wantSeries) {
				t.Errorf("series = %v, want %v", got, tt.wantSeries)
			}
			if !slices.Equal(st.rangeArg.Objects, tt.wantObjs) {
				t.Errorf("objects = %v", st.rangeArg.Objects)
			}
			if res.Step != time.Minute || st.rangeArg.StepSeconds != 60 {
				t.Errorf("step = %v", res.Step)
			}
		})
	}
	// percent values
	res, _ := m.QueryMetrics(context.Background(), MetricsQuery{ClusterID: cID, From: t0, To: t0.Add(time.Hour), Scope: ScopeNode,
		Objects: []string{"n1"}, Fields: []string{FieldCPUPercent}})
	if p := res.Series[0].Points; len(p) != 2 || p[0].Value != 25 || p[1].Value != 50 {
		t.Fatalf("points = %+v", p)
	}
}
