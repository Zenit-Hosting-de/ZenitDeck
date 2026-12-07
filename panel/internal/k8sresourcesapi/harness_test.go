package k8sresourcesapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	discoveryfake "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

var (
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	configmapsGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	namespacesGVR  = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	nodesGVR       = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	crdGVR         = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

var listKinds = map[schema.GroupVersionResource]string{
	podsGVR: "PodList", nodesGVR: "NodeList", namespacesGVR: "NamespaceList", eventsGVR: "EventList",
	deploymentsGVR: "DeploymentList", configmapsGVR: "ConfigMapList", informers.SecretsGVR: "SecretList",
	crdGVR: "CustomResourceDefinitionList",
}

func newDyn(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objs...)
}

func uobj(apiVersion, kind, ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind}}
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetUID(types.UID("uid-" + name))
	return u
}

var discoveryLists = []*metav1.APIResourceList{
	{GroupVersion: "v1", APIResources: []metav1.APIResource{
		{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: []string{"get", "list", "watch", "create", "delete", "patch"}},
		{Name: "pods/log", Kind: "Pod", Namespaced: true, Verbs: []string{"get"}},
		{Name: "pods/exec", Kind: "PodExecOptions", Namespaced: true, Verbs: []string{"create"}},
		{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"get", "list", "watch", "create", "delete", "patch"}},
		{Name: "secrets", Kind: "Secret", Namespaced: true, Verbs: []string{"get", "list", "watch", "create", "delete", "patch"}},
		{Name: "events", Kind: "Event", Namespaced: true, Verbs: []string{"get", "list", "watch"}},
		{Name: "namespaces", Kind: "Namespace", Verbs: []string{"get", "list", "watch", "create", "delete", "patch"}},
		{Name: "nodes", Kind: "Node", Verbs: []string{"get", "list", "watch", "delete", "patch"}},
	}},
	{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
		{Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: []string{"get", "list", "watch", "create", "delete", "patch"}},
		{Name: "deployments/scale", Kind: "Scale", Namespaced: true, Verbs: []string{"get", "patch"}},
	}},
	{GroupVersion: "apiextensions.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "customresourcedefinitions", Kind: "CustomResourceDefinition", Verbs: []string{"get", "list", "watch", "delete", "patch"}},
	}},
}

// bgClients implements informers.BackgroundClients.
type bgClients struct {
	dyn  *dynamicfake.FakeDynamicClient
	disc *discoveryfake.FakeDiscovery
}

func (b *bgClients) Dynamic(uuid.UUID) (dynamic.Interface, error)              { return b.dyn, nil }
func (b *bgClients) Discovery(uuid.UUID) (discovery.DiscoveryInterface, error) { return b.disc, nil }

// userClients implements informers.UserClients and records identities.
type userClients struct {
	mu       sync.Mutex
	dyn      *dynamicfake.FakeDynamicClient
	kube     *kubefake.Clientset
	restHost string
	users    []informers.User
}

func (u *userClients) record(x informers.User) {
	u.mu.Lock()
	u.users = append(u.users, x)
	u.mu.Unlock()
}

func (u *userClients) UserKube(_ uuid.UUID, x informers.User) (kubernetes.Interface, error) {
	u.record(x)
	return u.kube, nil
}

func (u *userClients) UserDynamic(_ uuid.UUID, x informers.User) (dynamic.Interface, error) {
	u.record(x)
	return u.dyn, nil
}

func (u *userClients) UserREST(_ uuid.UUID, x informers.User) (*rest.Config, error) {
	u.record(x)
	return &rest.Config{Host: u.restHost}, nil
}

func (u *userClients) identities() []informers.User {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]informers.User(nil), u.users...)
}

// fakeAccess implements AccessReviewer with a decision function.
type fakeAccess struct {
	mu    sync.Mutex
	deny  func(r informers.AccessRequest) bool
	calls []informers.AccessRequest
}

func (f *fakeAccess) CheckAll(_ context.Context, r informers.AccessRequest, verbs ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range verbs {
		r.Verb = v
		f.calls = append(f.calls, r)
		if f.deny != nil && f.deny(r) {
			return informers.ErrAccessDenied
		}
	}
	return nil
}

type fakeClusters map[uuid.UUID]ClusterInfo

func (f fakeClusters) Cluster(_ context.Context, id uuid.UUID) (ClusterInfo, error) {
	c, ok := f[id]
	if !ok {
		return ClusterInfo{}, ErrClusterNotFound
	}
	return c, nil
}

type fakeAgents map[uuid.UUID]bool

func (f fakeAgents) IsConnected(id uuid.UUID) bool { return f[id] }

type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
}

func (m *memAudit) Write(_ context.Context, e audit.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.entries = append(m.entries, e)
	return nil
}

