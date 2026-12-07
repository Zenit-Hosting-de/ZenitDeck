package security

import (
	"crypto/ed25519"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// tunnelHeaderDomain is prepended to the serialized TunnelHeader before
// signing. It starts with a zero byte (protobuf field number 0 is invalid), so
// a signed tunnel header can never be accepted as a SignedAction payload, and
// an action signature never verifies as a tunnel header signature.
const tunnelHeaderDomain = "\x00zenitdeck.clusteragent.v1.TunnelHeader\x00"

func tunnelSigningInput(payload []byte) []byte {
	msg := make([]byte, 0, len(tunnelHeaderDomain)+len(payload))
	msg = append(msg, tunnelHeaderDomain...)
	return append(msg, payload...)
}

// SignTunnelHeader serializes h deterministically and signs it (with domain
// separation) with priv, one of the panel's action signing keys.
func SignTunnelHeader(priv ed25519.PrivateKey, keyID string, h *clusteragentv1.TunnelHeader) (*clusteragentv1.SignedTunnelHeader, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid ed25519 private key")
	}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(h)
	if err != nil {
		return nil, fmt.Errorf("marshal tunnel header: %w", err)
	}
	return &clusteragentv1.SignedTunnelHeader{
		Payload:   payload,
		Signature: ed25519.Sign(priv, tunnelSigningInput(payload)),
		KeyId:     keyID,
	}, nil
}

// VerifyTunnelHeader checks the signature of a signed tunnel header against
// the trusted keys and returns the decoded header. It does not check cluster,
// agent, stream, time window or nonce; callers must do that.
func (v *Verifier) VerifyTunnelHeader(sh *clusteragentv1.SignedTunnelHeader) (*clusteragentv1.TunnelHeader, error) {
	v.mu.RLock()
	pub, ok := v.keys[sh.GetKeyId()]
	v.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKey, sh.GetKeyId())
	}
	if !ed25519.Verify(pub, tunnelSigningInput(sh.GetPayload()), sh.GetSignature()) {
		return nil, ErrBadSignature
	}
	h := &clusteragentv1.TunnelHeader{}
	if err := proto.Unmarshal(sh.GetPayload(), h); err != nil {
		return nil, fmt.Errorf("decode tunnel header: %w", err)
	}
	return h, nil
}
