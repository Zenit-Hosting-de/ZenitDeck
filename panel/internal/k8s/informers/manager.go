package informers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// Errors of the Manager.
var (
	ErrSecretsNotCached  = errors.New("secrets are never cached; read them on demand")
	ErrTooManyInformers  = errors.New("too many resource types watched in this cluster")
	ErrTooManyWatchers   = errors.New("too many open watches")
	ErrNotSynced         = errors.New("the object cache did not sync in time")
	ErrSlowSubscriber    = errors.New("watch too slow, events were dropped; reconnect")
	ErrClusterStopped    = errors.New("the object cache of the cluster was stopped")
	ErrManagerStopped    = errors.New("the object cache is shutting down")
	ErrSubscriptionEnded = errors.New("subscription closed")
)

// EventType is the kind of change of a watched object.
type EventType int

// Event types.
const (
	Added EventType = iota + 1
	Modified
	Deleted
)

func (t EventType) String() string {
	switch t {
	case Added:
		return "ADDED"
	case Modified:
		return "MODIFIED"
	case Deleted:
		return "DELETED"
	}
	return "UNKNOWN"
}

// Event is a change of a cached object. Object belongs to the cache and must
// not be modified.
type Event struct {
	Type   EventType
	Object *unstructured.Unstructured
}

// Filter selects objects of a subscription or listing.
type Filter struct {
	// Namespace empty: all namespaces.
	Namespace string
	// Selector nil: everything.
	Selector labels.Selector
}

func (f Filter) match(o *unstructured.Unstructured) bool {
	if f.Namespace != "" && o.GetNamespace() != f.Namespace {
		return false
	}
	return f.Selector == nil || f.Selector.Empty() || f.Selector.Matches(labels.Set(o.GetLabels()))
}

const (
	deletedClusterTTL  = time.Hour
	maxDeletedClusters = 10000
)

// Manager runs the per-cluster informers. Create it with NewManager and run
// Run in a goroutine (idle teardown, shutdown).
type Manager struct {
	cfg      Config
	clients  BackgroundClients
	log      *slog.Logger
	now      func() time.Time
	alwaysOn []schema.GroupVersionResource

	mu              sync.Mutex
	clusters        map[uuid.UUID]*clusterEntry
	deletedClusters map[uuid.UUID]time.Time
	discovery       *Discovery
	access          *AccessChecker
	subscribers     int
	stopped         bool
}

type clusterEntry struct {
	id        uuid.UUID
	dyn       dynamic.Interface
	informers map[schema.GroupVersionResource]*informerEntry
}

type informerEntry struct {
	cluster uuid.UUID
	gvr     schema.GroupVersionResource
	inf     cache.SharedIndexInformer
	stop    chan struct{}
	always  bool
	// refs and idleSince are guarded by Manager.mu.
	refs      int
	idleSince time.Time

	mu      sync.Mutex // guards subs; lock order Manager.mu -> informerEntry.mu
	subs    map[*Subscription]struct{}
	stopped bool
}

// NewManager validates cfg and returns a manager.
func NewManager(cfg Config, clients BackgroundClients, log *slog.Logger) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if clients == nil {
		return nil, errors.New("informers: clients are required")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m := &Manager{cfg: cfg, clients: clients, log: log, now: time.Now,
		clusters: map[uuid.UUID]*clusterEntry{}, deletedClusters: map[uuid.UUID]time.Time{}}
	for _, g := range cfg.AlwaysOn {
		m.alwaysOn = append(m.alwaysOn, g.GVR())
	}
	return m, nil
}

// SetDiscovery registers the discovery cache invalidated by StopCluster.
func (m *Manager) SetDiscovery(d *Discovery) {
	m.mu.Lock()
	m.discovery = d
	m.mu.Unlock()
}

// SetAccessChecker registers the RBAC access cache cleared by StopCluster.
func (m *Manager) SetAccessChecker(a *AccessChecker) {
	m.mu.Lock()
	m.access = a
	m.mu.Unlock()
}

// Run sweeps idle informers every SweepInterval until ctx ends, then stops
// every informer and subscription.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.cfg.SweepInterval.Duration)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.Shutdown()
			return
		case <-t.C:
			m.Sweep()
		}
	}
}

