package security

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ErrUnknownKey is returned when a signed action references a key id the verifier does not know.
var ErrUnknownKey = errors.New("unknown signing key")

// ErrBadSignature is returned when the signature does not match the payload.
var ErrBadSignature = errors.New("invalid signature")

// SignAction serializes env deterministically and signs it with priv.
func SignAction(priv ed25519.PrivateKey, keyID string, env *agentv1.ActionEnvelope) (*agentv1.SignedAction, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid ed25519 private key")
	}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("marshal action: %w", err)
	}
	return &agentv1.SignedAction{
		Payload:   payload,
		Signature: ed25519.Sign(priv, payload),
		KeyId:     keyID,
	}, nil
}

// Verifier checks signatures of actions against a set of trusted public keys.
// It is safe for concurrent use.
type Verifier struct {
	mu   sync.RWMutex
	keys map[string]ed25519.PublicKey
}

// NewVerifier returns a verifier trusting the given keys.
func NewVerifier(keys []*agentv1.SigningKey) (*Verifier, error) {
	v := &Verifier{}
	if err := v.SetKeys(keys); err != nil {
		return nil, err
	}
	return v, nil
}

// SetKeys replaces the set of trusted keys.
func (v *Verifier) SetKeys(keys []*agentv1.SigningKey) error {
	m := make(map[string]ed25519.PublicKey, len(keys))
	for _, k := range keys {
		if k.GetKeyId() == "" {
			return errors.New("signing key without id")
		}
		if len(k.GetPublicKey()) != ed25519.PublicKeySize {
			return fmt.Errorf("signing key %q: invalid length %d", k.GetKeyId(), len(k.GetPublicKey()))
		}
		m[k.GetKeyId()] = ed25519.PublicKey(append([]byte(nil), k.GetPublicKey()...))
	}
	v.mu.Lock()
	v.keys = m
	v.mu.Unlock()
	return nil
}

// Verify checks the signature and returns the decoded envelope.
// It does not check target, time window or nonce; callers must do that.
func (v *Verifier) Verify(sa *agentv1.SignedAction) (*agentv1.ActionEnvelope, error) {
	v.mu.RLock()
	pub, ok := v.keys[sa.GetKeyId()]
	v.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKey, sa.GetKeyId())
	}
	if !ed25519.Verify(pub, sa.GetPayload(), sa.GetSignature()) {
		return nil, ErrBadSignature
	}
	env := &agentv1.ActionEnvelope{}
	if err := proto.Unmarshal(sa.GetPayload(), env); err != nil {
		return nil, fmt.Errorf("decode action: %w", err)
	}
	return env, nil
}
