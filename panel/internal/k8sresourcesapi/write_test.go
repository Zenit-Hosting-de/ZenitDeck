package k8sresourcesapi

import (
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func patchActions(e *env) []k8stesting.PatchActionImpl {
	var out []k8stesting.PatchActionImpl
	for _, a := range e.user.dyn.Actions() {
		if p, ok := a.(k8stesting.PatchActionImpl); ok {
			out = append(out, p)
		}
	}
	return out
}

func deleteActions(e *env) []k8stesting.DeleteActionImpl {
	var out []k8stesting.DeleteActionImpl
	for _, a := range e.user.dyn.Actions() {
		if d, ok := a.(k8stesting.DeleteActionImpl); ok {
			out = append(out, d)
		}
	}
	return out
}

const deployYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 3
---
# comment only
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cfg
  namespace: team
data:
  a: b
`

func TestApplyResource(t *testing.T) {
	tests := []struct {
		name        string
		req         *apiv1.ApplyK8SResourceRequest
		wantCode    connect.Code
		wantResults int
		wantPatches int
		wantErrIn   string // error of the last result
	}{
		{"two documents, default namespace", &apiv1.ApplyK8SResourceRequest{Yaml: deployYAML, Namespace: "team"}, 0, 2, 2, ""},
		{"dry run and force", &apiv1.ApplyK8SResourceRequest{Yaml: deployYAML, Namespace: "team", DryRun: true, Force: true}, 0, 2, 2, ""},
		{"namespace missing", &apiv1.ApplyK8SResourceRequest{Yaml: deployYAML}, connect.CodeInvalidArgument, 0, 0, ""},
		{"namespace conflict", &apiv1.ApplyK8SResourceRequest{Yaml: deployYAML, Namespace: "other"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"cluster-scoped with namespace", &apiv1.ApplyK8SResourceRequest{Yaml: "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: x\n  namespace: other\n"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"unknown kind", &apiv1.ApplyK8SResourceRequest{Yaml: "apiVersion: v1\nkind: Gizmo\nmetadata:\n  name: x\n", Namespace: "a"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"list kind", &apiv1.ApplyK8SResourceRequest{Yaml: "apiVersion: v1\nkind: List\nitems: []\nmetadata:\n  name: x\n"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"non-string namespace", &apiv1.ApplyK8SResourceRequest{Yaml: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  namespace: y\n"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"no name", &apiv1.ApplyK8SResourceRequest{Yaml: "apiVersion: v1\nkind: ConfigMap\nmetadata: {}\n", Namespace: "a"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"bad yaml", &apiv1.ApplyK8SResourceRequest{Yaml: "a: [", Namespace: "a"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"empty", &apiv1.ApplyK8SResourceRequest{Yaml: "---\n"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"too large", &apiv1.ApplyK8SResourceRequest{Yaml: strings.Repeat("#", 2<<20)}, connect.CodeInvalidArgument, 0, 0, ""},
		{"too many documents", &apiv1.ApplyK8SResourceRequest{Yaml: strings.Repeat("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n---\n", 51), Namespace: "a"}, connect.CodeInvalidArgument, 0, 0, ""},
		{"rbac refusal stops", &apiv1.ApplyK8SResourceRequest{Yaml: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: forbidden\n", Namespace: "team"}, 0, 1, 1, "forbidden by test"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{userObjs: []runtime.Object{uobj("apps/v1", "Deployment", "team", "web"), uobj("v1", "ConfigMap", "team", "cfg")}})
			e.user.dyn.PrependReactor("patch", "*", applyReactor)
			e.user.dyn.PrependReactor("patch", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if a.(k8stesting.PatchAction).GetName() == "forbidden" {
					return true, nil, forbidden("forbidden by test")
				}
				return false, nil, nil
			})
			tc.req.ClusterId = e.cluster.String()
			resp, err := e.svc.ApplyResource(ctxAs(operatorP(false, e.now)), connect.NewRequest(tc.req))
			if code(err) != tc.wantCode {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.wantCode)
			}
			patches := patchActions(e)
			if len(patches) != tc.wantPatches {
				t.Fatalf("patches = %d, want %d", len(patches), tc.wantPatches)
			}
			for _, p := range patches {
				if p.GetPatchType() != types.ApplyPatchType || p.PatchOptions.FieldManager != "zenitdeck" ||
					(p.PatchOptions.Force == nil || *p.PatchOptions.Force != tc.req.Force) ||
					(len(p.PatchOptions.DryRun) == 1) != tc.req.DryRun || p.GetNamespace() != "team" {
					t.Fatalf("patch = %+v %+v", p.GetPatchType(), p.PatchOptions)
				}
			}
			entries := e.audit.all()
			if err != nil {
				if len(entries) != 1 || entries[0].Result != audit.ResultDenied || entries[0].Action != ActionApply {
					t.Fatalf("audit = %+v", entries)
				}
				return
			}
			if len(resp.Msg.Results) != tc.wantResults || len(entries) != tc.wantResults {
				t.Fatalf("results = %d, audit = %d, want %d", len(resp.Msg.Results), len(entries), tc.wantResults)
			}
			last := resp.Msg.Results[len(resp.Msg.Results)-1]
			if tc.wantErrIn != "" {
				if !strings.Contains(last.Error, tc.wantErrIn) || entries[len(entries)-1].Result != audit.ResultDenied {
					t.Fatalf("last result %+v, audit %+v", last, entries[len(entries)-1])
				}
				return
			}
			for i, en := range entries {
				d := en.Details
				if en.Result != audit.ResultOK || d["verb"] != "apply" || d["dry_run"] != tc.req.DryRun || d["namespace"] != "team" ||
					d["cluster_id"] != e.cluster.String() || d["name"] != resp.Msg.Results[i].Name || d["resource"] != resp.Msg.Results[i].Resource {
					t.Fatalf("audit %d = %+v", i, en)
				}
			}
			for _, u := range e.user.identities() {
				if u.Name != "otto" || len(u.Roles) != 1 || u.Roles[0] != "operator" {
					t.Fatalf("not impersonated as the operator: %+v", u)
				}
			}
		})
	}
}

func TestApplySecretResultMasked(t *testing.T) {
	sec := uobj("v1", "Secret", "team", "s")
	e := newEnv(t, envOpts{userObjs: []runtime.Object{sec}})
	e.user.dyn.PrependReactor("patch", "*", applyReactor)
	y := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\n  namespace: team\nstringData:\n  password: hunter2\n"
	resp, err := e.svc.ApplyResource(ctxAs(operatorP(false, e.now)), connect.NewRequest(&apiv1.ApplyK8SResourceRequest{ClusterId: e.cluster.String(), Yaml: y}))
	if err != nil {
		t.Fatal(err)
	}
	if obj := resp.Msg.Results[0].Object; strings.Contains(obj, "hunter2") || !strings.Contains(obj, "********") {
		t.Fatalf("result not masked: %s", obj)
	}
	b, _ := json.Marshal(e.audit.all())
	if strings.Contains(string(b), "hunter2") {
		t.Fatal("secret value in the audit log")
	}
}

func TestWritesRefusedForClusterState(t *testing.T) {
	e := newEnv(t, envOpts{})
	ctx := ctxAs(operatorP(true, e.now))
	tests := []struct {
		name    string
		cluster string
		want    connect.Code
	}{
		{"readonly cluster", e.roCluster.String(), connect.CodeFailedPrecondition},
		{"agent offline", e.offline.String(), connect.CodeUnavailable},
		{"unknown cluster", "0190d5c0-0000-7000-8000-00000000abcd", connect.CodeNotFound},
		{"invalid cluster id", "x", connect.CodeInvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.DeleteResource(ctx, connect.NewRequest(&apiv1.DeleteK8SResourceRequest{
				ClusterId: tc.cluster, Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "a", Name: "x"}))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			if en := e.audit.last(t); en.Action != ActionDelete || en.Result == audit.ResultOK {
				t.Fatalf("audit = %+v", en)
			}
		})
	}
}

func TestDeleteResource(t *testing.T) {
	cm := &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}
	ns := &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "namespaces"}
	node := &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "nodes"}
	crd := &apiv1.K8SGroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	tests := []struct {
		name       string
		freshMFA   bool
		req        *apiv1.DeleteK8SResourceRequest
		want       connect.Code
		wantDelete bool
	}{
		{"namespaced", false, &apiv1.DeleteK8SResourceRequest{Gvr: cm, Namespace: "team", Name: "cfg", GracePeriodSeconds: -1}, 0, true},
		{"namespaced dry run", false, &apiv1.DeleteK8SResourceRequest{Gvr: cm, Namespace: "team", Name: "cfg", DryRun: true, GracePeriodSeconds: 0}, 0, true},
		{"namespaced without namespace", false, &apiv1.DeleteK8SResourceRequest{Gvr: cm, Name: "cfg"}, connect.CodeInvalidArgument, false},
		{"node without confirm", true, &apiv1.DeleteK8SResourceRequest{Gvr: node, Name: "n1"}, connect.CodeFailedPrecondition, false},
		{"node with wrong confirm", true, &apiv1.DeleteK8SResourceRequest{Gvr: node, Name: "n1", ConfirmName: "n2"}, connect.CodeFailedPrecondition, false},
		{"node confirmed", false, &apiv1.DeleteK8SResourceRequest{Gvr: node, Name: "n1", ConfirmName: "n1"}, 0, true},
		{"crd confirmed", false, &apiv1.DeleteK8SResourceRequest{Gvr: crd, Name: "widgets.example.com", ConfirmName: "widgets.example.com"}, 0, true},
		{"cluster-scoped with namespace", true, &apiv1.DeleteK8SResourceRequest{Gvr: node, Namespace: "a", Name: "n1", ConfirmName: "n1"}, connect.CodeInvalidArgument, false},
		{"namespace without fresh MFA", false, &apiv1.DeleteK8SResourceRequest{Gvr: ns, Name: "team", ConfirmName: "team"}, connect.CodePermissionDenied, false},
		{"namespace without confirm", true, &apiv1.DeleteK8SResourceRequest{Gvr: ns, Name: "team"}, connect.CodeFailedPrecondition, false},
		{"namespace confirmed with fresh MFA", true, &apiv1.DeleteK8SResourceRequest{Gvr: ns, Name: "team", ConfirmName: "team"}, 0, true},
		{"invalid name", true, &apiv1.DeleteK8SResourceRequest{Gvr: cm, Namespace: "team", Name: "../x"}, connect.CodeInvalidArgument, false},
		{"unknown resource", true, &apiv1.DeleteK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "gizmos"}, Namespace: "team", Name: "x"}, connect.CodeNotFound, false},
		{"bad grace period", true, &apiv1.DeleteK8SResourceRequest{Gvr: cm, Namespace: "team", Name: "cfg", GracePeriodSeconds: -5}, connect.CodeInvalidArgument, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{userObjs: []runtime.Object{
				uobj("v1", "ConfigMap", "team", "cfg"), uobj("v1", "Namespace", "", "team"), uobj("v1", "Node", "", "n1"),
				uobj("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "widgets.example.com"),
			}})
			tc.req.ClusterId = e.cluster.String()
			_, err := e.svc.DeleteResource(ctxAs(operatorP(tc.freshMFA, e.now)), connect.NewRequest(tc.req))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			dels := deleteActions(e)
			if (len(dels) == 1) != tc.wantDelete {
				t.Fatalf("deletes = %d", len(dels))
			}
			en := e.audit.last(t)
			if en.Action != ActionDelete || en.Details["verb"] != "delete" || en.Details["dry_run"] != tc.req.DryRun || en.Details["name"] != tc.req.Name {
				t.Fatalf("audit = %+v", en)
			}
			if tc.wantDelete {
				d := dels[0]
				if en.Result != audit.ResultOK || (len(d.DeleteOptions.DryRun) == 1) != tc.req.DryRun ||
					(tc.req.GracePeriodSeconds >= 0) != (d.DeleteOptions.GracePeriodSeconds != nil) {
					t.Fatalf("delete %+v audit %+v", d.DeleteOptions, en)
				}
			} else if en.Result != audit.ResultDenied {
				t.Fatalf("audit result = %s", en.Result)
			}
		})
	}
}

func TestScaleResource(t *testing.T) {
	dep := &apiv1.K8SGroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	tests := []struct {
		name string
		req  *apiv1.ScaleK8SResourceRequest
		want connect.Code
	}{
		{"scale", &apiv1.ScaleK8SResourceRequest{Gvr: dep, Namespace: "team", Name: "web", Replicas: 5}, 0},
		{"to zero dry run", &apiv1.ScaleK8SResourceRequest{Gvr: dep, Namespace: "team", Name: "web", Replicas: 0, DryRun: true}, 0},
		{"negative", &apiv1.ScaleK8SResourceRequest{Gvr: dep, Namespace: "team", Name: "web", Replicas: -1}, connect.CodeInvalidArgument},
		{"too many", &apiv1.ScaleK8SResourceRequest{Gvr: dep, Namespace: "team", Name: "web", Replicas: 1001}, connect.CodeInvalidArgument},
		{"no scale subresource", &apiv1.ScaleK8SResourceRequest{Gvr: &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, Namespace: "team", Name: "web", Replicas: 1}, connect.CodeFailedPrecondition},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{userObjs: []runtime.Object{uobj("apps/v1", "Deployment", "team", "web")}})
			tc.req.ClusterId = e.cluster.String()
			resp, err := e.svc.ScaleResource(ctxAs(operatorP(false, e.now)), connect.NewRequest(tc.req))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			en := e.audit.last(t)
			if en.Action != ActionScale || en.Details["replicas"] != tc.req.Replicas {
				t.Fatalf("audit = %+v", en)
			}
			if err != nil {
				return
			}
			ps := patchActions(e)
			if len(ps) != 1 || ps[0].GetSubresource() != "scale" || ps[0].GetPatchType() != types.MergePatchType ||
				string(ps[0].GetPatch()) != `{"spec":{"replicas":`+itoa(tc.req.Replicas)+`}}` {
				t.Fatalf("patch = %+v", ps)
			}
			if resp.Msg.Replicas != tc.req.Replicas || en.Result != audit.ResultOK || en.Details["dry_run"] != tc.req.DryRun {
				t.Fatalf("resp %+v audit %+v", resp.Msg, en)
			}
		})
	}
}

// applyReactor answers server-side apply patches with the applied object
// (the fake object tracker cannot apply to unstructured objects).
func applyReactor(a k8stesting.Action) (bool, runtime.Object, error) {
	p := a.(k8stesting.PatchAction)
	if p.GetPatchType() != types.ApplyPatchType {
		return false, nil, nil
	}
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(p.GetPatch()); err != nil {
		return true, nil, err
	}
	return true, u, nil
}

func itoa(i int32) string { b, _ := json.Marshal(i); return string(b) }

func TestRestartWorkload(t *testing.T) {
	tests := []struct {
		name string
		gvr  *apiv1.K8SGroupVersionResource
		want connect.Code
	}{
		{"deployment", &apiv1.K8SGroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, 0},
		{"configmap", &apiv1.K8SGroupVersionResource{Version: "v1", Resource: "configmaps"}, connect.CodeInvalidArgument},
		{"statefulset not served", &apiv1.K8SGroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}, connect.CodeNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{userObjs: []runtime.Object{uobj("apps/v1", "Deployment", "team", "web")}})
			resp, err := e.svc.RestartWorkload(ctxAs(operatorP(false, e.now)), connect.NewRequest(&apiv1.RestartK8SWorkloadRequest{
				ClusterId: e.cluster.String(), Gvr: tc.gvr, Namespace: "team", Name: "web"}))
			if code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tc.want)
			}
			en := e.audit.last(t)
			if en.Action != ActionRestart {
				t.Fatalf("audit = %+v", en)
			}
			if err != nil {
				return
			}
			ps := patchActions(e)
			want := `{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":"2026-12-07T12:00:00Z"}}}}}`
			if len(ps) != 1 || string(ps[0].GetPatch()) != want || !resp.Msg.RestartedAt.AsTime().Equal(e.now) || en.Result != audit.ResultOK {
				t.Fatalf("patch = %s, resp %+v", ps[0].GetPatch(), resp.Msg)
			}
		})
	}
}
