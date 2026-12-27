package informers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// ssarFake answers SelfSubjectAccessReviews with allow(attrs).
func ssarFake(calls *atomic.Int32, allow func(*authorizationv1.ResourceAttributes) (bool, error)) *kubefake.Clientset {
	cs := kubefake.NewClientset()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		calls.Add(1)
		r := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		ok, err := allow(r.Spec.ResourceAttributes)
		if err != nil {
			return true, nil, err
		}
		r = r.DeepCopy()
		r.Status.Allowed = ok
		if !ok {
			r.Status.Reason = "no RBAC policy matched"
		}
		return true, r, nil
	})
	return cs
}

func readonlyRefusal() error {
	return apierrors.NewForbidden(schema.GroupResource{Group: "authorization.k8s.io", Resource: "selfsubjectaccessreviews"}, "",
		errors.New("the ZenitDeck cluster agent runs in readonly mode"))
}

func TestAccessChecker(t *testing.T) {
	cluster := uuid.New()
	alice := User{Name: "alice", Roles: []string{"readonly"}}
	// alice may list/watch pods in namespace "team" only.
	rbac := func(a *authorizationv1.ResourceAttributes) (bool, error) {
		return a.Resource == "pods" && a.Namespace == "team" && (a.Verb == "list" || a.Verb == "watch"), nil
	}
	tests := []struct {
		name      string
		allow     func(*authorizationv1.ResourceAttributes) (bool, error)
		probeDeny bool
		req       AccessRequest
		verbs     []string
		wantErr   error // nil: allowed; ErrAccessDenied; other: any error
		wantOther bool
	}{
		{"allowed namespace", rbac, false, AccessRequest{GVR: podsGVR, Namespace: "team"}, []string{"list", "watch"}, nil, false},
		{"denied all namespaces", rbac, false, AccessRequest{GVR: podsGVR}, []string{"list", "watch"}, ErrAccessDenied, false},
		{"denied other resource", rbac, false, AccessRequest{GVR: deploymentsGVR, Namespace: "team"}, []string{"list"}, ErrAccessDenied, false},
		{"denied verb", rbac, false, AccessRequest{GVR: podsGVR, Namespace: "team"}, []string{"list", "delete"}, ErrAccessDenied, false},
		{"review error fails closed", func(*authorizationv1.ResourceAttributes) (bool, error) {
			return false, apierrors.NewServiceUnavailable("down")
		}, false, AccessRequest{GVR: podsGVR, Namespace: "team"}, []string{"list"}, nil, true},
		{"readonly agent: probe allowed", func(*authorizationv1.ResourceAttributes) (bool, error) { return false, readonlyRefusal() },
			false, AccessRequest{GVR: podsGVR, Namespace: "team"}, []string{"list", "watch"}, nil, false},
		{"readonly agent: probe forbidden", func(*authorizationv1.ResourceAttributes) (bool, error) { return false, readonlyRefusal() },
			true, AccessRequest{GVR: podsGVR, Namespace: "team"}, []string{"list"}, ErrAccessDenied, false},
		{"readonly agent: no probe for writes", func(*authorizationv1.ResourceAttributes) (bool, error) { return false, readonlyRefusal() },
			false, AccessRequest{GVR: podsGVR, Namespace: "team"}, []string{"delete"}, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			userDyn := newFakeDynamic()
			if tc.probeDeny {
				userDyn.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("rbac"))
				})
			}
			fc := &fakeClients{kube: ssarFake(&calls, tc.allow), userDyn: userDyn}
			a := NewAccessChecker(testConfig(), fc)
			r := tc.req
			r.ClusterID, r.User = cluster, alice
			err := a.CheckAll(context.Background(), r, tc.verbs...)
			switch {
			case tc.wantOther:
				if err == nil || errors.Is(err, ErrAccessDenied) {
					t.Fatalf("err = %v, want a non-RBAC error", err)
				}
			case tc.wantErr == nil && err != nil:
				t.Fatalf("err = %v, want allowed", err)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			for _, u := range fc.users {
				if u.Name != "alice" {
					t.Fatalf("review not impersonated as alice: %v", u)
				}
			}
		})
	}
}

func TestAccessCacheTTL(t *testing.T) {
	var calls atomic.Int32
	fc := &fakeClients{kube: ssarFake(&calls, func(*authorizationv1.ResourceAttributes) (bool, error) { return true, nil })}
	cfg := testConfig()
	cfg.AccessCacheTTL = D(30 * time.Second)
	cfg.AccessCacheMaxEntries = 2
	a := NewAccessChecker(cfg, fc)
	clk := &clock{t: time.Now()}
	a.now = clk.now
	cluster := uuid.New()
	req := AccessRequest{ClusterID: cluster, User: User{Name: "bob", Roles: []string{"operator"}}, Verb: "list", GVR: podsGVR, Namespace: "a"}
	ctx := context.Background()

	steps := []struct {
		name      string
		do        func()
		req       AccessRequest
		wantCalls int32
	}{
		{"first", func() {}, req, 1},
		{"cached", func() { clk.add(10 * time.Second) }, req, 1},
		{"other namespace", func() {}, func() AccessRequest { r := req; r.Namespace = "b"; return r }(), 2},
		{"other roles", func() {}, func() AccessRequest { r := req; r.User.Roles = []string{"admin"}; return r }(), 3},
		{"expired", func() { clk.add(31 * time.Second) }, req, 4},
		{"forgotten", func() { a.Forget("bob") }, req, 5},
	}
	for _, st := range steps {
		st.do()
		if err := a.Check(ctx, st.req); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if got := calls.Load(); got != st.wantCalls {
			t.Fatalf("%s: reviews = %d, want %d", st.name, got, st.wantCalls)
		}
		if len(a.entries) > cfg.AccessCacheMaxEntries {
			t.Fatalf("%s: cache size %d exceeds max", st.name, len(a.entries))
		}
	}
}

func TestAccessForgetClusterAndInFlightRace(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	cs := kubefake.NewClientset()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		r := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		r.Status.Allowed = true
		return true, r, nil
	})
	a := NewAccessChecker(testConfig(), &fakeClients{kube: cs})
	c1, c2 := uuid.New(), uuid.New()
	req := AccessRequest{ClusterID: c1, User: User{Name: "alice", Roles: []string{"readonly"}}, Verb: "list", GVR: podsGVR}

	done := make(chan error, 1)
	go func() {
		done <- a.Check(context.Background(), req)
	}()
	<-entered
	a.ForgetCluster(c1)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	n := len(a.entries)
	a.mu.Unlock()
	if n != 0 {
		t.Fatalf("in-flight review poisoned cache after ForgetCluster: %d entries", n)
	}

	// ForgetCluster only removes the targeted cluster.
	a.mu.Lock()
	a.entries[AccessRequest{ClusterID: c1, User: req.User, Verb: "list", GVR: podsGVR}.key()] = accessEntry{allowed: true, expires: time.Now().Add(time.Minute)}
	a.entries[AccessRequest{ClusterID: c2, User: req.User, Verb: "list", GVR: podsGVR}.key()] = accessEntry{allowed: true, expires: time.Now().Add(time.Minute)}
	a.mu.Unlock()
	a.ForgetCluster(c1)
	a.mu.Lock()
	remaining := len(a.entries)
	a.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("remaining entries after ForgetCluster(c1) = %d, want 1", remaining)
	}
}
