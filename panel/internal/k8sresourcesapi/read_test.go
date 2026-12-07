package k8sresourcesapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func forbidden(msg string) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New(msg))
}

func secretObj(ns, name string, data map[string]string) *unstructured.Unstructured {
	s := uobj("v1", "Secret", ns, name)
	d := map[string]any{}
	for k, v := range data {
		d[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	s.Object["data"] = d
	s.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": `{"data":` + mustJSON(d) + `}`})
	return s
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// fakeAPIServer answers list requests with a Table (or a plain list / a
// Status) and records the requests.
type fakeAPIServer struct {
	mu   sync.Mutex
	reqs []*http.Request
	h    func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	f.h(w, r)
}

func tableJSON(objs ...*unstructured.Unstructured) string {
	t := map[string]any{
		"kind": "Table", "apiVersion": "meta.k8s.io/v1",
		"metadata": map[string]any{"resourceVersion": "42", "continue": "next-page", "remainingItemCount": 7},
		"columnDefinitions": []map[string]any{
			{"name": "Name", "type": "string", "format": "name", "description": "name", "priority": 0},
			{"name": "Restarts", "type": "integer", "priority": 0},
			{"name": "IP", "type": "string", "priority": 1},
		},
	}
	var rows []map[string]any
	for i, o := range objs {
		rows = append(rows, map[string]any{"cells": []any{o.GetName(), i, nil}, "object": o.Object})
	}
	t["rows"] = rows
	return mustJSON(t)
}

func TestListResourcesTable(t *testing.T) {
	pod := uobj("v1", "Pod", "team", "web-1")
	pod.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubelet"}})
	sec := secretObj("team", "db", map[string]string{"password": "hunter2"})
	tests := []struct {
		name       string
		role       string
		req        *apiv1.ListK8SResourcesRequest
		respond    func(w http.ResponseWriter)
		want       connect.Code
		wantPath   string
		wantLimit  string
		check      func(t *testing.T, r *apiv1.ListK8SResourcesResponse)
		noAPICalls bool
	}{
		{
			name: "pods table", role: "readonly",
			req:      &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "pods"}, Namespace: "team", LabelSelector: "app=web", Limit: 5000},
			respond:  func(w http.ResponseWriter) { _, _ = w.Write([]byte(tableJSON(pod))) },
			wantPath: "/api/v1/namespaces/team/pods", wantLimit: "1000",
			check: func(t *testing.T, r *apiv1.ListK8SResourcesResponse) {
				if len(r.Columns) != 3 || r.Columns[2].Priority != 1 || r.ContinueToken != "next-page" || r.RemainingItemCount != 7 || r.ResourceVersion != "42" {
					t.Fatalf("meta = %+v", r)
				}
				it := r.Items[0]
				if it.Name != "web-1" || it.Namespace != "team" || strings.Join(it.Cells, "|") != "web-1|0|" || strings.Contains(it.Object, "managedFields") {
					t.Fatalf("item = %+v", it)
				}
			},
		},
		{
			name: "all namespaces, default limit", role: "readonly",
			req:      &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}},
			respond:  func(w http.ResponseWriter) { _, _ = w.Write([]byte(tableJSON())) },
			wantPath: "/apis/apps/v1/deployments", wantLimit: "200",
		},
		{
			name: "plain list fallback", role: "readonly",
			req: &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team"},
			respond: func(w http.ResponseWriter) {
				_, _ = w.Write([]byte(`{"kind":"ConfigMapList","apiVersion":"v1","metadata":{"continue":"c2"},"items":[{"metadata":{"name":"a","namespace":"team"}}]}`))
			},
			wantPath: "/api/v1/namespaces/team/configmaps", wantLimit: "200",
			check: func(t *testing.T, r *apiv1.ListK8SResourcesResponse) {
				if len(r.Items) != 1 || r.Items[0].Name != "a" || r.ContinueToken != "c2" || len(r.Columns) != 2 {
					t.Fatalf("resp = %+v", r)
				}
			},
		},
		{
			name: "secrets masked for operators", role: "operator",
			req:      &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "secrets"}, Namespace: "team"},
			respond:  func(w http.ResponseWriter) { _, _ = w.Write([]byte(tableJSON(sec))) },
			wantPath: "/api/v1/namespaces/team/secrets", wantLimit: "200",
			check: func(t *testing.T, r *apiv1.ListK8SResourcesResponse) {
				b := mustJSON(r.Items)
				if !r.Masked || strings.Contains(b, base64.StdEncoding.EncodeToString([]byte("hunter2"))) || !strings.Contains(b, "password") {
					t.Fatalf("not masked: %s", b)
				}
			},
		},
		{
			name: "secrets refused for readonly", role: "readonly",
			req:  &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "secrets"}, Namespace: "team"},
			want: connect.CodePermissionDenied, noAPICalls: true,
		},
		{
			name: "rbac refusal", role: "readonly",
			req: &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "pods"}},
			respond: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"pods is forbidden: User \"zenitdeck:user:rita\" cannot list resource"}`))
			},
			want: connect.CodePermissionDenied, wantPath: "/api/v1/pods", wantLimit: "200",
		},
		{
			name: "bad selector", role: "readonly",
			req:  &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "pods"}, LabelSelector: "!!"},
			want: connect.CodeInvalidArgument, noAPICalls: true,
		},
		{
			name: "cluster-scoped with namespace", role: "readonly",
			req:  &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "nodes"}, Namespace: "team"},
			want: connect.CodeInvalidArgument, noAPICalls: true,
		},
		{
			name: "bad continue token", role: "readonly",
			req:  &apiv1.ListK8SResourcesRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "pods"}, ContinueToken: "a b"},
			want: connect.CodeInvalidArgument, noAPICalls: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeAPIServer{h: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.respond != nil {
					tc.respond(w)
				}
			}}
			srv := httptest.NewServer(api)
			defer srv.Close()
			e := newEnv(t, envOpts{restHost: srv.URL})
			tc.req.ClusterId = e.cluster.String()
			resp, err := e.client(t).ListResources(context.Background(), as(tc.role, tc.req))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			if tc.noAPICalls {
				if len(api.reqs) != 0 {
					t.Fatalf("API server called: %v", api.reqs[0].URL)
				}
				return
			}
			if len(api.reqs) != 1 {
				t.Fatalf("API requests = %d", len(api.reqs))
			}
			r := api.reqs[0]
			q := r.URL.Query()
			if r.URL.Path != tc.wantPath || q.Get("limit") != tc.wantLimit || q.Get("includeObject") != "Object" ||
				!strings.HasPrefix(r.Header.Get("Accept"), "application/json;as=Table;v=v1;g=meta.k8s.io") ||
				q.Get("labelSelector") != tc.req.LabelSelector {
				t.Fatalf("request = %s %v %v", r.URL.Path, q, r.Header)
			}
			if ids := e.user.identities(); len(ids) == 0 || ids[0].Name != map[string]string{"readonly": "rita", "operator": "otto"}[tc.role] {
				t.Fatalf("identity = %+v", ids)
			}
			if tc.check != nil && err == nil {
				tc.check(t, resp.Msg)
			}
		})
	}
}

func TestGetResource(t *testing.T) {
	cm := uobj("v1", "ConfigMap", "team", "cfg")
	cm.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl"}})
	cm.Object["data"] = map[string]any{"visible": "yes"}
	sec := secretObj("team", "db", map[string]string{"password": "hunter2", "user": "admin"})
	tests := []struct {
		name     string
		role     string
		req      *apiv1.GetK8SResourceRequest
		want     connect.Code
		contains []string
		absent   []string
		keys     string
	}{
		{"configmap", "readonly", &apiv1.GetK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team", Name: "cfg"},
			0, []string{"visible: \"yes\"", `"visible": "yes"`}, []string{"managedFields"}, ""},
		{"configmap managed fields", "readonly", &apiv1.GetK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team", Name: "cfg", IncludeManagedFields: true},
			0, []string{"managedFields"}, nil, ""},
		{"secret masked", "operator", &apiv1.GetK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "secrets"}, Namespace: "team", Name: "db"},
			0, []string{"********"}, []string{base64.StdEncoding.EncodeToString([]byte("hunter2")), "hunter2"}, "password,user"},
		{"secret readonly", "readonly", &apiv1.GetK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "secrets"}, Namespace: "team", Name: "db"},
			connect.CodePermissionDenied, nil, nil, ""},
		{"not found", "readonly", &apiv1.GetK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team", Name: "nope"},
			connect.CodeNotFound, nil, nil, ""},
		{"namespace required", "readonly", &apiv1.GetK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, Name: "cfg"},
			connect.CodeInvalidArgument, nil, nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{userObjs: []runtime.Object{cm.DeepCopy(), sec.DeepCopy()}})
			tc.req.ClusterId = e.cluster.String()
			p := readonlyP()
			if tc.role == "operator" {
				p = operatorP(false, e.now)
			}
			resp, err := e.svc.GetResource(ctxAs(p), connect.NewRequest(tc.req))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			if err != nil {
				return
			}
			all := resp.Msg.Json + resp.Msg.Yaml
			for _, s := range tc.contains {
				if !strings.Contains(all, s) {
					t.Errorf("missing %q in %s", s, all)
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(all, s) {
					t.Errorf("unexpected %q in %s", s, all)
				}
			}
			if strings.Join(resp.Msg.SecretKeys, ",") != tc.keys || resp.Msg.Masked != (tc.keys != "") {
				t.Errorf("keys = %v masked = %v", resp.Msg.SecretKeys, resp.Msg.Masked)
			}
		})
	}
}

func TestRevealSecret(t *testing.T) {
	sec := secretObj("team", "db", map[string]string{"password": "hunter2"})
	sec.Object["data"].(map[string]any)["bin"] = base64.StdEncoding.EncodeToString([]byte{0xff, 0x00})
	tests := []struct {
		name       string
		principal  func(now time.Time) auth.Principal
		key        string
		auditErr   error
		want       connect.Code
		wantValue  string
		wantResult string
	}{
		{"operator fresh", func(n time.Time) auth.Principal { return (operatorP(true, n)) }, "password", nil, 0, "hunter2", audit.ResultOK},
		{"binary value", func(n time.Time) auth.Principal { return (adminP(n)) }, "bin", nil, 0, "", audit.ResultOK},
		{"operator stale MFA", func(n time.Time) auth.Principal { return (operatorP(false, n)) }, "password", nil, connect.CodePermissionDenied, "", audit.ResultDenied},
		{"readonly", func(time.Time) auth.Principal { return (readonlyP()) }, "password", nil, connect.CodePermissionDenied, "", audit.ResultDenied},
		{"missing key", func(n time.Time) auth.Principal { return (operatorP(true, n)) }, "nope", nil, connect.CodeNotFound, "", audit.ResultDenied},
		{"invalid key", func(n time.Time) auth.Principal { return (operatorP(true, n)) }, "../x", nil, connect.CodeInvalidArgument, "", audit.ResultDenied},
		{"audit failure hides value", func(n time.Time) auth.Principal { return (operatorP(true, n)) }, "password", errors.New("db down"), connect.CodeInternal, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{userObjs: []runtime.Object{sec.DeepCopy()}})
			e.audit.err = tc.auditErr
			resp, err := e.svc.RevealSecret(ctxAs(tc.principal(e.now)), connect.NewRequest(&apiv1.RevealK8SSecretRequest{
				ClusterId: e.cluster.String(), Namespace: "team", Name: "db", Key: tc.key}))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			if err == nil {
				if tc.key == "bin" {
					if resp.Msg.IsUtf8 || resp.Msg.ValueBase64 != "/wA=" {
						t.Fatalf("binary = %+v", resp.Msg)
					}
				} else if resp.Msg.Value != tc.wantValue || !resp.Msg.IsUtf8 {
					t.Fatalf("value = %+v", resp.Msg)
				}
			}
			if tc.wantResult == "" {
				return
			}
			en := e.audit.last(t)
			if en.Action != ActionReveal || en.Result != tc.wantResult || en.Details["key"] != tc.key || en.Details["name"] != "db" {
				t.Fatalf("audit = %+v", en)
			}
			if strings.Contains(mustJSON(en), "hunter2") {
				t.Fatal("value in audit")
			}
		})
	}
}

func TestListAPIResources(t *testing.T) {
	e := newEnv(t, envOpts{})
	resp, err := e.svc.ListAPIResources(ctxAs(readonlyP()), connect.NewRequest(&apiv1.ListK8SAPIResourcesRequest{ClusterId: e.cluster.String()}))
	if err != nil {
		t.Fatal(err)
	}
	var pods *apiv1.K8SAPIResource
	for _, r := range resp.Msg.Resources {
		if r.Group == "" && r.Resource == "pods" {
			pods = r
		}
	}
	if pods == nil || strings.Join(pods.Subresources, ",") != "exec,log" || !pods.Namespaced || pods.Kind != "Pod" {
		t.Fatalf("pods = %+v", pods)
	}
	if _, err := e.svc.ListAPIResources(ctxAs(readonlyP()), connect.NewRequest(&apiv1.ListK8SAPIResourcesRequest{ClusterId: e.offline.String()})); code(err) != connect.CodeUnavailable {
		t.Fatalf("offline: %v", err)
	}
}
