package keystore

import (
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// SignTunnelHeader signs a Kubernetes tunnel header (ARCHITECTURE.md 5.1)
// with the active action signing key. The signature is domain separated
// (security.SignTunnelHeader), so it can never be replayed as an action.
// Cluster agents learn the key over the same signed key sets as node agents.
func (s *Signer) SignTunnelHeader(h *clusteragentv1.TunnelHeader) (*clusteragentv1.SignedTunnelHeader, error) {
	if s == nil {
		return nil, errors.New("signer has no active key")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.active == nil {
		return nil, errors.New("signer has no active key")
	}
	return security.SignTunnelHeader(s.active.priv, s.active.id, h)
}
