package clusterpluginsapi

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// ErrClusterNotFound is returned by ClusterLoader for unknown clusters.
var ErrClusterNotFound = errors.New("cluster not found")

// ClusterLoader loads a logical cluster with its members and their facts.
type ClusterLoader interface {
	LoadCluster(ctx context.Context, id uuid.UUID) (clustertypes.Cluster, error)
}

// Queries is the subset of *sqlc.Queries used by DBLoader.
type Queries interface {
	GetLogicalCluster(ctx context.Context, id uuid.UUID) (sqlc.LogicalCluster, error)
	ListClusterMembers(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ListClusterMembersRow, error)
}

// Connections reports agent connections (*gateway.Gateway).
type Connections interface {
	IsConnected(agentID uuid.UUID) bool
}

// DBLoader implements ClusterLoader with the panel database and the gateway.
type DBLoader struct {
	Q      Queries
	Agents Connections
	// Now is replaceable in tests (default time.Now).
	Now func() time.Time
}

// LoadCluster implements ClusterLoader.
func (l DBLoader) LoadCluster(ctx context.Context, id uuid.UUID) (clustertypes.Cluster, error) {
	c, err := l.Q.GetLogicalCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return clustertypes.Cluster{}, ErrClusterNotFound
	}
	if err != nil {
		return clustertypes.Cluster{}, err
	}
	rows, err := l.Q.ListClusterMembers(ctx, id)
	if err != nil {
		return clustertypes.Cluster{}, err
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	out := clustertypes.Cluster{ID: c.ID.String(), Name: c.Name, Type: c.Type, Config: c.Config}
	for _, m := range rows {
		out.Members = append(out.Members, clustertypes.Member{ServerID: m.ServerID.String(), Roles: m.Roles,
			Facts: clustertypes.ServerFacts{Name: m.ServerName, Online: l.Agents.IsConnected(m.ServerID),
				InMaintenance: m.MaintenanceUntil != nil && m.MaintenanceUntil.After(now())}})
	}
	return out, nil
}
