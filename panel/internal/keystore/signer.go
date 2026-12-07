package keystore

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const signingKeyName = "action-signing-key-v1"

// Signer signs actions sent to agents.
type Signer struct {
	priv  ed25519.PrivateKey
	keyID string
}

// LoadSigner loads or creates the action signing key.
func LoadSigner(ctx context.Context, s *Store) (*Signer, error) {
	seed, err := s.GetOrCreate(ctx, signingKeyName, func() ([]byte, error) {
		seed := make([]byte, ed25519.SeedSize)
		_, err := rand.Read(seed)
		return seed, err
	})
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid signing key seed")
	}
	return NewSigner(ed25519.NewKeyFromSeed(seed)), nil
}

// NewSigner wraps an existing key.
func NewSigner(priv ed25519.PrivateKey) *Signer {
	pub := priv.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	return &Signer{priv: priv, keyID: hex.EncodeToString(sum[:8])}
}

// PublicKeys returns the keys agents must trust.
func (s *Signer) PublicKeys() []*agentv1.SigningKey {
	return []*agentv1.SigningKey{{KeyId: s.keyID, PublicKey: s.priv.Public().(ed25519.PublicKey)}}
}

// Sign signs an action envelope.
func (s *Signer) Sign(env *agentv1.ActionEnvelope) (*agentv1.SignedAction, error) {
	return security.SignAction(s.priv, s.keyID, env)
}

// SignKeySet signs the current public keys for one agent. Agents only accept a
// key set signed by a key they already trust (SECURITY.md 4.2), so a party that
// controls only the TLS channel cannot install its own signing key.
func (s *Signer) SignKeySet(agentID string, issuedAt time.Time) (*agentv1.SignedKeySet, error) {
	return security.SignKeySet(s.priv, s.keyID, &agentv1.SigningKeySet{
		AgentId:  agentID,
		IssuedAt: timestamppb.New(issuedAt),
		Keys:     s.PublicKeys(),
	})
}