func (m *memAudit) all() []audit.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]audit.Entry(nil), m.entries...)
}

func (m *memAudit) last(t *testing.T) audit.Entry {
	t.Helper()
	all := m.all()
	if len(all) == 0 {
		t.Fatal("no audit entry")
	}
	return all[len(all)-1]
}

// env is a Service with fakes.
type env struct {
	svc       *Service
	cluster   uuid.UUID
	roCluster uuid.UUID
	offline   uuid.UUID
	bgDyn     *dynamicfake.FakeDynamicClient
	user      *userClients
	access    *fakeAccess
	audit     *memAudit
	mgr       *informers.Manager
	tickets   *terminal.TicketStore
	targets   *ExecTargets
	now       time.Time
}

type envOpts struct {
	bgObjs   []runtime.Object
	userObjs []runtime.Object
	kubeObjs []runtime.Object
	restHost string
	cfg      func(*Config)
}

func newEnv(t *testing.T, o envOpts) *env {
	t.Helper()
	icfg := informers.DefaultConfig()
	icfg.SyncTimeout = k8sconfig.D(5 * time.Second)
	bg := &bgClients{dyn: newDyn(o.bgObjs...), disc: &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: discoveryLists}}}
	mgr, err := informers.NewManager(icfg, bg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	e := &env{
		cluster: uuid.New(), roCluster: uuid.New(), offline: uuid.New(), bgDyn: bg.dyn,
		user:   &userClients{dyn: newDyn(o.userObjs...), kube: kubefake.NewClientset(o.kubeObjs...), restHost: o.restHost},
		access: &fakeAccess{}, audit: &memAudit{}, mgr: mgr,
		tickets: terminal.NewTicketStore(30*time.Second, 16, 4), targets: NewExecTargets(time.Minute, 8),
		now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
	}
	cfg := DefaultConfig()
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	e.svc, err = New(Deps{
		Config: cfg, Clients: e.user, Watcher: mgr, Discovery: informers.NewDiscovery(icfg, bg), Access: e.access,
		Clusters: fakeClusters{e.cluster: {Name: "prod"}, e.roCluster: {Name: "ro", ReadOnly: true}, e.offline: {Name: "off"}},
		Agents:   fakeAgents{e.cluster: true, e.roCluster: true},
		Audit:    e.audit, FreshMFAWindow: 10 * time.Minute, ExecTickets: e.tickets, ExecTargets: e.targets,
		Now:          func() time.Time { return e.now },
		SessionToken: func(context.Context) string { return "session-token" },
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// Principals.
func readonlyP() auth.Principal {
	return auth.Principal{UserID: uuid.MustParse("00000000-0000-7000-8000-000000000001"), Username: "rita", Role: auth.RoleReadonly, MFA: true}
}

func operatorP(fresh bool, now time.Time) auth.Principal {
	p := auth.Principal{UserID: uuid.MustParse("00000000-0000-7000-8000-000000000002"), Username: "otto", Role: auth.RoleOperator, MFA: true, MFAAt: now.Add(-time.Hour)}
	if fresh {
		p.MFAAt = now.Add(-time.Minute)
	}
	return p
}

func adminP(now time.Time) auth.Principal {
	return auth.Principal{UserID: uuid.MustParse("00000000-0000-7000-8000-000000000003"), Username: "ada", Role: auth.RoleAdmin, MFA: true, MFAAt: now.Add(-time.Minute)}
}

func ctxAs(p auth.Principal) context.Context { return auth.WithPrincipal(context.Background(), p) }

func code(err error) connect.Code {
	if err == nil {
		return 0
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return connect.CodeUnknown
}

// principalHeader selects the principal of a request in connect server tests.
const principalHeader = "X-Test-Principal"

type principalInterceptor struct{ m map[string]auth.Principal }

func (i principalInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		return next(auth.WithPrincipal(ctx, i.m[req.Header().Get(principalHeader)]), req)
	}
}

func (i principalInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i principalInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(auth.WithPrincipal(ctx, i.m[conn.RequestHeader().Get(principalHeader)]), conn)
	}
}

// client serves the service over HTTP (streaming handlers need it).
func (e *env) client(t *testing.T) apiv1connect.K8SResourceServiceClient {
	t.Helper()
	ic := principalInterceptor{m: map[string]auth.Principal{"readonly": readonlyP(), "operator": operatorP(true, e.now), "admin": adminP(e.now)}}
	path, h := apiv1connect.NewK8SResourceServiceHandler(e.svc, connect.WithInterceptors(ic))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return apiv1connect.NewK8SResourceServiceClient(srv.Client(), srv.URL)
}

func as[T any](role string, msg *T) *connect.Request[T] {
	r := connect.NewRequest(msg)
	r.Header().Set(principalHeader, role)
	return r
}