// Shutdown stops all informers; subscriptions end with ErrManagerStopped.
// Later calls of Subscribe fail.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = true
	for id, c := range m.clusters {
		for _, e := range c.informers {
			e.shutdown(ErrManagerStopped)
		}
		delete(m.clusters, id)
	}
}

// StartCluster starts the always-on informers of a cluster (idempotent).
// Call it when the cluster agent connects; Subscribe and List start them as
// well.
func (m *Manager) StartCluster(clusterID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return ErrManagerStopped
	}
	if _, deleted := m.deletedClusters[clusterID]; deleted {
		return ErrClusterStopped
	}
	_, err := m.clusterLocked(clusterID)
	return err
}

// StopCluster stops every informer of a cluster (cluster deleted); its
// subscriptions end with ErrClusterStopped. A bounded tombstone prevents
// concurrent StartCluster/List/Subscribe calls from resurrecting the cluster.
func (m *Manager) StopCluster(clusterID uuid.UUID) {
	m.mu.Lock()
	now := m.now()
	m.pruneDeletedLocked(now)
	if len(m.deletedClusters) >= maxDeletedClusters {
		m.evictOldestDeletedLocked()
	}
	m.deletedClusters[clusterID] = now
	if c, ok := m.clusters[clusterID]; ok {
		for _, e := range c.informers {
			e.shutdown(ErrClusterStopped)
		}
		delete(m.clusters, clusterID)
	}
	disc, acc := m.discovery, m.access
	m.mu.Unlock()
	if disc != nil {
		disc.Invalidate(clusterID)
	}
	if acc != nil {
		acc.ForgetCluster(clusterID)
	}
}

func (m *Manager) pruneDeletedLocked(now time.Time) {
	for id, at := range m.deletedClusters {
		if now.Sub(at) >= deletedClusterTTL {
			delete(m.deletedClusters, id)
		}
	}
}

func (m *Manager) evictOldestDeletedLocked() {
	var oldestID uuid.UUID
	var oldestAt time.Time
	first := true
	for id, at := range m.deletedClusters {
		if first || at.Before(oldestAt) {
			oldestID, oldestAt, first = id, at, false
		}
	}
	if !first {
		delete(m.deletedClusters, oldestID)
	}
}

// clusterLocked returns the cluster entry, creating it (and starting the
// always-on informers) on first use. m.mu is held.
func (m *Manager) clusterLocked(clusterID uuid.UUID) (*clusterEntry, error) {
	if c, ok := m.clusters[clusterID]; ok {
		return c, nil
	}
	dyn, err := m.clients.Dynamic(clusterID)
	if err != nil {
		return nil, fmt.Errorf("informers: client for cluster %s: %w", clusterID, err)
	}
	c := &clusterEntry{id: clusterID, dyn: dyn, informers: map[schema.GroupVersionResource]*informerEntry{}}
	m.clusters[clusterID] = c
	for _, gvr := range m.alwaysOn {
		e := m.startInformerLocked(c, gvr)
		e.always = true
	}
	return c, nil
}

// startInformerLocked creates and runs an informer. m.mu is held.
func (m *Manager) startInformerLocked(c *clusterEntry, gvr schema.GroupVersionResource) *informerEntry {
	inf := dynamicinformer.NewFilteredDynamicInformer(c.dyn, gvr, metav1.NamespaceAll, m.cfg.ResyncPeriod.Duration,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}, nil).Informer()
	e := &informerEntry{cluster: c.id, gvr: gvr, inf: inf, stop: make(chan struct{}), subs: map[*Subscription]struct{}{}, idleSince: m.now()}
	log := m.log.With("cluster_id", c.id, "gvr", gvr.String())
	_ = inf.SetTransform(stripForCache)
	_ = inf.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
		log.Debug("informer watch error", "err", err)
	})
	_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(o any) { e.dispatch(Added, o) },
		UpdateFunc: func(_, o any) { e.dispatch(Modified, o) },
		DeleteFunc: func(o any) { e.dispatch(Deleted, o) },
	})
	c.informers[gvr] = e
	go inf.Run(e.stop)
	log.Debug("informer started")
	return e
}

