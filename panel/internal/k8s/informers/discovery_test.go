package informers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"
)

func fakeDiscovery(lists ...*metav1.APIResourceList) *discoveryfake.FakeDiscovery {
	return &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: lists}}
}

var coreList = &metav1.APIResourceList{GroupVersion: "v1", APIResources: []metav1.APIResource{
	{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: []string{"get", "list", "watch", "create", "delete"}, ShortNames: []string{"po"}},
	{Name: "pods/log", Kind: "Pod", Namespaced: true, Verbs: []string{"get"}},
	{Name: "pods/exec", Kind: "PodExecOptions", Namespaced: true, Verbs: []string{"create"}},
	{Name: "namespaces", Kind: "Namespace", Verbs: []string{"get", "list", "watch", "delete"}},
}}

var appsList = &metav1.APIResourceList{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
	{Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: []string{"get", "list", "patch"}},
	{Name: "deployments/scale", Kind: "Scale", Namespaced: true, Verbs: []string{"get", "patch"}},
}}

var crdList = &metav1.APIResourceList{GroupVersion: "example.com/v1alpha1", APIResources: []metav1.APIResource{
	{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: []string{"get", "list", "watch"}, Categories: []string{"all"}},
}}

func TestDiscoveryResult(t *testing.T) {
	fd := fakeDiscovery(coreList, appsList, crdList)
	d := NewDiscovery(testConfig(), &fakeClients{disc: fd})
	r, err := d.Get(context.Background(), uuid.New(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Resources) != 4 {
		t.Fatalf("resources = %d, want 4 (subresources folded)", len(r.Resources))
	}
	tests := []struct {
		gvr        schema.GroupVersionResource
		kind       string
		namespaced bool
		subs       string
	}{
		{podsGVR, "Pod", true, "exec,log"},
		{namespacesGVR, "Namespace", false, ""},
		{deploymentsGVR, "Deployment", true, "scale"},
		{schema.GroupVersionResource{Group: "example.com", Version: "v1alpha1", Resource: "widgets"}, "Widget", true, ""},
	}
	for _, tc := range tests {
		res, ok := r.Resource(tc.gvr)
		if !ok {
			t.Fatalf("%s missing", tc.gvr)
		}
		if res.Kind != tc.kind || res.Namespaced != tc.namespaced || strings.Join(res.Subresources, ",") != tc.subs || !res.Preferred {
			t.Fatalf("%s = %+v", tc.gvr, res)
		}
		if k, ok := r.ForKind(tc.gvr.GroupVersion().WithKind(tc.kind)); !ok || k.GVR != tc.gvr {
			t.Fatalf("ForKind(%s) = %v %v", tc.kind, k.GVR, ok)
		}
	}
}

func TestDiscoveryCacheAndResolve(t *testing.T) {
	fd := fakeDiscovery(coreList)
	var fetches int
	fd.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
		fetches++
		return false, nil, nil
	})
	cfg := testConfig()
	cfg.DiscoveryTTL = D(time.Minute)
	cfg.DiscoveryMinRefresh = D(10 * time.Second)
	d := NewDiscovery(cfg, &fakeClients{disc: fd})
	clk := &clock{t: time.Now()}
	d.now = clk.now
	cluster := uuid.New()
	ctx := context.Background()
	widgets := schema.GroupVersionResource{Group: "example.com", Version: "v1alpha1", Resource: "widgets"}

	steps := []struct {
		name        string
		do          func() error
		wantFetches int
		wantErr     error
	}{
		{"first", func() error { _, err := d.Get(ctx, cluster, false); return err }, 1, nil},
		{"cached", func() error { _, err := d.Get(ctx, cluster, false); return err }, 1, nil},
		{"refresh rate limited", func() error { _, err := d.Get(ctx, cluster, true); return err }, 1, nil},
		{"resolve known", func() error { _, err := d.Resolve(ctx, cluster, podsGVR); return err }, 1, nil},
		{"unknown within min refresh", func() error { _, err := d.Resolve(ctx, cluster, widgets); return err }, 1, ErrUnknownResource},
		{"CRD installed, refresh allowed", func() error {
			fd.Resources = append(fd.Resources, crdList)
			clk.add(11 * time.Second)
			_, err := d.Resolve(ctx, cluster, widgets)
			return err
		}, 2, nil},
		{"kind", func() error {
			r, err := d.ResolveKind(ctx, cluster, schema.GroupVersionKind{Group: "example.com", Version: "v1alpha1", Kind: "Widget"})
			if err == nil && r.GVR != widgets {
				err = fmt.Errorf("gvr = %v", r.GVR)
			}
			return err
		}, 2, nil},
		{"unknown kind", func() error {
			_, err := d.ResolveKind(ctx, cluster, schema.GroupVersionKind{Version: "v1", Kind: "Nope"})
			return err
		}, 2, ErrUnknownKind},
		{"ttl expired", func() error { clk.add(2 * time.Minute); _, err := d.Get(ctx, cluster, false); return err }, 3, nil},
		{"invalidate", func() error { d.Invalidate(cluster); _, err := d.Get(ctx, cluster, false); return err }, 4, nil},
	}
	for _, st := range steps {
		err := st.do()
		if st.wantErr == nil && err != nil || st.wantErr != nil && !errors.Is(err, st.wantErr) {
			t.Fatalf("%s: err = %v, want %v", st.name, err, st.wantErr)
		}
		if fetches != st.wantFetches {
			t.Fatalf("%s: fetches = %d, want %d", st.name, fetches, st.wantFetches)
		}
	}
}

func TestDiscoveryErrors(t *testing.T) {
	fd := fakeDiscovery(coreList)
	fd.PrependReactor("get", "group", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("tunnel down")
	})
	d := NewDiscovery(testConfig(), &fakeClients{disc: fd})
	if _, err := d.Get(context.Background(), uuid.New(), false); err == nil {
		t.Fatal("error swallowed")
	}
	d.mu.Lock()
	entries := len(d.entries)
	d.mu.Unlock()
	if entries != 0 {
		t.Fatalf("failed fetch leaked %d discovery entries", entries)
	}
}

func TestDiscoveryInvalidateDuringFetch(t *testing.T) {
	fd := fakeDiscovery(coreList)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fd.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return false, nil, nil
	})
	d := NewDiscovery(testConfig(), &fakeClients{disc: fd})
	c := uuid.New()
	done := make(chan error, 1)
	go func() {
		_, err := d.Get(context.Background(), c, false)
		done <- err
	}()
	<-entered
	d.Invalidate(c)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	_, cached := d.entries[c]
	d.mu.Unlock()
	if cached {
		t.Fatal("invalidated cluster discovery entry was resurrected")
	}
}
