// Package tunnelauth verifies the signed tunnel header of a K8S_TUNNEL
// request (docs/ARCHITECTURE.md 5.1, SECURITY.md 4.2).
//
// Checks, in this order (rejection reasons are sent back to the panel):
//
//  1. Ed25519 signature with a trusted signing key (proto/security).
//  2. agent_id equals the agent's own id, cluster_id equals the configured
//     cluster id, stream_id equals the stream the panel asked to open.
//  3. Time window: issued_at - skew <= now <= expires_at + skew, the lifetime
//     expires_at - issued_at is positive and at most the configured maximum,
//     and issued_at is not before the start of this process (the nonce cache
//     lives in memory, so headers from before a restart are never accepted).
//  4. Nonce: 16 bytes, never seen before (kept until expires_at + skew).
//  5. Impersonation: either read_only_background without user and groups, or
//     a user "zenitdeck:user:<name>" and up to 16 groups "zenitdeck:<...>".
//     system: identities are never impersonated.
package tunnelauth

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/clock"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// Errors returned by Authorize (wrapped).
var (
	ErrSignature     = errors.New("invalid signature")
	ErrTarget        = errors.New("header addressed to another agent, cluster or stream")
	ErrExpired       = errors.New("header outside its validity window")
	ErrReplay        = errors.New("nonce already used (replay)")
	ErrImpersonation = errors.New("invalid impersonation")
	ErrCacheFull     = errors.New("nonce cache full")
)

// Limits for impersonation values.
const (
	MaxGroups = 16
	NonceSize = 16
)

var (
	userRe  = regexp.MustCompile(`^zenitdeck:user:[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`)
	groupRe = regexp.MustCompile(`^zenitdeck:[a-z0-9][a-z0-9:._-]{0,127}$`)
)

// Grant is the verified authorization of one tunnel.
type Grant struct {
	StreamID    string
	User        string
	Groups      []string
	Background  bool
	RequestedBy string
	AuditID     string
	ExpiresAt   time.Time
}

// Options configures an Authorizer.
type Options struct {
	AgentID   string
	ClusterID string
	Verifier  *security.Verifier
	Clock     *clock.Clock
	// Start is the local process start time (see package documentation).
	Start    time.Time
	Skew     time.Duration
	MaxTTL   time.Duration
	NonceMax int
}

// Authorizer verifies tunnel headers. It is safe for concurrent use.
type Authorizer struct {
	opts Options

	mu     sync.Mutex
	nonces map[string]time.Time
	// floor is the latest expiry of a pruned nonce: a header whose nonce
	// expiry is not after it is rejected, even if the time base moved back.
	floor time.Time
}

// New returns an Authorizer.
func New(opts Options) (*Authorizer, error) {
	if opts.AgentID == "" || opts.ClusterID == "" || opts.Verifier == nil || opts.Clock == nil {
		return nil, errors.New("tunnelauth: agent id, cluster id, verifier and clock are required")
	}
	if opts.MaxTTL <= 0 || opts.NonceMax <= 0 {
		return nil, errors.New("tunnelauth: max ttl and nonce max must be positive")
	}
	return &Authorizer{opts: opts, nonces: map[string]time.Time{}}, nil
}

