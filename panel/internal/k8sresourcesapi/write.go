package k8sresourcesapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// RestartAnnotation is the pod template annotation set by RestartWorkload
// (the same as "kubectl rollout restart").
const RestartAnnotation = "kubectl.kubernetes.io/restartedAt"

// restartable are the workloads RestartWorkload accepts.
var restartable = map[schema.GroupVersionResource]bool{
	{Group: "apps", Version: "v1", Resource: "deployments"}:  true,
	{Group: "apps", Version: "v1", Resource: "statefulsets"}: true,
	{Group: "apps", Version: "v1", Resource: "daemonsets"}:   true,
}

func dryRunOpt(dry bool) []string {
	if dry {
		return []string{metav1.DryRunAll}
	}
	return nil
}

// --- apply -------------------------------------------------------------------

// applyDoc is a validated document of ApplyResource.
type applyDoc struct {
	obj *unstructured.Unstructured
	res informers.APIResource
	ns  string
}

// parseDocuments splits YAML/JSON documents (empty documents are skipped).
func parseDocuments(src string, maxDocs int) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(src), 4096)
	var out []*unstructured.Unstructured
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalidf("document %d: %v", len(out)+1, err)
		}
		if len(m) == 0 {
			continue
		}
		if len(out) == maxDocs {
			return nil, invalidf("at most %d documents per apply", maxDocs)
		}
		out = append(out, &unstructured.Unstructured{Object: m})
	}
	if len(out) == 0 {
		return nil, invalidf("no document to apply")
	}
	return out, nil
}

// planApply validates every document before anything is applied.
func (s *Service) planApply(ctx context.Context, cluster uuid.UUID, objs []*unstructured.Unstructured, defaultNS string) ([]applyDoc, error) {
	if err := informers.ValidateNamespace(defaultNS, true); err != nil {
		return nil, err
	}
	docs := make([]applyDoc, 0, len(objs))
	for i, o := range objs {
		n := i + 1
		for _, f := range []string{"apiVersion", "kind"} {
			if v, ok := o.Object[f]; ok {
				if _, isStr := v.(string); !isStr {
					return nil, invalidf("document %d: %s must be a string", n, f)
				}
			}
		}
		for _, f := range []string{"name", "namespace"} {
			if v, ok, _ := unstructured.NestedFieldNoCopy(o.Object, "metadata", f); ok {
				if _, isStr := v.(string); !isStr {
					return nil, invalidf("document %d: metadata.%s must be a string", n, f)
				}
			}
		}
		gvk := o.GroupVersionKind()
		if o.GetAPIVersion() == "" || gvk.Version == "" {
			return nil, invalidf("document %d: apiVersion missing", n)
		}
		if err := informers.ValidateKind(gvk.Kind); err != nil {
			return nil, invalidf("document %d: %v", n, err)
		}
		if strings.HasSuffix(gvk.Kind, "List") {
			return nil, invalidf("document %d: lists are not supported, use one document per object", n)
		}
		if err := informers.ValidateName(o.GetName()); err != nil {
			return nil, invalidf("document %d: %v", n, err)
		}
		res, err := s.d.Discovery.ResolveKind(ctx, cluster, gvk)
		if err != nil {
			return nil, invalidf("document %d: %v", n, err)
		}
		if !res.HasVerb("patch") {
			return nil, invalidf("document %d: %s cannot be applied (no patch verb)", n, res.GVR.Resource)
		}
		ns := o.GetNamespace()
		switch {
		case !res.Namespaced && ns != "":
			return nil, invalidf("document %d: %s is cluster-scoped but has a namespace", n, gvk.Kind)
		case res.Namespaced && ns == "":
			ns = defaultNS
			if ns == "" {
				return nil, invalidf("document %d: namespace missing (set metadata.namespace or choose one)", n)
			}
			o.SetNamespace(ns)
		case res.Namespaced && defaultNS != "" && ns != defaultNS:
			return nil, invalidf("document %d: namespace %q differs from the selected namespace %q", n, ns, defaultNS)
		}
		if err := informers.ValidateNamespace(ns, !res.Namespaced); err != nil {
			return nil, invalidf("document %d: %v", n, err)
		}
		// Server-side apply refuses managedFields in the request.
		o.SetManagedFields(nil)
		docs = append(docs, applyDoc{obj: o, res: res, ns: ns})
	}
	return docs, nil
}

