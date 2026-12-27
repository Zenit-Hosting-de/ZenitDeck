package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
)

// Errors of the service.
var (
	ErrClusterNotFound = errors.New("cluster not found")
	// ErrClusterOffline: the cluster agent is not connected.
	ErrClusterOffline = errors.New("cluster agent is not connected")
	// ErrReadonly: the cluster was imported in mode readonly.
	ErrReadonly = errors.New("cluster is imported read-only: changes are not possible")
	// ErrConflict: the node changed concurrently.
	ErrConflict = errors.New("node was changed concurrently, try again")
	// ErrForbidden: Kubernetes RBAC denied the impersonated user.
	ErrForbidden = errors.New("denied by Kubernetes RBAC")
)

// Store is the database access of the service (*sqlc.Queries).
type Store interface {
	GetK8sClusterMode(ctx context.Context, id uuid.UUID) (sqlc.GetK8sClusterModeRow, error)
	ListK8sNodeServers(ctx context.Context, k8sClusterID uuid.UUID) ([]sqlc.ListK8sNodeServersRow, error)
}

var _ Store = (*sqlc.Queries)(nil)

// Deps are the collaborators of the service.
type Deps struct {
	Store   Store
	Clients Clients
	// Metrics reads metrics.k8s.io (nil: no usage).
	Metrics k8smetrics.Getter
	// ClusterConnected reports whether the cluster agent is connected
	// ((*tunnel.Gateway).IsConnected).
	ClusterConnected func(uuid.UUID) bool
	// ServerConnected reports whether a node agent is connected
	// ((*gateway.Gateway).IsConnected; nil: unknown).
	ServerConnected func(uuid.UUID) bool
	Log             *slog.Logger
}

// Service lists and changes the nodes of a cluster.
type Service struct {
	cfg Config
	d   Deps
}

// NewService returns the service.
func NewService(cfg Config, d Deps) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Store == nil || d.Clients == nil || d.ClusterConnected == nil {
		return nil, errors.New("nodes: store, clients and ClusterConnected are required")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{cfg: cfg, d: d}, nil
}

// Config returns the configuration.
func (s *Service) Config() Config { return s.cfg }

// Cluster is the cluster of a request.
type Cluster struct {
	ID       uuid.UUID
	Name     string
	Readonly bool
}

func (s *Service) cluster(ctx context.Context, id uuid.UUID, write bool) (Cluster, error) {
	row, err := s.d.Store.GetK8sClusterMode(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Cluster{}, ErrClusterNotFound
	} else if err != nil {
		return Cluster{}, err
	}
	c := Cluster{ID: row.ID, Name: row.Name, Readonly: row.AgentMode == "readonly"}
	if write && c.Readonly {
		return c, ErrReadonly
	}
	if !s.d.ClusterConnected(id) {
		return c, ErrClusterOffline
	}
	return c, nil
}

func (s *Service) reqCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.cfg.RequestTimeout.Duration)
}

// mapErr translates Kubernetes API errors.
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return ErrNodeNotFound
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %s", ErrForbidden, clip(err.Error(), 300))
	case apierrors.IsConflict(err):
		return ErrConflict
	case apierrors.IsInvalid(err):
		return fmt.Errorf("%w: %s", ErrInvalid, clip(err.Error(), 300))
	}
	return err
}

// List is the node list of a cluster.
type List struct {
	Cluster          Cluster
	Nodes            []NodeView
	MetricsAvailable bool
	MetricsError     string
}

// ListNodes returns all nodes with linked servers and usage using the
// background identity. It is for internal panel callers only; user-facing
// handlers must call ListNodesForUser.
func (s *Service) ListNodes(ctx context.Context, clusterID uuid.UUID) (List, error) {
	cl, err := s.cluster(ctx, clusterID, false)
	if err != nil {
		return List{Cluster: cl}, err
	}
	cs, err := s.d.Clients.Background(clusterID)
	if err != nil {
		return List{}, err
	}
	return s.listNodes(ctx, cl, cs, clusterID, "")
}

// ListNodesForUser returns the nodes a ZenitDeck user is allowed to list in
// Kubernetes RBAC (impersonated as a). Pod counts are omitted when the user
// lacks cluster-wide pod list permission.
func (s *Service) ListNodesForUser(ctx context.Context, clusterID uuid.UUID, a Actor) (List, error) {
	cl, cs, err := s.readUserClient(ctx, clusterID, a)
	if err != nil {
		return List{Cluster: cl}, err
	}
	return s.listNodes(ctx, cl, cs, clusterID, a.Username)
}

