package nodes

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"k8s.io/client-go/kubernetes"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

// Actor is the ZenitDeck user a change is impersonated as.
type Actor struct {
	Username string
	// Role is the ZenitDeck role (admin, operator, readonly).
	Role string
}

// Clients builds Kubernetes clients for a cluster.
type Clients interface {
	// Background is the panel's read-only identity (no impersonation).
	Background(clusterID uuid.UUID) (kubernetes.Interface, error)
	// ForUser impersonates the acting user (every write).
	ForUser(clusterID uuid.UUID, a Actor) (kubernetes.Interface, error)
}

// TunnelClients implements Clients with a tunnel factory.
type TunnelClients struct{ Factory *tunnel.Factory }

// Background implements Clients.
func (t TunnelClients) Background(clusterID uuid.UUID) (kubernetes.Interface, error) {
	return kubernetes.NewForConfig(t.Factory.BackgroundConfig(clusterID))
}

// ForUser implements Clients.
func (t TunnelClients) ForUser(clusterID uuid.UUID, a Actor) (kubernetes.Interface, error) {
	cfg, err := t.Factory.UserConfig(clusterID, a.Username, []string{a.Role})
	if err != nil {
		return nil, fmt.Errorf("impersonation: %w", err)
	}
	return kubernetes.NewForConfig(cfg)
}

// ErrActorDisabled is returned when the acting user of a job no longer exists
// or is disabled.
var ErrActorDisabled = errors.New("the acting user no longer exists or is disabled")

// UserResolver returns the current role of a ZenitDeck user (jobs resolve
// the role when they run, so a revoked role takes effect).
type UserResolver interface {
	ResolveActor(ctx context.Context, username string) (Actor, error)
}

// DBUsers resolves users with sqlc (users.role, users.disabled).
type DBUsers struct{ Q *sqlc.Queries }

// ResolveActor implements UserResolver.
func (d DBUsers) ResolveActor(ctx context.Context, username string) (Actor, error) {
	u, err := d.Q.GetUserByUsernameForK8s(ctx, username)
	if errors.Is(err, pgx.ErrNoRows) {
		return Actor{}, ErrActorDisabled
	}
	if err != nil {
		return Actor{}, err
	}
	if u.Disabled {
		return Actor{}, ErrActorDisabled
	}
	return Actor{Username: u.Username, Role: u.Role}, nil
}