// stripForCache drops managedFields before objects enter the cache (memory).
func stripForCache(o any) (any, error) {
	if u, ok := o.(*unstructured.Unstructured); ok {
		u.SetManagedFields(nil)
	}
	return o, nil
}

func asObject(o any) *unstructured.Unstructured {
	if t, ok := o.(cache.DeletedFinalStateUnknown); ok {
		o = t.Obj
	}
	u, _ := o.(*unstructured.Unstructured)
	return u
}

// dispatch fans an event out to the matching subscribers without blocking;
// a subscriber with a full buffer is dropped (ErrSlowSubscriber).
func (e *informerEntry) dispatch(t EventType, o any) {
	u := asObject(o)
	if u == nil {
		return
	}
	ev := Event{Type: t, Object: u}
	e.mu.Lock()
	defer e.mu.Unlock()
	for s := range e.subs {
		if !s.filter.match(u) {
			continue
		}
		select {
		case s.ch <- ev:
		default:
			delete(e.subs, s)
			s.end(ErrSlowSubscriber)
		}
	}
}

// shutdown stops the informer and ends its subscriptions. Manager.mu is held.
func (e *informerEntry) shutdown(reason error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return
	}
	e.stopped = true
	close(e.stop)
	for s := range e.subs {
		delete(e.subs, s)
		s.end(reason)
	}
}

// acquire returns a running informer for gvr with one more reference.
func (m *Manager) acquire(clusterID uuid.UUID, gvr schema.GroupVersionResource, subscriber bool) (*informerEntry, error) {
	if err := ValidateGVR(gvr); err != nil {
		return nil, err
	}
	if IsSecret(gvr) {
		return nil, ErrSecretsNotCached
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return nil, ErrManagerStopped
	}
	if _, deleted := m.deletedClusters[clusterID]; deleted {
		return nil, ErrClusterStopped
	}
	if subscriber && m.subscribers >= m.cfg.MaxSubscribers {
		return nil, ErrTooManyWatchers
	}
	c, err := m.clusterLocked(clusterID)
	if err != nil {
		return nil, err
	}
	e, ok := c.informers[gvr]
	if !ok {
		if len(c.informers) >= m.cfg.MaxInformersPerCluster {
			return nil, ErrTooManyInformers
		}
		e = m.startInformerLocked(c, gvr)
	}
	e.refs++
	if subscriber {
		m.subscribers++
	}
	return e, nil
}

func (m *Manager) release(e *informerEntry, subscriber bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.refs--
	if e.refs <= 0 {
		e.refs = 0
		e.idleSince = m.now()
	}
	if subscriber {
		m.subscribers--
	}
}

// Sweep stops informers without references that have been idle for
// IdleTimeout (always-on informers excepted). Run calls it periodically.
func (m *Manager) Sweep() {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneDeletedLocked(now)
	for _, c := range m.clusters {
		for gvr, e := range c.informers {
			if e.always || e.refs > 0 || now.Sub(e.idleSince) < m.cfg.IdleTimeout.Duration {
				continue
			}
			e.shutdown(ErrClusterStopped)
			delete(c.informers, gvr)
			m.log.Debug("idle informer stopped", "cluster_id", c.id, "gvr", gvr.String())
		}
	}
}

func (m *Manager) waitSynced(ctx context.Context, e *informerEntry) error {
	if e.inf.HasSynced() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, m.cfg.SyncTimeout.Duration)
	defer cancel()
	stopCh := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-e.stop:
		}
		close(stopCh)
	}()
	if !cache.WaitForCacheSync(stopCh, e.inf.HasSynced) {
		select {
		case <-e.stop:
			return ErrClusterStopped
		default:
		}
		if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return ErrNotSynced
	}
	cancel()
	return nil
}

func (e *informerEntry) snapshotLocked(f Filter) []*unstructured.Unstructured {
	var items []any
	if f.Namespace != "" {
		items, _ = e.inf.GetIndexer().ByIndex(cache.NamespaceIndex, f.Namespace)
	} else {
		items = e.inf.GetStore().List()
	}
	out := make([]*unstructured.Unstructured, 0, len(items))
	for _, it := range items {
		if u := asObject(it); u != nil && f.match(u) {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GetNamespace() != out[j].GetNamespace() {
			return out[i].GetNamespace() < out[j].GetNamespace()
		}
		return out[i].GetName() < out[j].GetName()
	})
	return out
}