// Authorize verifies sh for the stream streamID and returns the grant.
func (a *Authorizer) Authorize(sh *clusteragentv1.SignedTunnelHeader, streamID string) (*Grant, error) {
	if sh == nil {
		return nil, fmt.Errorf("%w: missing header", ErrSignature)
	}
	h, err := a.opts.Verifier.VerifyTunnelHeader(sh)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSignature, err)
	}
	switch {
	case h.GetAgentId() != a.opts.AgentID:
		return nil, fmt.Errorf("%w: agent_id %q", ErrTarget, h.GetAgentId())
	case h.GetClusterId() != a.opts.ClusterID:
		return nil, fmt.Errorf("%w: cluster_id %q", ErrTarget, h.GetClusterId())
	case streamID == "" || h.GetStreamId() != streamID:
		return nil, fmt.Errorf("%w: stream_id %q", ErrTarget, h.GetStreamId())
	}
	if h.GetIssuedAt() == nil || h.GetExpiresAt() == nil {
		return nil, fmt.Errorf("%w: missing issued_at or expires_at", ErrExpired)
	}
	issued, expires := h.GetIssuedAt().AsTime(), h.GetExpiresAt().AsTime()
	now := a.opts.Clock.ReplayNow()
	startFloor := a.opts.Clock.StartFloor(a.opts.Start)
	skew := a.opts.Skew
	switch {
	case !expires.After(issued) || expires.Sub(issued) > a.opts.MaxTTL:
		return nil, fmt.Errorf("%w: lifetime %s exceeds %s", ErrExpired, expires.Sub(issued), a.opts.MaxTTL)
	case now.Before(issued.Add(-skew)):
		return nil, fmt.Errorf("%w: issued in the future", ErrExpired)
	case now.After(expires.Add(skew)):
		return nil, fmt.Errorf("%w: expired", ErrExpired)
	case issued.Before(startFloor):
		return nil, fmt.Errorf("%w: issued before agent start", ErrExpired)
	}
	if err := validateImpersonation(h); err != nil {
		return nil, err
	}
	if err := a.useNonce(h.GetNonce(), expires.Add(skew), now); err != nil {
		return nil, err
	}
	return &Grant{
		StreamID:    streamID,
		User:        h.GetImpersonateUser(),
		Groups:      append([]string(nil), h.GetImpersonateGroups()...),
		Background:  h.GetReadOnlyBackground(),
		RequestedBy: h.GetRequestedBy(),
		AuditID:     h.GetAuditId(),
		ExpiresAt:   expires,
	}, nil
}

func validateImpersonation(h *clusteragentv1.TunnelHeader) error {
	if h.GetReadOnlyBackground() {
		if h.GetImpersonateUser() != "" || len(h.GetImpersonateGroups()) > 0 {
			return fmt.Errorf("%w: background access must not impersonate", ErrImpersonation)
		}
		return nil
	}
	if !userRe.MatchString(h.GetImpersonateUser()) {
		return fmt.Errorf("%w: user %q", ErrImpersonation, h.GetImpersonateUser())
	}
	if len(h.GetImpersonateGroups()) > MaxGroups {
		return fmt.Errorf("%w: more than %d groups", ErrImpersonation, MaxGroups)
	}
	seen := map[string]bool{}
	for _, g := range h.GetImpersonateGroups() {
		if !groupRe.MatchString(g) || seen[g] {
			return fmt.Errorf("%w: group %q", ErrImpersonation, g)
		}
		seen[g] = true
	}
	return nil
}

func (a *Authorizer) useNonce(nonce []byte, until, now time.Time) error {
	if len(nonce) != NonceSize {
		return fmt.Errorf("%w: nonce must have %d bytes", ErrReplay, NonceSize)
	}
	k := hex.EncodeToString(nonce)
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.nonces[k]; ok {
		return ErrReplay
	}
	if !until.After(a.floor) {
		return fmt.Errorf("%w: expiry before pruned nonces", ErrReplay)
	}
	if len(a.nonces) >= a.opts.NonceMax {
		a.pruneLocked(now)
		if len(a.nonces) >= a.opts.NonceMax {
			return ErrCacheFull
		}
	}
	a.nonces[k] = until
	return nil
}

// Prune removes expired nonces. Called periodically by the agent.
func (a *Authorizer) Prune() {
	now := a.opts.Clock.ReplayNow()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(now)
}

func (a *Authorizer) pruneLocked(now time.Time) {
	for n, exp := range a.nonces {
		if now.After(exp) {
			delete(a.nonces, n)
			if exp.After(a.floor) {
				a.floor = exp
			}
		}
	}
}

type grantKey struct{}

// WithGrant returns ctx carrying g.
func WithGrant(ctx context.Context, g *Grant) context.Context {
	return context.WithValue(ctx, grantKey{}, g)
}

// GrantFrom returns the grant stored in ctx, or nil.
func GrantFrom(ctx context.Context) *Grant {
	g, _ := ctx.Value(grantKey{}).(*Grant)
	return g
}
