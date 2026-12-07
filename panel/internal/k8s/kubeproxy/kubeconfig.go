package kubeproxy

import (
	"errors"
	"net/url"
	"strings"

	"github.com/google/uuid"
	clientcmdv1 "k8s.io/client-go/tools/clientcmd/api/v1"
	"sigs.k8s.io/yaml"
)

// KubeconfigParams describes a generated kubeconfig.
type KubeconfigParams struct {
	// PublicURL is the panel's https base URL (public_url).
	PublicURL   string
	ClusterID   uuid.UUID
	ClusterName string
	Username    string
	Token       string
	// CAData is an optional PEM bundle (kubernetes.kubeconfig_ca_file) for
	// panels whose public certificate is not publicly trusted.
	CAData []byte
}

// ServerURL returns the proxy URL of a cluster.
func ServerURL(publicURL string, clusterID uuid.UUID) string {
	return strings.TrimRight(publicURL, "/") + PathPrefix + clusterID.String()
}

// Kubeconfig renders a kubeconfig for the proxy.
func Kubeconfig(p KubeconfigParams) ([]byte, error) {
	u, err := url.Parse(p.PublicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("kubeconfig: public_url must be an https URL")
	}
	if !ValidTokenFormat(p.Token) || p.ClusterID == uuid.Nil || p.ClusterName == "" || p.Username == "" {
		return nil, errors.New("kubeconfig: incomplete parameters")
	}
	name := "zenitdeck-" + p.ClusterName
	user := name + "-" + p.Username
	cfg := clientcmdv1.Config{
		Kind: "Config", APIVersion: "v1", CurrentContext: name,
		Clusters: []clientcmdv1.NamedCluster{{Name: name, Cluster: clientcmdv1.Cluster{
			Server: ServerURL(p.PublicURL, p.ClusterID), CertificateAuthorityData: p.CAData,
		}}},
		AuthInfos: []clientcmdv1.NamedAuthInfo{{Name: user, AuthInfo: clientcmdv1.AuthInfo{Token: p.Token}}},
		Contexts:  []clientcmdv1.NamedContext{{Name: name, Context: clientcmdv1.Context{Cluster: name, AuthInfo: user}}},
	}
	return yaml.Marshal(cfg)
}
