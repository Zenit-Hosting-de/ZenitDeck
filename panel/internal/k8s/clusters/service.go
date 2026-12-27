package clusters

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Errors.
var (
	ErrNotFound      = errors.New("cluster not found")
	ErrInvalidRole   = errors.New("role must be control-plane, worker or etcd")
	ErrInvalidNode   = errors.New("invalid node name")
	ErrNodeNotFound  = errors.New("node not found in the cluster")
	ErrAlreadyLinked = errors.New("server or node is already linked")
	ErrNotLinked     = errors.New("server is not linked to this cluster")
)

var nodeNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

// NodeLister lists the nodes of a cluster through the tunnel.
type NodeLister interface {
	ListNodes(ctx context.Context, clusterID uuid.UUID) ([]corev1.Node, error)
}

// FactoryNodes lists nodes with the background (read-only) identity.
type FactoryNodes struct{ Factory *tunnel.Factory }

// ListNodes implements NodeLister.
func (f FactoryNodes) ListNodes(ctx context.Context, clusterID uuid.UUID) ([]corev1.Node, error) {
	if f.Factory == nil {
		return nil, errors.New("tunnel factory unavailable")
	}
	cs, err := kubernetes.NewForConfig(f.Factory.BackgroundConfig(clusterID))
	if err != nil {
		return nil, err
	}
	l, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 5000})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// Service is the cluster registry.
type Service struct {
	pool  *pgxpool.Pool
	nodes NodeLister
	// Timeout bounds node listing through the tunnel.
	Timeout time.Duration
}

// NewService returns the service.
func NewService(pool *pgxpool.Pool, nodes NodeLister) *Service {
	return &Service{pool: pool, nodes: nodes, Timeout: 20 * time.Second}
}

// List returns all clusters.
func (s *Service) List(ctx context.Context) ([]sqlc.K8sCluster, error) {
	return sqlc.New(s.pool).ListK8sClusters(ctx)
}

// Detail is a cluster with its memberships and link suggestions.
type Detail struct {
	Cluster     sqlc.K8sCluster
	Memberships []sqlc.ListK8sMembershipsRow
	Suggestions []Suggestion
	// UnlinkedNodes are the nodes without membership and without suggestion.
	UnlinkedNodes []string
	// SuggestionError is set when the nodes could not be read (agent
	// offline, readonly RBAC missing); memberships are still returned.
	SuggestionError string
}

// Get returns a cluster. withSuggestions reads the nodes through the tunnel.
func (s *Service) Get(ctx context.Context, id uuid.UUID, withSuggestions bool) (Detail, error) {
	q := sqlc.New(s.pool)
	cl, err := q.GetK8sCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Detail{}, ErrNotFound
	} else if err != nil {
		return Detail{}, err
	}
	ms, err := q.ListK8sMemberships(ctx, id)
	if err != nil {
		return Detail{}, err
	}
	d := Detail{Cluster: cl, Memberships: ms}
	if withSuggestions && cl.Status != StatusPending && s.nodes != nil {
		sug, unlinked, err := s.suggestions(ctx, q, id, ms)
		if err != nil {
			d.SuggestionError = textutil.Clean(err.Error(), 512)
		}
		d.Suggestions, d.UnlinkedNodes = sug, unlinked
	}
	return d, nil
}

func (s *Service) listNodes(ctx context.Context, id uuid.UUID) ([]corev1.Node, error) {
	if s.nodes == nil {
		return nil, errors.New("node lister unavailable")
	}
	if s.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}
	return s.nodes.ListNodes(ctx, id)
}

func (s *Service) suggestions(ctx context.Context, q *sqlc.Queries, id uuid.UUID, ms []sqlc.ListK8sMembershipsRow) ([]Suggestion, []string, error) {
	items, err := s.listNodes(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("reading nodes: %w", err)
	}
	nodes := make([]Node, 0, len(items))
	for i := range items {
		nodes = append(nodes, NodeFrom(&items[i]))
	}
	rows, err := q.ListServersForNodeLinking(ctx)
	if err != nil {
		return nil, nil, err
	}
	servers := make([]Server, 0, len(rows))
	for _, r := range rows {
		servers = append(servers, ServerFrom(r.ID, r.Name, r.Inventory))
	}
	linked := map[string]bool{}
	for _, m := range ms {
		linked[m.NodeName] = true
	}
	sug := Suggest(nodes, servers, linked)
	suggested := map[string]bool{}
	for _, x := range sug {
		suggested[x.NodeName] = true
	}
	var unlinked []string
	for _, n := range nodes {
		if !linked[n.Name] && !suggested[n.Name] {
			unlinked = append(unlinked, n.Name)
		}
	}
	sort.Strings(unlinked)
	return sug, unlinked, nil
}