// List returns the cached objects of gvr matching f (starting the informer
// if needed and waiting for its initial sync). The caller must have checked
// the user's permission (AccessChecker). Objects must not be modified.
func (m *Manager) List(ctx context.Context, clusterID uuid.UUID, gvr schema.GroupVersionResource, f Filter) ([]*unstructured.Unstructured, error) {
	e, err := m.acquire(clusterID, gvr, false)
	if err != nil {
		return nil, err
	}
	defer m.release(e, false)
	if err := m.waitSynced(ctx, e); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return nil, ErrClusterStopped
	}
	return e.snapshotLocked(f), nil
}

// Subscription is an open watch on the cache.
type Subscription struct {
	// Initial are the objects present when subscribing (sorted by
	// namespace/name); events follow on Events.
	Initial []*unstructured.Unstructured

	m      *Manager
	e      *informerEntry
	filter Filter
	ch     chan Event
	done   chan struct{}
	errMu  sync.Mutex
	err    error
	once   sync.Once
	closed sync.Once
}

// Subscribe starts (or reuses) the informer of gvr in the cluster, waits for
// its initial sync and returns the matching objects plus a stream of
// changes. Delivery is at least once: an object can appear in Initial and
// again as an event. The caller must have checked the user's permission
// (AccessChecker) and must Close the subscription.
func (m *Manager) Subscribe(ctx context.Context, clusterID uuid.UUID, gvr schema.GroupVersionResource, f Filter) (*Subscription, error) {
	e, err := m.acquire(clusterID, gvr, true)
	if err != nil {
		return nil, err
	}
	if err := m.waitSynced(ctx, e); err != nil {
		m.release(e, true)
		return nil, err
	}
	s := &Subscription{m: m, e: e, filter: f, ch: make(chan Event, m.cfg.SubscriberBuffer), done: make(chan struct{})}
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		m.release(e, true)
		return nil, ErrClusterStopped
	}
	// Register before the snapshot: no change between both is lost.
	e.subs[s] = struct{}{}
	s.Initial = e.snapshotLocked(f)
	e.mu.Unlock()
	return s, nil
}

// Events delivers the changes after Initial.
func (s *Subscription) Events() <-chan Event { return s.ch }

// Done is closed when the subscription ended (Err tells why).
func (s *Subscription) Done() <-chan struct{} { return s.done }

// Err returns why the subscription ended (nil while open).
func (s *Subscription) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *Subscription) end(reason error) {
	s.once.Do(func() {
		s.errMu.Lock()
		s.err = reason
		s.errMu.Unlock()
		close(s.done)
	})
}

// Close ends the subscription and releases its reference on the informer.
func (s *Subscription) Close() {
	s.closed.Do(func() {
		s.e.mu.Lock()
		delete(s.e.subs, s)
		s.e.mu.Unlock()
		s.end(ErrSubscriptionEnded)
		s.m.release(s.e, true)
	})
}

// InformerStat describes a running informer.
type InformerStat struct {
	ClusterID   uuid.UUID
	GVR         schema.GroupVersionResource
	AlwaysOn    bool
	Refs        int
	Subscribers int
	Synced      bool
	IdleSince   time.Time
}

// Stats lists the running informers (sorted by cluster and resource).
func (m *Manager) Stats() []InformerStat {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []InformerStat
	for _, c := range m.clusters {
		for gvr, e := range c.informers {
			e.mu.Lock()
			n := len(e.subs)
			e.mu.Unlock()
			st := InformerStat{ClusterID: c.id, GVR: gvr, AlwaysOn: e.always, Refs: e.refs, Subscribers: n, Synced: e.inf.HasSynced()}
			if e.refs == 0 {
				st.IdleSince = e.idleSince
			}
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ClusterID != out[j].ClusterID {
			return out[i].ClusterID.String() < out[j].ClusterID.String()
		}
		return out[i].GVR.String() < out[j].GVR.String()
	})
	return out
}

// Subscribers returns the number of open subscriptions.
func (m *Manager) Subscribers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.subscribers
}
