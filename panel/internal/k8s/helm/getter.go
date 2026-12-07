package helm

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"helm.sh/helm/v3/pkg/action"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

// User is the acting ZenitDeck user, impersonated in Kubernetes as
// "zenitdeck:user:<Name>" with group "zenitdeck:role:<Role>".
type User struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// ActionConfigs builds Helm action configurations for a cluster, namespace
// ("" = all namespaces, for listing) and user.
type ActionConfigs interface {
	For(ctx context.Context, clusterID uuid.UUID, namespace string, user User, log action.DebugLog) (*action.Configuration, error)
}

// UserConfigFactory is the part of *tunnel.Factory used here.
type UserConfigFactory interface {
	UserConfig(clusterID uuid.UUID, username string, roles []string) (*rest.Config, error)
}

var _ UserConfigFactory = (*tunnel.Factory)(nil)

// TunnelConfigs builds configurations whose Kubernetes requests run through
// the cluster tunnel, impersonated as the user (never the background
// identity: reads must be subject to the user's RBAC as well). Releases are
// stored as Secrets (Helm default).
type TunnelConfigs struct {
	Factory UserConfigFactory
}

// For implements ActionConfigs.
func (t TunnelConfigs) For(_ context.Context, clusterID uuid.UUID, namespace string, user User, log action.DebugLog) (*action.Configuration, error) {
	if t.Factory == nil {
		return nil, errors.New("helm: no tunnel factory")
	}
	if namespace != "" {
		if err := ValidateNamespace(namespace); err != nil {
			return nil, err
		}
	}
	rc, err := t.Factory.UserConfig(clusterID, user.Name, []string{user.Role})
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	if log == nil {
		log = func(string, ...any) {}
	}
	g, err := NewRESTClientGetter(rc, namespace)
	if err != nil {
		return nil, err
	}
	cfg := new(action.Configuration)
	if err := cfg.Init(g, namespace, "secret", log); err != nil {
		return nil, err
	}
	return cfg, nil
}

// RESTClientGetter implements genericclioptions.RESTClientGetter for a fixed
// rest.Config (the tunnel configuration) and namespace. Discovery is cached in
// memory for the lifetime of the getter (one operation).
type RESTClientGetter struct {
	config    *rest.Config
	namespace string
	disc      discovery.CachedDiscoveryInterface
	mapper    meta.RESTMapper
}

var _ genericclioptions.RESTClientGetter = (*RESTClientGetter)(nil)

// NewRESTClientGetter returns a getter for cfg.
func NewRESTClientGetter(cfg *rest.Config, namespace string) (*RESTClientGetter, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(rest.CopyConfig(cfg))
	if err != nil {
		return nil, err
	}
	cached := memory.NewMemCacheClient(dc)
	mapper := restmapper.NewShortcutExpander(restmapper.NewDeferredDiscoveryRESTMapper(cached), cached, nil)
	return &RESTClientGetter{config: cfg, namespace: namespace, disc: cached, mapper: mapper}, nil
}

// ToRESTConfig implements genericclioptions.RESTClientGetter.
func (g *RESTClientGetter) ToRESTConfig() (*rest.Config, error) {
	return rest.CopyConfig(g.config), nil
}

// ToDiscoveryClient implements genericclioptions.RESTClientGetter.
func (g *RESTClientGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	return g.disc, nil
}

// ToRESTMapper implements genericclioptions.RESTClientGetter.
func (g *RESTClientGetter) ToRESTMapper() (meta.RESTMapper, error) { return g.mapper, nil }

// ToRawKubeConfigLoader implements genericclioptions.RESTClientGetter. Only
// the namespace and the client configuration are meaningful.
func (g *RESTClientGetter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	return &fixedClientConfig{g: g}
}

type fixedClientConfig struct{ g *RESTClientGetter }

func (c *fixedClientConfig) RawConfig() (clientcmdapi.Config, error) {
	return clientcmdapi.Config{}, nil
}

func (c *fixedClientConfig) ClientConfig() (*rest.Config, error) { return c.g.ToRESTConfig() }

func (c *fixedClientConfig) Namespace() (string, bool, error) {
	if c.g.namespace == "" {
		return "default", false, nil
	}
	return c.g.namespace, true, nil
}

func (c *fixedClientConfig) ConfigAccess() clientcmd.ConfigAccess { return nil }
