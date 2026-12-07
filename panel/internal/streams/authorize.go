package streams

import (
	"crypto/rand"
	"errors"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// EnvelopeSigner signs action envelopes (keystore.Signer implements it).
type EnvelopeSigner interface {
	Sign(env *agentv1.ActionEnvelope) (*agentv1.SignedAction, error)
}

// Authorization describes the signed action that authorizes a data stream
// (OpenStream.authorization, docs/ARCHITECTURE.md 3.5).
type Authorization struct {
	AgentID     uuid.UUID
	RequestedBy string
	AuditID     string
	// TTL is the validity of the action (SECURITY.md 4.2: at most 60 s).
	TTL time.Duration
	// Set assigns the action, e.g. ActionEnvelope_JournalFollow.
	Set func(*agentv1.ActionEnvelope)
}

// MaxAuthorizationTTL is the longest validity accepted for stream authorizations.
const MaxAuthorizationTTL = 60 * time.Second

// Authorize builds and signs the envelope like gateway.Execute does and returns
// the signed action together with its action id (OpenRequest.ActionID).
func Authorize(signer EnvelopeSigner, a Authorization, now time.Time) (*agentv1.SignedAction, string, error) {
	if a.AgentID == uuid.Nil || a.Set == nil {
		return nil, "", errors.New("streams: incomplete authorization")
	}
	if a.TTL <= 0 || a.TTL > MaxAuthorizationTTL {
		a.TTL = MaxAuthorizationTTL
	}
	actionID, err := uuid.NewV7()
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", err
	}
	env := &agentv1.ActionEnvelope{
		ActionId:    actionID.String(),
		AgentId:     a.AgentID.String(),
		IssuedAt:    timestamppb.New(now),
		ExpiresAt:   timestamppb.New(now.Add(a.TTL)),
		Nonce:       nonce,
		RequestedBy: a.RequestedBy,
		AuditId:     a.AuditID,
	}
	a.Set(env)
	if env.Action == nil {
		return nil, "", errors.New("streams: no action set")
	}
	signed, err := signer.Sign(env)
	if err != nil {
		return nil, "", err
	}
	return signed, env.ActionId, nil
}