// LinkRequest confirms a node-to-server link.
type LinkRequest struct {
	ClusterID uuid.UUID
	ServerID  uuid.UUID
	NodeName  string
	// Role "" takes the role from the node labels.
	Role        string
	ConfirmedBy string
}

// ConfirmLink creates the membership after checking that the node exists
// (read live through the tunnel). q should be bound to the caller's
// transaction (audit).
func (s *Service) ConfirmLink(ctx context.Context, q *sqlc.Queries, r LinkRequest) (sqlc.K8sMembership, error) {
	if !nodeNameRe.MatchString(r.NodeName) {
		return sqlc.K8sMembership{}, ErrInvalidNode
	}
	if r.Role != "" && !ValidRole(r.Role) {
		return sqlc.K8sMembership{}, ErrInvalidRole
	}
	if _, err := q.GetK8sCluster(ctx, r.ClusterID); errors.Is(err, pgx.ErrNoRows) {
		return sqlc.K8sMembership{}, ErrNotFound
	} else if err != nil {
		return sqlc.K8sMembership{}, err
	}
	if _, err := q.GetK8sMembershipByServer(ctx, r.ServerID); err == nil {
		return sqlc.K8sMembership{}, ErrAlreadyLinked
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return sqlc.K8sMembership{}, err
	}
	items, err := s.listNodes(ctx, r.ClusterID)
	if err != nil {
		return sqlc.K8sMembership{}, fmt.Errorf("reading nodes: %w", err)
	}
	var node *corev1.Node
	for i := range items {
		if items[i].Name == r.NodeName {
			node = &items[i]
			break
		}
	}
	if node == nil {
		return sqlc.K8sMembership{}, ErrNodeNotFound
	}
	role := r.Role
	if role == "" {
		role = RoleOf(node.Labels)
	}
	m, err := q.CreateK8sMembership(ctx, sqlc.CreateK8sMembershipParams{ServerID: r.ServerID, K8sClusterID: r.ClusterID,
		Role: role, NodeName: r.NodeName, ConfirmedBy: r.ConfirmedBy})
	if err != nil {
		if isUniqueViolation(err) {
			return sqlc.K8sMembership{}, ErrAlreadyLinked
		}
		return sqlc.K8sMembership{}, err
	}
	return m, nil
}

// Unlink removes a membership (the server becomes standalone in ZenitDeck;
// nothing changes in the cluster).
func (s *Service) Unlink(ctx context.Context, q *sqlc.Queries, clusterID, serverID uuid.UUID) (sqlc.K8sMembership, error) {
	m, err := q.DeleteK8sMembership(ctx, sqlc.DeleteK8sMembershipParams{ServerID: serverID, K8sClusterID: clusterID})
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrNotLinked
	}
	return m, err
}

// Delete removes the cluster from ZenitDeck: the certificates of its agents
// are revoked, then the cluster with agents, memberships, bindings and tokens
// (ON DELETE CASCADE) is deleted. The cluster itself is not changed; the
// caller disconnects the agent after commit and shows CleanupCommand.
func Delete(ctx context.Context, q *sqlc.Queries, id uuid.UUID) (sqlc.K8sCluster, int64, error) {
	n, err := q.RevokeAgentCertsForCluster(ctx, id)
	if err != nil {
		return sqlc.K8sCluster{}, 0, err
	}
	cl, err := q.DeleteK8sCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return cl, 0, ErrNotFound
	}
	return cl, n, err
}

// CleanupCommand removes what the import YAML and the RBAC reconciler
// created in the cluster.
func CleanupCommand() string {
	return "kubectl delete namespace zenitdeck-system --ignore-not-found && " +
		"kubectl delete clusterrolebinding,clusterrole -l app.kubernetes.io/part-of=zenitdeck --ignore-not-found && " +
		"kubectl delete clusterrolebinding,clusterrole -l zenitdeck.io/managed=true --ignore-not-found && " +
		"kubectl delete rolebinding -A -l zenitdeck.io/managed=true --ignore-not-found"
}

func isUniqueViolation(err error) bool {
	type sqlState interface{ SQLState() string }
	var e sqlState
	return errors.As(err, &e) && e.SQLState() == "23505"
}
