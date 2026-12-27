package k8sresourcesapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func waitBgWatch(t *testing.T, e *env, resource string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, a := range e.bgDyn.Actions() {
			if a.GetVerb() == "watch" && a.GetResource().Resource == resource {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no watch on %s", resource)
}

func TestWatchResources(t *testing.T) {
	cms := []runtime.Object{uobj("v1", "ConfigMap", "team", "a"), uobj("v1", "ConfigMap", "team", "b"), uobj("v1", "ConfigMap", "other", "c")}
	tests := []struct {
		name        string
		role        string
		gvr         *apiv1.K8SGroupVersionResource
		ns          string
		deny        bool
		want        connect.Code
		wantInitial []string
	}{
		{"namespace", "readonly", &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, "team", false, 0, []string{"a", "b"}},
		{"all namespaces", "readonly", &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, "", false, 0, []string{"c", "a", "b"}},
		{"rbac denied", "readonly", &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, "team", true, connect.CodePermissionDenied, nil},
		{"secrets never watched", "admin", &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "secrets"}, "team", false, connect.CodeFailedPrecondition, nil},
		{"unknown resource", "readonly", &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "gizmos"}, "", false, connect.CodeNotFound, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{bgObjs: cms})
			e.access.deny = func(informers.AccessRequest) bool { return tc.deny }
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			st, err := e.client(t).WatchResources(ctx, as(tc.role, &apiv1.WatchK8SResourcesRequest{ClusterId: e.cluster.String(), Gvr: tc.gvr, Namespace: tc.ns}))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			var initial []string
			for st.Receive() {
				ev := st.Msg()
				if ev.Type == apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_SYNCED {
					break
				}
				if ev.Type != apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_ADDED || !strings.Contains(ev.Object, `"name":"`+ev.Name+`"`) {
					t.Fatalf("initial event %+v", ev)
				}
				initial = append(initial, ev.Name)
			}
			if tc.want != 0 {
				if code(st.Err()) != tc.want {
					t.Fatalf("code = %v (%v), want %v", code(st.Err()), st.Err(), tc.want)
				}
				return
			}
			if strings.Join(initial, ",") != strings.Join(tc.wantInitial, ",") {
				t.Fatalf("initial = %v, want %v", initial, tc.wantInitial)
			}
			// The review was impersonated as the caller for list and watch.
			e.access.mu.Lock()
			calls := append([]informers.AccessRequest(nil), e.access.calls...)
			e.access.mu.Unlock()
			if len(calls) != 2 || calls[0].Verb != "list" || calls[1].Verb != "watch" || calls[0].User.Name != "rita" || calls[0].Namespace != tc.ns {
				t.Fatalf("access calls = %+v", calls)
			}
			waitBgWatch(t, e, "configmaps")
			ri := e.bgDyn.Resource(configmapsGVR).Namespace("team")
			if _, err := ri.Create(ctx, uobj("v1", "ConfigMap", "team", "new"), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := ri.Delete(ctx, "a", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct {
				typ  apiv1.K8SWatchEventType
				name string
			}{{apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_ADDED, "new"}, {apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_DELETED, "a"}} {
				if !st.Receive() {
					t.Fatalf("stream ended: %v", st.Err())
				}
				if ev := st.Msg(); ev.Type != want.typ || ev.Name != want.name {
					t.Fatalf("event = %v %s, want %v %s", ev.Type, ev.Name, want.typ, want.name)
				}
			}
		})
	}
}

