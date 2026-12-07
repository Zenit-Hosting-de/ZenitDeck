package k8sresourcesapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// ListAPIResources implements K8sResourceServiceHandler.
func (s *Service) ListAPIResources(ctx context.Context, req *connect.Request[apiv1.ListK8SAPIResourcesRequest]) (*connect.Response[apiv1.ListK8SAPIResourcesResponse], error) {
	id, _, err := s.cluster(ctx, req.Msg.GetClusterId())
	if err != nil {
		return nil, s.connectErr(err)
	}
	r, err := s.d.Discovery.Get(ctx, id, req.Msg.GetRefresh())
	if err != nil {
		return nil, s.connectErr(err)
	}
	out := &apiv1.ListK8SAPIResourcesResponse{FailedGroups: r.FailedGroups, FetchedAt: timestamppb.New(r.FetchedAt)}
	for _, res := range r.Resources {
		out.Resources = append(out.Resources, &apiv1.K8SAPIResource{
			Group: res.GVR.Group, Version: res.GVR.Version, Resource: res.GVR.Resource, Kind: res.Kind,
			Namespaced: res.Namespaced, Verbs: res.Verbs, ShortNames: res.ShortNames, Categories: res.Categories,
			Preferred: res.Preferred, Subresources: res.Subresources,
		})
	}
	return connect.NewResponse(out), nil
}

// secretsAllowed refuses Secrets to users below operator ("readonly may
// list/get/watch non-secret resources").
func secretsAllowed(p auth.Principal, gvr schema.GroupVersionResource) error {
	if informers.IsSecret(gvr) && p.Role < minSecretReader {
		return connect.NewError(connect.CodePermissionDenied, errors.New("reading secrets requires the operator role"))
	}
	return nil
}

// ListResources implements K8sResourceServiceHandler.
func (s *Service) ListResources(ctx context.Context, req *connect.Request[apiv1.ListK8SResourcesRequest]) (*connect.Response[apiv1.ListK8SResourcesResponse], error) {
	m := req.Msg
	p := principal(ctx)
	gvr := gvrFrom(m.GetGvr())
	if err := secretsAllowed(p, gvr); err != nil {
		return nil, err
	}
	id, _, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.connectErr(err)
	}
	res, err := s.resource(ctx, id, gvr, m.GetNamespace(), false, "list")
	if err != nil {
		return nil, s.connectErr(err)
	}
	if _, err := informers.ParseLabelSelector(m.GetLabelSelector()); err != nil {
		return nil, s.connectErr(err)
	}
	if _, err := informers.ParseFieldSelector(m.GetFieldSelector()); err != nil {
		return nil, s.connectErr(err)
	}
	cont := m.GetContinueToken()
	if len(cont) > 8192 || strings.ContainsFunc(cont, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return nil, invalidf("invalid continue token")
	}
	limit := int(m.GetLimit())
	switch {
	case limit == 0:
		limit = s.cfg.DefaultListLimit
	case limit > s.cfg.MaxListLimit:
		limit = s.cfg.MaxListLimit
	}
	cfg, err := s.d.Clients.UserREST(id, kubeUser(p))
	if err != nil {
		return nil, s.connectErr(err)
	}
	q := url.Values{}
	q.Set("limit", strconv.Itoa(limit))
	if cont != "" {
		q.Set("continue", cont)
	}
	if v := m.GetLabelSelector(); v != "" {
		q.Set("labelSelector", v)
	}
	if v := m.GetFieldSelector(); v != "" {
		q.Set("fieldSelector", v)
	}
	ctx, cancel := s.timeout(ctx)
	defer cancel()
	out, err := s.listTable(ctx, cfg, res, m.GetNamespace(), q)
	if err != nil {
		return nil, s.connectErr(err)
	}
	return connect.NewResponse(out), nil
}

// apiPath returns the collection path of a resource.
func apiPath(gvr schema.GroupVersionResource, namespaced bool, ns string) string {
	var b strings.Builder
	if gvr.Group == "" {
		b.WriteString("/api/" + gvr.Version)
	} else {
		b.WriteString("/apis/" + gvr.Group + "/" + gvr.Version)
	}
	if namespaced && ns != "" {
		b.WriteString("/namespaces/" + ns)
	}
	b.WriteString("/" + gvr.Resource)
	return b.String()
}

// tableAccept asks for the server-side Table format with the full objects,
// falling back to a plain list (aggregated APIs without Table support).
const tableAccept = "application/json;as=Table;v=v1;g=meta.k8s.io,application/json"