// ApplyResource implements K8sResourceServiceHandler (server-side apply,
// impersonated; one audit entry per object).
func (s *Service) ApplyResource(ctx context.Context, req *connect.Request[apiv1.ApplyK8SResourceRequest]) (*connect.Response[apiv1.ApplyK8SResourceResponse], error) {
	m := req.Msg
	p := principal(ctx)
	clusterID, _ := uuid.Parse(m.GetClusterId())
	base := s.entry(ctx, ActionApply, "apply", target{cluster: clusterID, namespace: m.GetNamespace()}, m.GetDryRun())
	base.Details["force"] = m.GetForce()
	if len(m.GetYaml()) > s.cfg.MaxApplyBytes {
		return nil, s.fail(ctx, base, invalidf("the YAML is larger than %d bytes", s.cfg.MaxApplyBytes))
	}
	id, info, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, base, err)
	}
	if err := s.writable(info); err != nil {
		return nil, s.fail(ctx, base, err)
	}
	objs, err := parseDocuments(m.GetYaml(), s.cfg.MaxApplyDocuments)
	if err != nil {
		return nil, s.fail(ctx, base, err)
	}
	docs, err := s.planApply(ctx, id, objs, m.GetNamespace())
	if err != nil {
		return nil, s.fail(ctx, base, err)
	}
	dyn, err := s.d.Clients.UserDynamic(id, kubeUser(p))
	if err != nil {
		return nil, s.fail(ctx, base, err)
	}
	force := m.GetForce()
	out := &apiv1.ApplyK8SResourceResponse{DryRun: m.GetDryRun()}
	for _, d := range docs {
		t := target{cluster: id, gvr: d.res.GVR, namespace: d.ns, name: d.obj.GetName()}
		e := s.entry(ctx, ActionApply, "apply", t, m.GetDryRun())
		e.Details["kind"] = d.obj.GetKind()
		e.Details["force"] = force
		r := &apiv1.K8SApplyResult{Group: d.res.GVR.Group, Version: d.res.GVR.Version, Resource: d.res.GVR.Resource,
			Kind: d.obj.GetKind(), Namespace: d.ns, Name: d.obj.GetName()}
		out.Results = append(out.Results, r)
		body, err := json.Marshal(d.obj.Object)
		if err != nil {
			return nil, s.fail(ctx, e, invalidf("document %s: %v", d.obj.GetName(), err))
		}
		actx, cancel := s.timeout(ctx)
		applied, err := dyn.Resource(d.res.GVR).Namespace(nsFor(d.res, d.ns)).Patch(actx, d.obj.GetName(), types.ApplyPatchType, body,
			metav1.PatchOptions{FieldManager: s.cfg.FieldManager, Force: &force, DryRun: dryRunOpt(m.GetDryRun())})
		cancel()
		if err != nil {
			_ = s.fail(ctx, e, err)
			r.Error = s.connectErr(err).Message()
			return connect.NewResponse(out), nil // stop at the first error
		}
		s.ok(ctx, e)
		if it, err := s.item(applied, informers.IsSecret(d.res.GVR)); err == nil {
			r.Object = it.Object
		}
	}
	return connect.NewResponse(out), nil
}

// --- delete ------------------------------------------------------------------

// DeleteResource implements K8sResourceServiceHandler.
func (s *Service) DeleteResource(ctx context.Context, req *connect.Request[apiv1.DeleteK8SResourceRequest]) (*connect.Response[apiv1.DeleteK8SResourceResponse], error) {
	m := req.Msg
	p := principal(ctx)
	clusterID, _ := uuid.Parse(m.GetClusterId())
	gvr := gvrFrom(m.GetGvr())
	t := target{cluster: clusterID, gvr: gvr, namespace: m.GetNamespace(), name: m.GetName()}
	e := s.entry(ctx, ActionDelete, "delete", t, m.GetDryRun())
	if err := informers.ValidateName(m.GetName()); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	gp := m.GetGracePeriodSeconds()
	if gp < -1 || gp > 86400 {
		return nil, s.fail(ctx, e, invalidf("grace_period_seconds must be between -1 and 86400"))
	}
	id, info, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.writable(info); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	res, err := s.resource(ctx, id, gvr, m.GetNamespace(), true, "delete")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	// SECURITY.md 4.6: cluster-scoped objects (namespaces, nodes, CRDs, ...)
	// need the name typed again; namespaces also a fresh second factor.
	if !res.Namespaced && m.GetConfirmName() != m.GetName() {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("confirm_name must repeat the name of the cluster-scoped object")))
	}
	if isNamespaceGVR(gvr) && !p.FreshMFA(s.now(), s.d.FreshMFAWindow) {
		return nil, s.fail(ctx, e, auth.FreshMFAError())
	}
	dyn, err := s.d.Clients.UserDynamic(id, kubeUser(p))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	prop := metav1.DeletePropagationBackground
	opts := metav1.DeleteOptions{DryRun: dryRunOpt(m.GetDryRun()), PropagationPolicy: &prop}
	if gp >= 0 {
		opts.GracePeriodSeconds = &gp
		e.Details["grace_period_seconds"] = gp
	}
	dctx, cancel := s.timeout(ctx)
	defer cancel()
	if err := dyn.Resource(res.GVR).Namespace(nsFor(res, m.GetNamespace())).Delete(dctx, m.GetName(), opts); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.DeleteK8SResourceResponse{DryRun: m.GetDryRun()}), nil
}

