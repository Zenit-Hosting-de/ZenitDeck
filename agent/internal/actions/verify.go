package actions

import (
	"errors"
	"fmt"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/nonce"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Defaults of the verification pipeline (docs/ARCHITECTURE.md 3.4).
const (
	DefaultSkew        = 30 * time.Second
	DefaultMaxLifetime = 10 * time.Minute
	MinNonceLen        = 16
	MaxNonceLen        = 64
)

// Rejection reasons reported to the panel in ActionAck.reason.
const (
	ReasonBadSignature = "invalid signature"
	ReasonUnknownKey   = "unknown signing key"
	ReasonMalformed    = "malformed action"
	ReasonWrongAgent   = "action addressed to a different agent"
	ReasonExpired      = "action expired"
	ReasonNotYetValid  = "action not yet valid"
	ReasonReplay       = "nonce already used"
	ReasonNonceStore   = "nonce cache unavailable"
	ReasonUnsupported  = "unsupported action"
	ReasonPolicy       = "denied by local policy"
	ReasonInvalidParam = "invalid parameters"
)

// RejectError describes why an action was rejected.
type RejectError struct {
	Reason string
	Err    error
}

func (e *RejectError) Error() string {
	if e.Err != nil {
		return e.Reason + ": " + e.Err.Error()
	}
	return e.Reason
}

func (e *RejectError) Unwrap() error { return e.Err }

func reject(reason string, err error) error { return &RejectError{Reason: reason, Err: err} }

// Accepted is an action that passed all checks.
type Accepted struct {
	Envelope *agentv1.ActionEnvelope
	Kind     string
	Handler  Handler
}

// Verifier runs the verification pipeline for incoming signed actions in the
// order mandated by ARCHITECTURE 3.4:
//
//  1. signature valid with a known key_id
//  2. agent_id equals own id
//  3. issued_at - skew <= now <= expires_at + skew (now corrected by the panel clock offset)
//  4. nonce unseen (persistent cache, kept until expires_at + skew)
//  5. allowed by local policy
//  6. parameters valid
type Verifier struct {
	AgentID    string
	Keys       *security.Verifier
	Nonces     *nonce.Cache
	Policy     config.Policy
	Dispatcher *Dispatcher
	// Now returns the corrected agent time; nil uses time.Now.
	Now func() time.Time
	// Skew is the tolerated clock skew; zero uses DefaultSkew.
	Skew time.Duration
	// MaxLifetime bounds expires_at - issued_at; zero uses DefaultMaxLifetime.
	MaxLifetime time.Duration
}

// Verify checks sa and returns the decoded, accepted action or a *RejectError.
// On rejection the envelope may still be returned (if it could be decoded)
// so the caller can reference the action_id in the ActionAck.
func (v *Verifier) Verify(sa *agentv1.SignedAction) (*Accepted, *agentv1.ActionEnvelope, error) {
	if v == nil {
		return nil, nil, reject(ReasonMalformed, errors.New("verifier not configured"))
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	skew := v.Skew
	if skew <= 0 {
		skew = DefaultSkew
	}
	maxLife := v.MaxLifetime
	if maxLife <= 0 {
		maxLife = DefaultMaxLifetime
	}

	// 1. Signature.
	if v.Keys == nil {
		return nil, nil, reject(ReasonUnknownKey, errors.New("signing key verifier not configured"))
	}
	if sa == nil {
		return nil, nil, reject(ReasonMalformed, errors.New("missing signed action"))
	}
	env, err := v.Keys.Verify(sa)
	switch {
	case errors.Is(err, security.ErrUnknownKey):
		return nil, nil, reject(ReasonUnknownKey, err)
	case errors.Is(err, security.ErrBadSignature):
		return nil, nil, reject(ReasonBadSignature, nil)
	case err != nil:
		return nil, nil, reject(ReasonMalformed, err)
	}
	if env.GetActionId() == "" || len(env.GetActionId()) > 128 {
		return nil, env, reject(ReasonMalformed, errors.New("invalid action_id"))
	}

	// 2. Target agent.
	if v.AgentID == "" || env.GetAgentId() != v.AgentID {
		return nil, env, reject(ReasonWrongAgent, fmt.Errorf("got %q", env.GetAgentId()))
	}

	// 3. Time window.
	if env.GetIssuedAt() == nil || env.GetExpiresAt() == nil {
		return nil, env, reject(ReasonMalformed, errors.New("missing issued_at/expires_at"))
	}
	if err := env.GetIssuedAt().CheckValid(); err != nil {
		return nil, env, reject(ReasonMalformed, fmt.Errorf("invalid issued_at: %w", err))
	}
	if err := env.GetExpiresAt().CheckValid(); err != nil {
		return nil, env, reject(ReasonMalformed, fmt.Errorf("invalid expires_at: %w", err))
	}
	issued := env.GetIssuedAt().AsTime()
	expires := env.GetExpiresAt().AsTime()
	if expires.Before(issued) || expires.Sub(issued) > maxLife {
		return nil, env, reject(ReasonMalformed, fmt.Errorf("invalid validity window %s", expires.Sub(issued)))
	}
	t := now()
	if t.Before(issued.Add(-skew)) {
		return nil, env, reject(ReasonNotYetValid, nil)
	}
	if t.After(expires.Add(skew)) {
		return nil, env, reject(ReasonExpired, nil)
	}

	// 4. Nonce.
	if n := len(env.GetNonce()); n < MinNonceLen || n > MaxNonceLen {
		return nil, env, reject(ReasonMalformed, fmt.Errorf("nonce length %d", n))
	}
	if v.Nonces == nil {
		return nil, env, reject(ReasonNonceStore, errors.New("nonce cache not configured"))
	}
	if err := v.Nonces.Use(env.GetNonce(), expires.Add(skew), t); err != nil {
		if errors.Is(err, nonce.ErrReplay) {
			return nil, env, reject(ReasonReplay, nil)
		}
		return nil, env, reject(ReasonNonceStore, err)
	}

	// 5. Local policy (unknown actions are rejected here as well).
	kind := Kind(env)
	h, ok := v.Dispatcher.Lookup(kind)
	if !ok || h == nil {
		return nil, env, reject(ReasonUnsupported, fmt.Errorf("%q", kind))
	}
	capName, err := actionCapability(h)
	if err != nil {
		return nil, env, reject(ReasonUnsupported, err)
	}
	if !v.Policy.Allows(capName) {
		return nil, env, reject(ReasonPolicy, fmt.Errorf("capability %q disabled", capName))
	}

	// 6. Parameters.
	if err := validateAction(h, env); err != nil {
		return nil, env, reject(ReasonInvalidParam, err)
	}
	return &Accepted{Envelope: env, Kind: kind, Handler: h}, env, nil
}

func actionCapability(h Handler) (capName config.Capability, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("handler capability panicked (%T)", r)
		}
	}()
	return h.Capability(), nil
}

func validateAction(h Handler, env *agentv1.ActionEnvelope) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("validation panicked (%T)", r)
		}
	}()
	return h.Validate(env)
}
