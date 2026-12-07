package rbac

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/kubernetes"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

// AuditAction of a reconciliation that changed (or tried to change) a cluster.
const AuditAction = "k8s.rbac.reconcile"

// JobKind is the periodic drift correction job (kubernetes.rbac_reconcile_interval).
const JobKind = "k8s.rbac_reconcile"

// ErrReadonlyCluster is returned for clusters imported read-only (RBAC not managed).
var ErrReadonlyCluster = errors.New("the cluster is imported read-only; RBAC is not managed")

// ConfigFactory provides client configs through the tunnel (*tunnel.Factory).
type ConfigFactory interface {
	TransportClient(clusterID uuid.UUID, background bool, actor string) (kubernetes.Interface, error)
}

// FactoryClients adapts *tunnel.Factory.
type FactoryClients struct{ Factory *tunnel.Factory }

// TransportClient implements ConfigFactory: background clients read with the
// agent's own read-only rights, others write as the RBAC manager on behalf
// of actor (a ZenitDeck username, "" for the panel itself).
func (f FactoryClients) TransportClient(clusterID uuid.UUID, background bool, actor string) (kubernetes.Interface, error) {
	if background {
		return kubernetes.NewForConfig(f.Factory.BackgroundConfig(clusterID))
	}
	cfg, err := f.Factory.RBACManagerConfig(clusterID, actor)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

// Actor is who triggered a reconciliation (audit).
type Actor struct {
	UserID   uuid.NullUUID
	Username string // "" = system (job)
	IP       string
}

// Service loads the overrides and reconciles clusters.
type Service struct {
	pool    *pgxpool.Pool
	clients ConfigFactory
	audit   *audit.Logger
	log     *slog.Logger
	// Timeout of one cluster reconciliation.
	Timeout time.Duration
}

// NewService returns the service.
func NewService(pool *pgxpool.Pool, clients ConfigFactory, al *audit.Logger, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, clients: clients, audit: al, log: log, Timeout: time.Minute}
}

// FromRow converts a stored override.
func FromRow(r sqlc.K8sRoleBinding) Binding {
	b := Binding{ID: r.ID, SubjectKind: r.SubjectKind, Subject: r.Subject, ClusterRole: r.K8sClusterRole}
	if r.Namespace.Valid {
		b.Namespace = r.Namespace.String
	}
	return b
}

// Overrides loads the overrides of a cluster.
func Overrides(ctx context.Context, q *sqlc.Queries, clusterID uuid.UUID) ([]Binding, error) {
	rows, err := q.ListK8sRoleBindings(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	out := make([]Binding, 0, len(rows))
	for _, r := range rows {
		out = append(out, FromRow(r))
	}
	return out, nil
}

// Drift returns the differences without changing the cluster.
func (s *Service) Drift(ctx context.Context, clusterID uuid.UUID) ([]Change, error) {
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	d, err := s.desired(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	c, err := s.clients.TransportClient(clusterID, true, "")
	if err != nil {
		return nil, err
	}
	return Reconcile(ctx, c, d, false)
}

func (s *Service) desired(ctx context.Context, clusterID uuid.UUID) (Desired, error) {
	q := sqlc.New(s.pool)
	cl, err := q.GetK8sCluster(ctx, clusterID)
	if err != nil {
		return Desired{}, err
	}
	if cl.AgentMode != "full" {
		return Desired{}, ErrReadonlyCluster
	}
	ov, err := Overrides(ctx, q, clusterID)
	if err != nil {
		return Desired{}, err
	}
	return DesiredState(ov)
}

// Reconcile corrects the drift of a cluster and audits the changes (only
// when there were any, or when it failed).
func (s *Service) Reconcile(ctx context.Context, clusterID uuid.UUID, actor Actor) ([]Change, error) {
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	d, err := s.desired(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	c, err := s.clients.TransportClient(clusterID, false, actor.Username)
	if err != nil {
		return nil, err
	}
	changes, rerr := Reconcile(ctx, c, d, true)
	if len(changes) == 0 && rerr == nil {
		return nil, nil
	}
	list := make([]string, 0, len(changes))
	for i, ch := range changes {
		if i == 50 {
			list = append(list, fmt.Sprintf("... %d more", len(changes)-50))
			break
		}
		list = append(list, ch.String())
	}
	e := audit.Entry{ActorUserID: actor.UserID, Actor: actor.Username, IP: actor.IP, Action: AuditAction,
		TargetKind: "k8s_cluster", TargetID: clusterID.String(),
		Details: map[string]any{"changes": list, "count": len(changes)}, Result: audit.ResultOK}
	if e.Actor == "" {
		e.Actor = "system"
	}
	if rerr != nil {
		e.Result, e.Error = audit.ResultError, rerr.Error()
	}
	if s.audit != nil {
		if err := s.audit.Write(context.WithoutCancel(ctx), e); err != nil {
			s.log.Error("audit write failed", "action", AuditAction, "err", err)
		}
	}
	return changes, rerr
}

// ReconcileAll reconciles every online cluster imported in mode full (job
// k8s.rbac_reconcile). Errors of single clusters are logged and joined.
func (s *Service) ReconcileAll(ctx context.Context, connected func(uuid.UUID) bool) error {
	cls, err := sqlc.New(s.pool).ListK8sClusters(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, cl := range cls {
		if cl.AgentMode != "full" || (connected != nil && !connected(cl.ID)) {
			continue
		}
		if _, err := s.Reconcile(ctx, cl.ID, Actor{}); err != nil {
			s.log.Warn("rbac reconcile failed", "cluster", cl.Name, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", cl.Name, err))
		}
	}
	return errors.Join(errs...)
}