func (s *Service) listNodes(ctx context.Context, cl Cluster, cs kubernetes.Interface, clusterID uuid.UUID, user string) (List, error) {
	rctx, cancel := s.reqCtx(ctx)
	defer cancel()
	l, err := cs.CoreV1().Nodes().List(rctx, metav1.ListOptions{Limit: 5000})
	if err != nil {
		return List{}, mapErr(err)
	}
	out := List{Cluster: cl}
	for i := range l.Items {
		out.Nodes = append(out.Nodes, s.cfg.ViewOf(&l.Items[i], false))
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].Name < out.Nodes[j].Name })
	if err := s.linkServers(ctx, clusterID, out.Nodes); err != nil {
		s.d.Log.Warn("k8s nodes: linked servers unavailable", "cluster", clusterID, "err", err)
	}
	out.MetricsAvailable, out.MetricsError = s.addUsage(rctx, clusterID, out.Nodes)
	if counts, err := podCounts(rctx, cs); err == nil {
		for i := range out.Nodes {
			out.Nodes[i].PodCount = counts[out.Nodes[i].Name]
		}
	} else if apierrors.IsForbidden(err) && user != "" {
		s.d.Log.Debug("k8s nodes: user denied cluster-wide pod list", "cluster", clusterID, "user", user)
	}
	return out, nil
}

// podCounts counts the non-finished pods per node (one list call, only the
// metadata needed).
func podCounts(ctx context.Context, cs kubernetes.Interface) (map[string]int, error) {
	l, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "status.phase!=Succeeded,status.phase!=Failed", Limit: 50000})
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for i := range l.Items {
		if p := &l.Items[i]; p.Spec.NodeName != "" && !finished(p) {
			out[p.Spec.NodeName]++
		}
	}
	return out, nil
}

func (s *Service) linkServers(ctx context.Context, clusterID uuid.UUID, ns []NodeView) error {
	rows, err := s.d.Store.ListK8sNodeServers(ctx, clusterID)
	if err != nil {
		return err
	}
	by := map[string]sqlc.ListK8sNodeServersRow{}
	for _, r := range rows {
		by[r.NodeName] = r
	}
	for i := range ns {
		r, ok := by[ns[i].Name]
		if !ok {
			continue
		}
		ls := &LinkedServer{ServerID: r.ServerID, ServerName: r.ServerName, Role: r.Role, Status: r.Status, LastSeenAt: r.LastSeenAt,
			HasMetrics: r.HasMetrics}
		if s.d.ServerConnected != nil {
			ls.AgentConnected = s.d.ServerConnected(r.ServerID)
		}
		if r.HasMetrics {
			ls.MetricsTime, ls.CPUPercent, ls.Load1, ls.DiskUsedPctMax = r.MetricsTime, r.Cpu, r.Load1, r.DiskUsedPercentMax
			if r.MemTotal > 0 {
				ls.MemoryPercent = float64(r.MemUsed) * 100 / float64(r.MemTotal)
			}
		}
		ns[i].Server = ls
	}
	return nil
}

func (s *Service) addUsage(ctx context.Context, clusterID uuid.UUID, ns []NodeView) (bool, string) {
	if s.d.Metrics == nil {
		return false, "metrics are not configured"
	}
	usage, err := k8smetrics.Nodes(ctx, s.d.Metrics, clusterID)
	if err != nil {
		return false, clip(err.Error(), 300)
	}
	for i := range ns {
		if u, ok := usage[ns[i].Name]; ok {
			ns[i].WithUsage(u)
		}
	}
	return true, ""
}

// Detail is a node with its pods.
type Detail struct {
	Cluster Cluster
	Node    NodeView
	Pods    []PodView
}

// GetNode returns a node with its pods using the background identity. It is
// for internal panel callers only; user-facing handlers must call
// GetNodeForUser.
func (s *Service) GetNode(ctx context.Context, clusterID uuid.UUID, name string) (Detail, error) {
	if err := ValidateNodeName(name); err != nil {
		return Detail{}, err
	}
	cl, err := s.cluster(ctx, clusterID, false)
	if err != nil {
		return Detail{Cluster: cl}, err
	}
	cs, err := s.d.Clients.Background(clusterID)
	if err != nil {
		return Detail{}, err
	}
	return s.getNode(ctx, cl, cs, clusterID, name, "")
}

// GetNodeForUser returns a node (including annotations) and its pods as a
// ZenitDeck user (impersonated as a). If the user may read the node but lacks
// cluster-wide pod list permission, pods are omitted rather than read with the
// background identity.
func (s *Service) GetNodeForUser(ctx context.Context, clusterID uuid.UUID, a Actor, name string) (Detail, error) {
	if err := ValidateNodeName(name); err != nil {
		return Detail{}, err
	}
	cl, cs, err := s.readUserClient(ctx, clusterID, a)
	if err != nil {
		return Detail{Cluster: cl}, err
	}
	return s.getNode(ctx, cl, cs, clusterID, name, a.Username)
}

