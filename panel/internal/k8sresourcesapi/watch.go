package k8sresourcesapi

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

var eventsGVR = schema.GroupVersionResource{Version: "v1", Resource: "events"}

func eventProto(t apiv1.K8SWatchEventType, o *unstructured.Unstructured) (*apiv1.K8SResourceEvent, error) {
	b, err := json.Marshal(o.Object)
	if err != nil {
		return nil, err
	}
	return &apiv1.K8SResourceEvent{Type: t, Name: o.GetName(), Namespace: o.GetNamespace(), Uid: string(o.GetUID()),
		ResourceVersion: o.GetResourceVersion(), Object: string(b)}, nil
}

func watchType(t informers.EventType) apiv1.K8SWatchEventType {
	switch t {
	case informers.Added:
		return apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_ADDED
	case informers.Modified:
		return apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_MODIFIED
	case informers.Deleted:
		return apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_DELETED
	}
	return apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_UNSPECIFIED
}

// WatchResources implements K8sResourceServiceHandler: initial snapshot and
// changes from the shared cache, after an impersonated access review for
// list and watch (re-checked every watch_access_recheck).
func (s *Service) WatchResources(ctx context.Context, req *connect.Request[apiv1.WatchK8SResourcesRequest], stream *connect.ServerStream[apiv1.K8SResourceEvent]) error {
	m := req.Msg
	p := principal(ctx)
	gvr := gvrFrom(m.GetGvr())
	if informers.IsSecret(gvr) {
		return s.connectErr(informers.ErrSecretsNotCached)
	}
	id, _, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return s.connectErr(err)
	}
	res, err := s.resource(ctx, id, gvr, m.GetNamespace(), false, "list", "watch")
	if err != nil {
		return s.connectErr(err)
	}
	sel, err := informers.ParseLabelSelector(m.GetLabelSelector())
	if err != nil {
		return s.connectErr(err)
	}
	areq := informers.AccessRequest{ClusterID: id, User: kubeUser(p), GVR: res.GVR, Namespace: m.GetNamespace()}
	if err := s.d.Access.CheckAll(ctx, areq, "list", "watch"); err != nil {
		return s.connectErr(err)
	}
	sub, err := s.d.Watcher.Subscribe(ctx, id, res.GVR, informers.Filter{Namespace: m.GetNamespace(), Selector: sel})
	if err != nil {
		return s.connectErr(err)
	}
	defer sub.Close()
	for _, o := range sub.Initial {
		ev, err := eventProto(apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_ADDED, o)
		if err != nil {
			return s.connectErr(err)
		}
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
	if err := stream.Send(&apiv1.K8SResourceEvent{Type: apiv1.K8SWatchEventType_K8S_WATCH_EVENT_TYPE_SYNCED}); err != nil {
		return err
	}
	recheckInterval := s.cfg.WatchAccessRecheck.Duration
	if recheckInterval <= 0 {
		recheckInterval = time.Minute
	}
	recheck := time.NewTicker(recheckInterval)
	defer recheck.Stop()
	for {
		select {
		case <-ctx.Done():
			return s.connectErr(ctx.Err())
		case <-sub.Done():
			return s.connectErr(sub.Err())
		case <-recheck.C:
			if err := s.recheckPrincipal(ctx, p); err != nil {
				return s.connectErr(err)
			}
			if err := s.d.Access.CheckAll(ctx, areq, "list", "watch"); err != nil {
				return s.connectErr(err)
			}
		case e := <-sub.Events():
			ev, err := eventProto(watchType(e.Type), e.Object)
			if err != nil {
				return s.connectErr(err)
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
	}
}

// ListEvents implements K8sResourceServiceHandler (core/v1 events of one
// involved object, from the always-on events informer).
func (s *Service) ListEvents(ctx context.Context, req *connect.Request[apiv1.ListK8SEventsRequest]) (*connect.Response[apiv1.ListK8SEventsResponse], error) {
	m := req.Msg
	p := principal(ctx)
	if err := informers.ValidateNamespace(m.GetNamespace(), true); err != nil {
		return nil, s.connectErr(err)
	}
	if err := informers.ValidateKind(m.GetKind()); err != nil {
		return nil, invalid(err)
	}
	if err := informers.ValidateName(m.GetName()); err != nil {
		return nil, s.connectErr(err)
	}
	if len(m.GetUid()) > 64 {
		return nil, invalidf("invalid uid")
	}
	id, _, err := s.cluster(ctx, m.GetClusterId())
	if err != nil {
		return nil, s.connectErr(err)
	}
	areq := informers.AccessRequest{ClusterID: id, User: kubeUser(p), GVR: eventsGVR, Namespace: m.GetNamespace()}
	if err := s.d.Access.CheckAll(ctx, areq, "list"); err != nil {
		return nil, s.connectErr(err)
	}
	items, err := s.d.Watcher.List(ctx, id, eventsGVR, informers.Filter{Namespace: m.GetNamespace()})
	if err != nil {
		return nil, s.connectErr(err)
	}
	type ev struct {
		p    *apiv1.K8SEvent
		last time.Time
	}
	var evs []ev
	for _, o := range items {
		io, _, _ := unstructured.NestedStringMap(o.Object, "involvedObject")
		if io["kind"] != m.GetKind() || io["name"] != m.GetName() || io["namespace"] != m.GetNamespace() {
			continue
		}
		if m.GetUid() != "" && io["uid"] != m.GetUid() {
			continue
		}
		e, last := eventFrom(o)
		evs = append(evs, ev{e, last})
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].last.After(evs[j].last) })
	if len(evs) > s.cfg.MaxEvents {
		evs = evs[:s.cfg.MaxEvents]
	}
	out := &apiv1.ListK8SEventsResponse{}
	for _, e := range evs {
		out.Events = append(out.Events, e.p)
	}
	return connect.NewResponse(out), nil
}

func parseTime(o *unstructured.Unstructured, fields ...string) time.Time {
	s, _, _ := unstructured.NestedString(o.Object, fields...)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func tsOrNil(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// eventFrom converts a core/v1 Event (old and new style timestamps).
func eventFrom(o *unstructured.Unstructured) (*apiv1.K8SEvent, time.Time) {
	str := func(f ...string) string { v, _, _ := unstructured.NestedString(o.Object, f...); return v }
	count, _, _ := unstructured.NestedInt64(o.Object, "count")
	if sc, ok, _ := unstructured.NestedInt64(o.Object, "series", "count"); ok && sc > count {
		count = sc
	}
	first := parseTime(o, "firstTimestamp")
	if first.IsZero() {
		first = parseTime(o, "eventTime")
	}
	last := parseTime(o, "lastTimestamp")
	if t := parseTime(o, "series", "lastObservedTime"); t.After(last) {
		last = t
	}
	if last.IsZero() {
		last = first
	}
	if last.IsZero() {
		last = o.GetCreationTimestamp().Time
	}
	source := str("source", "component")
	if source == "" {
		source = str("reportingComponent")
	}
	if h := str("source", "host"); h != "" {
		source += " (" + h + ")"
	}
	if count < 1 {
		count = 1
	}
	return &apiv1.K8SEvent{
		Type: str("type"), Reason: str("reason"), Message: str("message"), Count: int32(min(count, 1<<31-1)),
		FirstSeen: tsOrNil(first), LastSeen: tsOrNil(last), Source: source,
		InvolvedKind: str("involvedObject", "kind"), InvolvedName: str("involvedObject", "name"),
		InvolvedNamespace: str("involvedObject", "namespace"),
	}, last
}
