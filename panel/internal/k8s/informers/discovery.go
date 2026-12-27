package informers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

// Errors of Discovery.
var (
	ErrUnknownResource = errors.New("resource type not served by the cluster")
	ErrUnknownKind     = errors.New("kind not served by the cluster")
)

// APIResource is a resource type served by a cluster.
type APIResource struct {
	GVR          schema.GroupVersionResource
	Kind         string
	Namespaced   bool
	Verbs        []string
	ShortNames   []string
	Categories   []string
	Preferred    bool
	Subresources []string
}

// HasVerb reports whether the resource supports verb.
func (r APIResource) HasVerb(verb string) bool { return slices.Contains(r.Verbs, verb) }

// HasSubresource reports whether the resource has the subresource.
func (r APIResource) HasSubresource(sub string) bool { return slices.Contains(r.Subresources, sub) }

// DiscoveryResult is the cached discovery data of a cluster.
type DiscoveryResult struct {
	Resources []APIResource
	// FailedGroups are group versions that could not be discovered.
	FailedGroups []string
	FetchedAt    time.Time

	byGVR map[schema.GroupVersionResource]int
	byGVK map[schema.GroupVersionKind]int
}

// Discovery caches the API resources per cluster (background identity;
// discovery documents are not secret).
type Discovery struct {
	clients BackgroundClients
	ttl     time.Duration
	minRef  time.Duration
	timeout time.Duration
	now     func() time.Time

	mu      sync.Mutex
	entries map[uuid.UUID]*discoveryEntry
}

type discoveryEntry struct {
	mu          sync.Mutex // serializes fetches of one cluster
	result      *DiscoveryResult
	invalidated atomic.Bool
}

// NewDiscovery returns the cache (cfg must be valid).
func NewDiscovery(cfg Config, clients BackgroundClients) *Discovery {
	return &Discovery{
		clients: clients, ttl: cfg.DiscoveryTTL.Duration, minRef: cfg.DiscoveryMinRefresh.Duration,
		timeout: cfg.RequestTimeout.Duration, now: time.Now, entries: map[uuid.UUID]*discoveryEntry{},
	}
}

func (d *Discovery) entry(clusterID uuid.UUID) *discoveryEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.entries[clusterID]
	if !ok {
		e = &discoveryEntry{}
		d.entries[clusterID] = e
	}
	return e
}

// Invalidate drops the cached data of a cluster.
func (d *Discovery) Invalidate(clusterID uuid.UUID) {
	d.mu.Lock()
	if e := d.entries[clusterID]; e != nil {
		e.invalidated.Store(true)
		delete(d.entries, clusterID)
	}
	d.mu.Unlock()
}

// Get returns the discovery data of a cluster (cached for DiscoveryTTL).
// refresh forces a new fetch unless the last one is younger than
// DiscoveryMinRefresh.
func (d *Discovery) Get(ctx context.Context, clusterID uuid.UUID, refresh bool) (*DiscoveryResult, error) {
	for range 4 {
		e := d.entry(clusterID)
		e.mu.Lock()
		if e.invalidated.Load() {
			e.mu.Unlock()
			continue
		}
		now := d.now()
		if r := e.result; r != nil {
			age := now.Sub(r.FetchedAt)
			if age < d.ttl && (!refresh || age < d.minRef) {
				e.mu.Unlock()
				return r, nil
			}
		}
		r, err := d.fetch(ctx, clusterID)
		if err != nil {
			if e.result == nil {
				d.mu.Lock()
				if d.entries[clusterID] == e {
					delete(d.entries, clusterID)
				}
				d.mu.Unlock()
			}
			prev := e.result
			inv := e.invalidated.Load()
			e.mu.Unlock()
			if prev != nil && refresh && !inv {
				return prev, nil // keep serving the last good data
			}
			return nil, err
		}
		if !e.invalidated.Load() {
			e.result = r
		}
		e.mu.Unlock()
		return r, nil
	}
	return d.fetch(ctx, clusterID)
}

func (d *Discovery) fetch(ctx context.Context, clusterID uuid.UUID) (*DiscoveryResult, error) {
	dc, err := d.clients.Discovery(clusterID)
	if err != nil {
		return nil, err
	}
	type res struct {
		groups []*metav1.APIGroup
		lists  []*metav1.APIResourceList
		err    error
	}
	ch := make(chan res, 1)
	tctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	go func() {
		var r res
		if dcc, ok := dc.(groupsAndResourcesWithContext); ok {
			r.groups, r.lists, r.err = dcc.ServerGroupsAndResourcesWithContext(tctx)
		} else {
			r.groups, r.lists, r.err = dc.ServerGroupsAndResources()
		}
		ch <- r
	}()
	var r res
	select {
	case r = <-ch:
	case <-tctx.Done():
		return nil, fmt.Errorf("discovery: %w", tctx.Err())
	}
	var failed []string
	if r.err != nil {
		var gdf *discovery.ErrGroupDiscoveryFailed
		if !errors.As(r.err, &gdf) || len(r.lists) == 0 {
			return nil, fmt.Errorf("discovery: %w", r.err)
		}
		for gv := range gdf.Groups {
			failed = append(failed, gv.String())
		}
		sort.Strings(failed)
	}
	return buildResult(r.groups, r.lists, failed, d.now()), nil
}