func (s *Service) getNode(ctx context.Context, cl Cluster, cs kubernetes.Interface, clusterID uuid.UUID, name, user string) (Detail, error) {
	rctx, cancel := s.reqCtx(ctx)
	defer cancel()
	n, err := cs.CoreV1().Nodes().Get(rctx, name, metav1.GetOptions{})
	if err != nil {
		return Detail{}, mapErr(err)
	}
	d := Detail{Cluster: cl, Node: s.cfg.ViewOf(n, true)}
	views := []NodeView{d.Node}
	_ = s.linkServers(ctx, clusterID, views)
	s.addUsage(rctx, clusterID, views)
	d.Node = views[0]
	pods, err := NodePods(rctx, cs, name, s.cfg.MaxPods)
	if err != nil {
		if user != "" && apierrors.IsForbidden(err) {
			s.d.Log.Debug("k8s nodes: user denied pod list on node", "cluster", clusterID, "node", name, "user", user)
			return d, nil
		}
		return Detail{}, mapErr(err)
	}
	for i := range pods {
		d.Pods = append(d.Pods, PodViewOf(&pods[i]))
		if !finished(&pods[i]) {
			d.Node.PodCount++
		}
	}
	return d, nil
}

// readUserClient checks the cluster for reads and returns the impersonated client.
func (s *Service) readUserClient(ctx context.Context, clusterID uuid.UUID, a Actor) (Cluster, kubernetes.Interface, error) {
	if a.Username == "" || a.Role == "" {
		return Cluster{}, nil, fmt.Errorf("%w: missing user identity", ErrForbidden)
	}
	cl, err := s.cluster(ctx, clusterID, false)
	if err != nil {
		return cl, nil, err
	}
	cs, err := s.d.Clients.ForUser(clusterID, a)
	if err != nil {
		return cl, nil, err
	}
	return cl, cs, nil
}

// userClient checks the cluster for writes and returns the impersonated client.
func (s *Service) userClient(ctx context.Context, clusterID uuid.UUID, a Actor) (Cluster, kubernetes.Interface, error) {
	cl, err := s.cluster(ctx, clusterID, true)
	if err != nil {
		return cl, nil, err
	}
	cs, err := s.d.Clients.ForUser(clusterID, a)
	if err != nil {
		return cl, nil, err
	}
	return cl, cs, nil
}

// SetSchedulable cordons (unschedulable=true) or uncordons a node as a.
func (s *Service) SetSchedulable(ctx context.Context, clusterID uuid.UUID, a Actor, name string, unschedulable bool) (NodeView, error) {
	if err := ValidateNodeName(name); err != nil {
		return NodeView{}, err
	}
	_, cs, err := s.userClient(ctx, clusterID, a)
	if err != nil {
		return NodeView{}, err
	}
	rctx, cancel := s.reqCtx(ctx)
	defer cancel()
	n, err := SetUnschedulable(rctx, cs, name, unschedulable)
	if err != nil {
		if errors.Is(err, ErrNodeNotFound) {
			return NodeView{}, err
		}
		return NodeView{}, mapErr(err)
	}
	return s.cfg.ViewOf(n, false), nil
}

// SetLabels merges label changes into a node as a.
func (s *Service) SetLabels(ctx context.Context, clusterID uuid.UUID, a Actor, name string, ch LabelChange) (NodeView, error) {
	if err := ValidateNodeName(name); err != nil {
		return NodeView{}, err
	}
	_, cs, err := s.userClient(ctx, clusterID, a)
	if err != nil {
		return NodeView{}, err
	}
	labels := map[string]any{}
	for k, v := range ch.Set {
		labels[k] = v
	}
	for _, k := range ch.Remove {
		labels[k] = nil
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": labels}})
	if err != nil {
		return NodeView{}, err
	}
	rctx, cancel := s.reqCtx(ctx)
	defer cancel()
	n, err := cs.CoreV1().Nodes().Patch(rctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return NodeView{}, mapErr(err)
	}
	return s.cfg.ViewOf(n, false), nil
}

// SetTaints replaces the user taints of a node as a (optimistic concurrency
// with the resourceVersion read; protected taints are kept).
func (s *Service) SetTaints(ctx context.Context, clusterID uuid.UUID, a Actor, name string, desired []corev1.Taint) (NodeView, error) {
	if err := ValidateNodeName(name); err != nil {
		return NodeView{}, err
	}
	_, cs, err := s.userClient(ctx, clusterID, a)
	if err != nil {
		return NodeView{}, err
	}
	rctx, cancel := s.reqCtx(ctx)
	defer cancel()
	n, err := cs.CoreV1().Nodes().Get(rctx, name, metav1.GetOptions{})
	if err != nil {
		return NodeView{}, mapErr(err)
	}
	n.Spec.Taints = s.cfg.MergeTaints(n.Spec.Taints, desired)
	upd, err := cs.CoreV1().Nodes().Update(rctx, n, metav1.UpdateOptions{})
	if err != nil {
		return NodeView{}, mapErr(err)
	}
	return s.cfg.ViewOf(upd, false), nil
}
