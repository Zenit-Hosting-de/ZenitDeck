package informers

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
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
)

var (
	podsGVR        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	nodesGVR       = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	namespacesGVR  = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	eventsGVR      = schema.GroupVersionResource{Version: "v1", Resource: "events"}
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	configmapsGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

var listKinds = map[schema.GroupVersionResource]string{
	podsGVR: "PodList", nodesGVR: "NodeList", namespacesGVR: "NamespaceList", eventsGVR: "EventList",
	deploymentsGVR: "DeploymentList", configmapsGVR: "ConfigMapList", SecretsGVR: "SecretList",
}

func newFakeDynamic(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objs...)
}

func obj(apiVersion, kind, ns, name string, lbls map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind}}
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetUID(types.UID("uid-" + ns + "-" + name))
	if lbls != nil {
		u.SetLabels(lbls)
	}
	return u
}

// fakeClients implements BackgroundClients and UserClients.
type fakeClients struct {
	mu      sync.Mutex
	dyn     *dynamicfake.FakeDynamicClient
	disc    *discoveryfake.FakeDiscovery
	kube    *kubefake.Clientset
	userDyn *dynamicfake.FakeDynamicClient
	users   []User
	dynErr  error
}

func (f *fakeClients) Dynamic(uuid.UUID) (dynamic.Interface, error) {
	if f.dynErr != nil {
		return nil, f.dynErr
	}
	return f.dyn, nil
}

func (f *fakeClients) Discovery(uuid.UUID) (discovery.DiscoveryInterface, error) { return f.disc, nil }

func (f *fakeClients) UserKube(_ uuid.UUID, u User) (kubernetes.Interface, error) {
	f.mu.Lock()
	f.users = append(f.users, u)
	f.mu.Unlock()
	return f.kube, nil
}

func (f *fakeClients) UserDynamic(_ uuid.UUID, u User) (dynamic.Interface, error) {
	f.mu.Lock()
	f.users = append(f.users, u)
	f.mu.Unlock()
	return f.userDyn, nil
}

func (f *fakeClients) UserREST(uuid.UUID, User) (*rest.Config, error) { return &rest.Config{}, nil }

// waitWatch waits until the informer of gvr has started watching the fake
// client (changes before that would be lost by the fake).
func waitWatch(t *testing.T, dyn *dynamicfake.FakeDynamicClient, gvr schema.GroupVersionResource) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, a := range dyn.Actions() {
			if a.GetVerb() == "watch" && a.GetResource() == gvr {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("informer for %s did not start watching", gvr)
}

func testConfig() Config {
	c := DefaultConfig()
	c.SyncTimeout = D(5 * time.Second)
	return c
}

// D shortens durations in tests.
func D(d time.Duration) Duration { return Duration{Duration: d} }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var _ = k8stesting.Fake{}