type groupsAndResourcesWithContext interface {
	ServerGroupsAndResourcesWithContext(ctx context.Context) ([]*metav1.APIGroup, []*metav1.APIResourceList, error)
}

func buildResult(groups []*metav1.APIGroup, lists []*metav1.APIResourceList, failed []string, now time.Time) *DiscoveryResult {
	preferred := map[string]string{}
	for _, g := range groups {
		if g != nil {
			preferred[g.Name] = g.PreferredVersion.Version
		}
	}
	out := &DiscoveryResult{FailedGroups: failed, FetchedAt: now,
		byGVR: map[schema.GroupVersionResource]int{}, byGVK: map[schema.GroupVersionKind]int{}}
	subs := map[schema.GroupVersionResource][]string{}
	for _, l := range lists {
		if l == nil {
			continue
		}
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			continue
		}
		for _, r := range l.APIResources {
			if base, sub, ok := strings.Cut(r.Name, "/"); ok {
				k := gv.WithResource(base)
				subs[k] = append(subs[k], sub)
				continue
			}
			gvr := gv.WithResource(r.Name)
			if ValidateGVR(gvr) != nil {
				continue
			}
			out.Resources = append(out.Resources, APIResource{
				GVR: gvr, Kind: r.Kind, Namespaced: r.Namespaced, Verbs: slices.Clone([]string(r.Verbs)),
				ShortNames: slices.Clone(r.ShortNames), Categories: slices.Clone(r.Categories),
				Preferred: preferred[gv.Group] == gv.Version,
			})
		}
	}
	sort.Slice(out.Resources, func(i, j int) bool {
		a, b := out.Resources[i].GVR, out.Resources[j].GVR
		if a.Group != b.Group {
			return a.Group < b.Group
		}
		if a.Resource != b.Resource {
			return a.Resource < b.Resource
		}
		return a.Version < b.Version
	})
	for i := range out.Resources {
		r := &out.Resources[i]
		r.Subresources = subs[r.GVR]
		sort.Strings(r.Subresources)
		out.byGVR[r.GVR] = i
		gvk := r.GVR.GroupVersion().WithKind(r.Kind)
		if _, dup := out.byGVK[gvk]; !dup {
			out.byGVK[gvk] = i
		}
	}
	return out
}

// Resource returns the resource type gvr.
func (r *DiscoveryResult) Resource(gvr schema.GroupVersionResource) (APIResource, bool) {
	i, ok := r.byGVR[gvr]
	if !ok {
		return APIResource{}, false
	}
	return r.Resources[i], true
}

// ForKind returns the resource type of a kind.
func (r *DiscoveryResult) ForKind(gvk schema.GroupVersionKind) (APIResource, bool) {
	i, ok := r.byGVK[gvk]
	if !ok {
		return APIResource{}, false
	}
	return r.Resources[i], true
}

// Resolve returns the resource type gvr, refreshing the cache once (rate
// limited) when it is unknown (a CRD installed recently).
func (d *Discovery) Resolve(ctx context.Context, clusterID uuid.UUID, gvr schema.GroupVersionResource) (APIResource, error) {
	r, err := d.Get(ctx, clusterID, false)
	if err != nil {
		return APIResource{}, err
	}
	if res, ok := r.Resource(gvr); ok {
		return res, nil
	}
	if r, err = d.Get(ctx, clusterID, true); err != nil {
		return APIResource{}, err
	}
	if res, ok := r.Resource(gvr); ok {
		return res, nil
	}
	return APIResource{}, fmt.Errorf("%w: %s", ErrUnknownResource, gvr.String())
}

// ResolveKind maps apiVersion/kind (YAML documents) to the resource type.
func (d *Discovery) ResolveKind(ctx context.Context, clusterID uuid.UUID, gvk schema.GroupVersionKind) (APIResource, error) {
	r, err := d.Get(ctx, clusterID, false)
	if err != nil {
		return APIResource{}, err
	}
	if res, ok := r.ForKind(gvk); ok {
		return res, nil
	}
	if r, err = d.Get(ctx, clusterID, true); err != nil {
		return APIResource{}, err
	}
	if res, ok := r.ForKind(gvk); ok {
		return res, nil
	}
	return APIResource{}, fmt.Errorf("%w: %s", ErrUnknownKind, gvk.String())
}
