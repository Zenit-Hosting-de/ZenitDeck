package informers

import (
	"github.com/google/uuid"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

// BackgroundClients builds the read-only clients of the cache (informers,
// discovery). They use the cluster agent's ServiceAccount without
// impersonation and can never write.
type BackgroundClients interface {
	Dynamic(clusterID uuid.UUID) (dynamic.Interface, error)
	Discovery(clusterID uuid.UUID) (discovery.DiscoveryInterface, error)
}

// UserClients builds clients impersonating a ZenitDeck user (Kubernetes
// RBAC of "zenitdeck:user:<username>" / "zenitdeck:role:<role>" decides).
type UserClients interface {
	UserKube(clusterID uuid.UUID, u User) (kubernetes.Interface, error)
	UserDynamic(clusterID uuid.UUID, u User) (dynamic.Interface, error)
	UserREST(clusterID uuid.UUID, u User) (*rest.Config, error)
}

// User is the acting ZenitDeck user.
type User struct {
	Name  string
	Roles []string
}

// TunnelClients implements BackgroundClients and UserClients with the
// tunnel factory.
type TunnelClients struct{ Factory *tunnel.Factory }

var (
	_ BackgroundClients = TunnelClients{}
	_ UserClients       = TunnelClients{}
)

// Dynamic implements BackgroundClients.
func (t TunnelClients) Dynamic(clusterID uuid.UUID) (dynamic.Interface, error) {
	return dynamic.NewForConfig(t.Factory.BackgroundConfig(clusterID))
}

// Discovery implements BackgroundClients.
func (t TunnelClients) Discovery(clusterID uuid.UUID) (discovery.DiscoveryInterface, error) {
	return discovery.NewDiscoveryClientForConfig(t.Factory.BackgroundConfig(clusterID))
}

// UserREST implements UserClients.
func (t TunnelClients) UserREST(clusterID uuid.UUID, u User) (*rest.Config, error) {
	return t.Factory.UserConfig(clusterID, u.Name, u.Roles)
}

// UserKube implements UserClients.
func (t TunnelClients) UserKube(clusterID uuid.UUID, u User) (kubernetes.Interface, error) {
	cfg, err := t.UserREST(clusterID, u)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

// UserDynamic implements UserClients.
func (t TunnelClients) UserDynamic(clusterID uuid.UUID, u User) (dynamic.Interface, error) {
	cfg, err := t.UserREST(clusterID, u)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(cfg)
}