func TestWatchEndsWhenAccessRevoked(t *testing.T) {
	e := newEnv(t, envOpts{cfg: func(c *Config) { c.WatchAccessRecheck = D(5 * time.Second) }})
	// Speed the recheck up below the configurable minimum for the test.
	e.svc.cfg.WatchAccessRecheck = D(50 * time.Millisecond)
	revoked := make(chan struct{})
	var n int
	e.access.deny = func(informers.AccessRequest) bool {
		select {
		case <-revoked:
			n++
			return true
		default:
			return false
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := e.client(t).WatchResources(ctx, as("readonly", &apiv1.WatchK8SResourcesRequest{ClusterId: e.cluster.String(),
		Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}}))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if !st.Receive() || st.Msg().Type != apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_SYNCED {
		t.Fatalf("no SYNCED: %v", st.Err())
	}
	close(revoked)
	for st.Receive() {
	}
	if code(st.Err()) != connect.CodePermissionDenied {
		t.Fatalf("err = %v", st.Err())
	}
}

type fakeRevalidator struct {
	mu sync.Mutex
	fn func(auth.Principal) (auth.Principal, error)
}

func (f *fakeRevalidator) RevalidatePrincipal(_ context.Context, p auth.Principal) (auth.Principal, error) {
	f.mu.Lock()
	fn := f.fn
	f.mu.Unlock()
	if fn == nil {
		return p, nil
	}
	return fn(p)
}

func TestWatchEndsOnPrincipalChange(t *testing.T) {
	tests := []struct {
		name     string
		change   func(auth.Principal) (auth.Principal, error)
		wantCode connect.Code
		noLeak   string
	}{
		{"role downgrade", func(p auth.Principal) (auth.Principal, error) {
			p.Role = auth.RoleReadonly
			return p, nil
		}, connect.CodePermissionDenied, ""},
		{"disabled", func(auth.Principal) (auth.Principal, error) {
			return auth.Principal{}, auth.ErrUnauthenticated
		}, connect.CodeUnauthenticated, ""},
		{"transient error fails closed without leaking", func(auth.Principal) (auth.Principal, error) {
			return auth.Principal{}, errors.New("secret-db-dsn")
		}, connect.CodeUnauthenticated, "secret-db-dsn"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{cfg: func(c *Config) { c.WatchAccessRecheck = D(5 * time.Second) }})
			e.svc.cfg.WatchAccessRecheck = D(30 * time.Millisecond)
			rev := &fakeRevalidator{}
			e.svc.d.PrincipalRevalidator = rev

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			st, err := e.client(t).WatchResources(ctx, as("admin", &apiv1.WatchK8SResourcesRequest{
				ClusterId: e.cluster.String(),
				Gvr:       &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"},
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if !st.Receive() || st.Msg().Type != apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_SYNCED {
				t.Fatalf("no SYNCED: %v", st.Err())
			}
			rev.mu.Lock()
			rev.fn = tc.change
			rev.mu.Unlock()
			for st.Receive() {
			}
			if code(st.Err()) != tc.wantCode {
				t.Fatalf("code = %v (%v), want %v", code(st.Err()), st.Err(), tc.wantCode)
			}
			if tc.noLeak != "" && strings.Contains(st.Err().Error(), tc.noLeak) {
				t.Fatalf("error leaked internal details: %v", st.Err())
			}
		})
	}
}

type streamLogClients struct {
	base *userClients
	host string
}

func (s *streamLogClients) UserKube(_ uuid.UUID, u informers.User) (kubernetes.Interface, error) {
	s.base.record(u)
	return kubernetes.NewForConfig(&rest.Config{Host: s.host})
}

func (s *streamLogClients) UserDynamic(id uuid.UUID, u informers.User) (dynamic.Interface, error) {
	return s.base.UserDynamic(id, u)
}

func (s *streamLogClients) UserREST(id uuid.UUID, u informers.User) (*rest.Config, error) {
	return s.base.UserREST(id, u)
}

func TestGetPodLogsFollowRecheck(t *testing.T) {
	tests := []struct {
		name      string
		cluster   string
		role      string
		revoke    func(rev *fakeRevalidator, acc *fakeAccess, probeDeny *bool, mu *sync.Mutex)
		wantCode  connect.Code
		checkCall bool
	}{
		{
			name:    "full cluster RBAC revoked",
			cluster: "full",
			role:    "readonly",
			revoke: func(_ *fakeRevalidator, acc *fakeAccess, _ *bool, _ *sync.Mutex) {
				acc.mu.Lock()
				acc.deny = func(r informers.AccessRequest) bool {
					return r.Subresource == "log" && r.Verb == "get" && r.Namespace == "team" && r.Name == "web"
				}
				acc.mu.Unlock()
			},
			wantCode:  connect.CodePermissionDenied,
			checkCall: true,
		},
		{
			name:    "principal downgraded",
			cluster: "full",
			role:    "admin",
			revoke: func(rev *fakeRevalidator, _ *fakeAccess, _ *bool, _ *sync.Mutex) {
				rev.mu.Lock()
				rev.fn = func(p auth.Principal) (auth.Principal, error) {
					p.Role = auth.RoleReadonly
					return p, nil
				}
				rev.mu.Unlock()
			},
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:    "principal disabled",
			cluster: "full",
			role:    "readonly",
			revoke: func(rev *fakeRevalidator, _ *fakeAccess, _ *bool, _ *sync.Mutex) {
				rev.mu.Lock()
				rev.fn = func(auth.Principal) (auth.Principal, error) {
					return auth.Principal{}, auth.ErrUnauthenticated
				}
				rev.mu.Unlock()
			},
			wantCode: connect.CodeUnauthenticated,
		},
		{
			name:    "readonly cluster probes pods/log",
			cluster: "ro",
			role:    "readonly",
			revoke: func(_ *fakeRevalidator, _ *fakeAccess, probeDeny *bool, mu *sync.Mutex) {
				mu.Lock()
				*probeDeny = true
				mu.Unlock()
			},
			wantCode: connect.CodePermissionDenied,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var probeMu sync.Mutex
			probeDeny := false
			logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("follow") != "true" {
					probeMu.Lock()
					deny := probeDeny
					probeMu.Unlock()
					if deny {
						http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`, http.StatusForbidden)
						return
					}
					_, _ = w.Write([]byte("x"))
					return
				}
				fl, _ := w.(http.Flusher)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("line1\n"))
				if fl != nil {
					fl.Flush()
				}
				<-r.Context().Done()
			}))
			defer logSrv.Close()

			e := newEnv(t, envOpts{})
			e.svc.cfg.WatchAccessRecheck = D(30 * time.Millisecond)
			e.svc.d.Clients = &streamLogClients{base: e.user, host: logSrv.URL}
			rev := &fakeRevalidator{}
			e.svc.d.PrincipalRevalidator = rev
			cid := e.cluster
			if tc.cluster == "ro" {
				cid = e.roCluster
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			st, err := e.client(t).GetPodLogs(ctx, as(tc.role, &apiv1.GetK8SPodLogsRequest{
				ClusterId: cid.String(), Namespace: "team", Pod: "web", Follow: true,
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if !st.Receive() || st.Msg().Data != "line1\n" {
				t.Fatalf("first chunk = %q err = %v", st.Msg().GetData(), st.Err())
			}
			tc.revoke(rev, e.access, &probeDeny, &probeMu)
			for st.Receive() {
			}
			if code(st.Err()) != tc.wantCode {
				t.Fatalf("code = %v (%v), want %v", code(st.Err()), st.Err(), tc.wantCode)
			}
			if tc.cluster == "ro" {
				e.access.mu.Lock()
				calls := len(e.access.calls)
				e.access.mu.Unlock()
				if calls != 0 {
					t.Fatalf("readonly cluster used SSAR AccessChecker (%d calls) instead of GetLogs probe", calls)
				}
			}
			if tc.checkCall {
				e.access.mu.Lock()
				calls := append([]informers.AccessRequest(nil), e.access.calls...)
				e.access.mu.Unlock()
				if len(calls) == 0 || calls[0].Subresource != "log" || calls[0].Verb != "get" {
					t.Fatalf("unexpected access calls: %+v", calls)
				}
			}
		})
	}
}

func TestListEvents(t *testing.T) {
	mk := func(name, kind, obj, ns, uid, last string, count int64) runtime.Object {
		ev := uobj("v1", "Event", ns, name)
		ev.Object["involvedObject"] = map[string]any{"kind": kind, "name": obj, "namespace": ns, "uid": uid}
		ev.Object["reason"] = "BackOff"
		ev.Object["type"] = "Warning"
		ev.Object["message"] = "msg " + name
		ev.Object["count"] = count
		ev.Object["lastTimestamp"] = last
		ev.Object["source"] = map[string]any{"component": "kubelet", "host": "n1"}
		return ev
	}
	e := newEnv(t, envOpts{bgObjs: []runtime.Object{
		mk("e1", "Pod", "web", "team", "u1", "2026-12-07T10:00:00Z", 3),
		mk("e2", "Pod", "web", "team", "u2", "2026-12-07T11:00:00Z", 1),
		mk("e3", "Pod", "db", "team", "u3", "2026-12-07T11:00:00Z", 1),
		mk("e4", "Deployment", "web", "team", "u4", "2026-12-07T11:00:00Z", 1),
		mk("e5", "Pod", "web", "other", "u5", "2026-12-07T11:00:00Z", 1),
	}})
	tests := []struct {
		name string
		req  *apiv1.ListK8SEventsRequest
		deny bool
		want connect.Code
		msgs string
	}{
		{"pod web newest first", &apiv1.ListK8SEventsRequest{Namespace: "team", Kind: "Pod", Name: "web"}, false, 0, "msg e2,msg e1"},
		{"uid", &apiv1.ListK8SEventsRequest{Namespace: "team", Kind: "Pod", Name: "web", Uid: "u1"}, false, 0, "msg e1"},
		{"deployment", &apiv1.ListK8SEventsRequest{Namespace: "team", Kind: "Deployment", Name: "web"}, false, 0, "msg e4"},
		{"denied", &apiv1.ListK8SEventsRequest{Namespace: "team", Kind: "Pod", Name: "web"}, true, connect.CodePermissionDenied, ""},
		{"bad kind", &apiv1.ListK8SEventsRequest{Namespace: "team", Kind: "pod/x", Name: "web"}, false, connect.CodeInvalidArgument, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e.access.deny = func(informers.AccessRequest) bool { return tc.deny }
			tc.req.ClusterId = e.cluster.String()
			resp, err := e.svc.ListEvents(ctxAs(readonlyP()), connect.NewRequest(tc.req))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			if err != nil {
				return
			}
			var msgs []string
			for _, ev := range resp.Msg.Events {
				msgs = append(msgs, ev.Message)
			}
			if strings.Join(msgs, ",") != tc.msgs {
				t.Fatalf("events = %v, want %s", msgs, tc.msgs)
			}
			if ev := resp.Msg.Events[0]; ev.Source != "kubelet (n1)" || ev.Reason != "BackOff" || ev.LastSeen == nil {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
}

func TestGetPodLogs(t *testing.T) {
	e := newEnv(t, envOpts{})
	tests := []struct {
		name string
		role string
		req  *apiv1.GetK8SPodLogsRequest
		want connect.Code
	}{
		{"readonly follow", "readonly", &apiv1.GetK8SPodLogsRequest{Namespace: "team", Pod: "web", Container: "app", Follow: true, TailLines: 50}, 0},
		{"bad container", "readonly", &apiv1.GetK8SPodLogsRequest{Namespace: "team", Pod: "web", Container: "App_1"}, connect.CodeInvalidArgument},
		{"bad pod", "readonly", &apiv1.GetK8SPodLogsRequest{Namespace: "team", Pod: "a/b"}, connect.CodeInvalidArgument},
		{"namespace required", "readonly", &apiv1.GetK8SPodLogsRequest{Pod: "web"}, connect.CodeInvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.ClusterId = e.cluster.String()
			st, err := e.client(t).GetPodLogs(context.Background(), as(tc.role, tc.req))
			if err != nil {
				t.Fatal(err)
			}
			var got strings.Builder
			for st.Receive() {
				got.WriteString(st.Msg().Data)
			}
			if code(st.Err()) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(st.Err()), st.Err(), tc.want)
			}
			if tc.want == 0 && got.String() != "fake logs" {
				t.Fatalf("logs = %q", got.String())
			}
		})
	}
}

func TestCopyLogs(t *testing.T) {
	euro := "€" // 3 bytes
	tests := []struct {
		name      string
		in        string
		chunk     int
		maxBytes  int64
		want      string
		truncated bool
	}{
		{"plain", "hello\nworld\n", 4, 1 << 20, "hello\nworld\n", false},
		{"rune split across reads", strings.Repeat(euro, 5), 4, 1 << 20, strings.Repeat(euro, 5), false},
		{"invalid utf8 replaced", "a\xffb", 1024, 1 << 20, "a�b", false},
		{"truncated", strings.Repeat("x", 100), 10, 30, strings.Repeat("x", 30), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{cfg: Config{LogChunkBytes: tc.chunk, MaxLogBytes: tc.maxBytes}}
			var got strings.Builder
			var trunc bool
			err := s.copyLogs(context.Background(), bytes.NewReader([]byte(tc.in)), func(c *apiv1.K8SPodLogChunk) error {
				got.WriteString(c.Data)
				trunc = trunc || c.Truncated
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != tc.want || trunc != tc.truncated {
				t.Fatalf("got %q (truncated %v), want %q (%v)", got.String(), trunc, tc.want, tc.truncated)
			}
		})
	}
}

// D shortens durations in tests.
func D(d time.Duration) Duration { return Duration{Duration: d} }
