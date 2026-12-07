package keystore

import (
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// SignTunnelHeader signs a Kubernetes tunnel header (ARCHITECTURE.md 5.1)
// with the active action signing key. The signature is domain separated
// (security.SignTunnelHeader), so it can never be replayed as an action.
// Cluster agents learn the key over the same signed key sets as node agents.
func (s *Signer) SignTunnelHeader(h *clusteragentv1.TunnelHeader) (*clusteragentv1.SignedTunnelHeader, error) {
	s.mu.RLock()
	k := s.active
	s.mu.RUnlock()
	return security.SignTunnelHeader(k.priv, k.id, h)
}