// listTable lists one page with the user's identity.
func (s *Service) listTable(ctx context.Context, cfg *rest.Config, res informers.APIResource, ns string, q url.Values) (*apiv1.ListK8SResourcesResponse, error) {
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	q.Set("includeObject", "Object")
	u := strings.TrimRight(cfg.Host, "/") + apiPath(res.GVR, res.Namespaced, ns) + "?" + q.Encode()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Accept", tableAccept)
	resp, err := hc.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > s.cfg.MaxResponseBytes {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("list response too large: use a smaller limit"))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, statusError(resp.StatusCode, body)
	}
	var head struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return nil, fmt.Errorf("list response: %w", err)
	}
	secrets := informers.IsSecret(res.GVR)
	if head.Kind == "Table" {
		var t metav1.Table
		if err := json.Unmarshal(body, &t); err != nil {
			return nil, fmt.Errorf("table response: %w", err)
		}
		return s.fromTable(&t, secrets)
	}
	var l unstructured.UnstructuredList
	if err := l.UnmarshalJSON(body); err != nil {
		return nil, fmt.Errorf("list response: %w", err)
	}
	out := &apiv1.ListK8SResourcesResponse{
		Columns:            []*apiv1.K8STableColumn{{Name: "Name", Type: "string", Format: "name"}, {Name: "Created At", Type: "date"}},
		ContinueToken:      l.GetContinue(),
		ResourceVersion:    l.GetResourceVersion(),
		RemainingItemCount: -1,
		Masked:             secrets,
	}
	if rc := l.GetRemainingItemCount(); rc != nil {
		out.RemainingItemCount = *rc
	}
	for i := range l.Items {
		o := &l.Items[i]
		item, err := s.item(o, secrets)
		if err != nil {
			return nil, err
		}
		item.Cells = []string{o.GetName(), o.GetCreationTimestamp().UTC().Format("2006-01-02T15:04:05Z")}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// statusError converts an API server error response.
func statusError(code int, body []byte) error {
	var st metav1.Status
	if json.Unmarshal(body, &st) == nil && st.Kind == "Status" {
		if st.Code == 0 {
			st.Code = int32(code)
		}
		return &apierrors.StatusError{ErrStatus: st}
	}
	return apierrors.NewGenericServerResponse(code, http.MethodGet, schema.GroupResource{}, "", "", 0, false)
}

func (s *Service) fromTable(t *metav1.Table, secrets bool) (*apiv1.ListK8SResourcesResponse, error) {
	out := &apiv1.ListK8SResourcesResponse{ContinueToken: t.Continue, ResourceVersion: t.ResourceVersion, RemainingItemCount: -1, Masked: secrets}
	if t.RemainingItemCount != nil {
		out.RemainingItemCount = *t.RemainingItemCount
	}
	for _, c := range t.ColumnDefinitions {
		out.Columns = append(out.Columns, &apiv1.K8STableColumn{Name: c.Name, Type: c.Type, Format: c.Format, Description: c.Description, Priority: c.Priority})
	}
	for _, r := range t.Rows {
		o := &unstructured.Unstructured{Object: map[string]any{}}
		// Without the object (includeObject not honored) only the cells
		// are returned. Full Secret objects are masked by item().
		if len(r.Object.Raw) > 0 {
			if err := o.UnmarshalJSON(r.Object.Raw); err != nil {
				return nil, fmt.Errorf("table row object: %w", err)
			}
		}
		item, err := s.item(o, secrets)
		if err != nil {
			return nil, err
		}
		for _, c := range r.Cells {
			item.Cells = append(item.Cells, cellString(c))
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// cellString renders a table cell.
func cellString(c any) string {
	switch v := c.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return v.String()
	}
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return string(b)
}

// item converts a listed object (masked and stripped as configured).
func (s *Service) item(o *unstructured.Unstructured, secret bool) (*apiv1.K8SResourceItem, error) {
	if secret || informers.IsSecretObject(o) {
		informers.MaskSecret(o)
	}
	if s.cfg.StripManagedFields {
		o.SetManagedFields(nil)
	}
	b, err := json.Marshal(o.Object)
	if err != nil {
		return nil, err
	}
	it := &apiv1.K8SResourceItem{Name: o.GetName(), Namespace: o.GetNamespace(), Uid: string(o.GetUID()),
		ResourceVersion: o.GetResourceVersion(), Object: string(b)}
	if ts := o.GetCreationTimestamp(); !ts.IsZero() {
		it.CreatedAt = timestamppb.New(ts.Time)
	}
	return it, nil
}

// GetResource implements K8sResourceServiceHandler.
func (s *Service) GetResource(ctx context.Context, req *connect.Request[apiv1.GetK8SResourceRequest]) (*connect.Response[apiv1.GetK8SResourceResponse], error) {
	m := req.Msg
	p := principal(ctx)
	gvr := gvrFrom(m.GetGvr())
	if err := secretsAllowed(p, gvr); err != nil {
		return nil, err
	}
	if err := informers.ValidateName(m.GetName()); err != nil {
		return nil, s.connectErr(err)
	}
	id, _, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.connectErr(err)
	}
	res, err := s.resource(ctx, id, gvr, m.GetNamespace(), true, "get")
	if err != nil {
		return nil, s.connectErr(err)
	}
	o, err := s.getObject(ctx, id, p, res, m.GetNamespace(), m.GetName())
	if err != nil {
		return nil, s.connectErr(err)
	}
	out := &apiv1.GetK8SResourceResponse{Kind: o.GetKind(), ResourceVersion: o.GetResourceVersion()}
	if informers.IsSecret(gvr) || informers.IsSecretObject(o) {
		out.SecretKeys = informers.MaskSecret(o)
		out.Masked = true
	}
	if !m.GetIncludeManagedFields() {
		o.SetManagedFields(nil)
	}
	j, y, err := encode(o)
	if err != nil {
		return nil, s.connectErr(err)
	}
	out.Json, out.Yaml = j, y
	return connect.NewResponse(out), nil
}

func (s *Service) getObject(ctx context.Context, id uuid.UUID, p auth.Principal, res informers.APIResource, ns, name string) (*unstructured.Unstructured, error) {
	dyn, err := s.d.Clients.UserDynamic(id, kubeUser(p))
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.timeout(ctx)
	defer cancel()
	return dyn.Resource(res.GVR).Namespace(nsFor(res, ns)).Get(ctx, name, metav1.GetOptions{})
}

func nsFor(res informers.APIResource, ns string) string {
	if !res.Namespaced {
		return ""
	}
	return ns
}

// encode returns the object as indented JSON and YAML.
func encode(o *unstructured.Unstructured) (string, string, error) {
	j, err := json.MarshalIndent(o.Object, "", "  ")
	if err != nil {
		return "", "", err
	}
	y, err := yaml.JSONToYAML(j)
	if err != nil {
		return "", "", err
	}
	if !utf8.Valid(y) {
		return "", "", errors.New("object is not valid UTF-8")
	}
	return string(j), string(y), nil
}