// --- scale -------------------------------------------------------------------

// ScaleResource implements K8sResourceServiceHandler.
func (s *Service) ScaleResource(ctx context.Context, req *connect.Request[apiv1.ScaleK8SResourceRequest]) (*connect.Response[apiv1.ScaleK8SResourceResponse], error) {
	m := req.Msg
	p := principal(ctx)
	clusterID, _ := uuid.Parse(m.GetClusterId())
	gvr := gvrFrom(m.GetGvr())
	e := s.entry(ctx, ActionScale, "patch", target{cluster: clusterID, gvr: gvr, namespace: m.GetNamespace(), name: m.GetName()}, m.GetDryRun())
	e.Details["subresource"] = "scale"
	e.Details["replicas"] = m.GetReplicas()
	if err := informers.ValidateName(m.GetName()); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if m.GetReplicas() < 0 || m.GetReplicas() > s.cfg.MaxScaleReplicas {
		return nil, s.fail(ctx, e, invalidf("replicas must be between 0 and %d", s.cfg.MaxScaleReplicas))
	}
	id, info, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.writable(info); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	res, err := s.resource(ctx, id, gvr, m.GetNamespace(), true)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if !res.HasSubresource("scale") {
		return nil, s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s cannot be scaled", gvr.Resource)))
	}
	dyn, err := s.d.Clients.UserDynamic(id, kubeUser(p))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"replicas": m.GetReplicas()}})
	pctx, cancel := s.timeout(ctx)
	defer cancel()
	out, err := dyn.Resource(res.GVR).Namespace(nsFor(res, m.GetNamespace())).Patch(pctx, m.GetName(), types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: s.cfg.FieldManager, DryRun: dryRunOpt(m.GetDryRun())}, "scale")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	s.ok(ctx, e)
	replicas := m.GetReplicas()
	if v, ok, _ := unstructured.NestedInt64(out.Object, "spec", "replicas"); ok {
		replicas = int32(v)
	}
	return connect.NewResponse(&apiv1.ScaleK8SResourceResponse{Replicas: replicas, DryRun: m.GetDryRun()}), nil
}

// --- restart -----------------------------------------------------------------

// RestartWorkload implements K8sResourceServiceHandler.
func (s *Service) RestartWorkload(ctx context.Context, req *connect.Request[apiv1.RestartK8SWorkloadRequest]) (*connect.Response[apiv1.RestartK8SWorkloadResponse], error) {
	m := req.Msg
	p := principal(ctx)
	clusterID, _ := uuid.Parse(m.GetClusterId())
	gvr := gvrFrom(m.GetGvr())
	e := s.entry(ctx, ActionRestart, "patch", target{cluster: clusterID, gvr: gvr, namespace: m.GetNamespace(), name: m.GetName()}, m.GetDryRun())
	if err := informers.ValidateName(m.GetName()); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if !restartable[gvr] {
		return nil, s.fail(ctx, e, invalidf("only deployments, statefulsets and daemonsets (apps/v1) can be restarted"))
	}
	id, info, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.writable(info); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	res, err := s.resource(ctx, id, gvr, m.GetNamespace(), true, "patch")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	dyn, err := s.d.Clients.UserDynamic(id, kubeUser(p))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	now := s.now().UTC().Truncate(time.Second)
	e.Details["restarted_at"] = now.Format(time.RFC3339)
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{RestartAnnotation: now.Format(time.RFC3339)}}}}})
	pctx, cancel := s.timeout(ctx)
	defer cancel()
	if _, err := dyn.Resource(res.GVR).Namespace(m.GetNamespace()).Patch(pctx, m.GetName(), types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: s.cfg.FieldManager, DryRun: dryRunOpt(m.GetDryRun())}); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	s.ok(ctx, e)
	return connect.NewResponse(&apiv1.RestartK8SWorkloadResponse{RestartedAt: timestamppb.New(now), DryRun: m.GetDryRun()}), nil
}
