// Package kubeproxy implements the kubeconfig proxy for users
// (docs/ARCHITECTURE.md 5.3): kubeconfig tokens ("zdk_", 32 random bytes,
// only the SHA-256 is stored, bound to user and cluster, TTL
// kubernetes.kubeconfig_token_ttl, default 8 h, revocable, invalid as soon as
// the user is disabled, locked or deleted) and the HTTP handler
// /k8s/clusters/<id>/... that authenticates them and forwards the request
// through the cluster agent tunnel with the impersonation
// zenitdeck:user:<username> / zenitdeck:role:<role>. The user's token never
// reaches the cluster agent (SECURITY.md). Every non-read request is audited
// with its result; watch, logs and exec/attach/port-forward are streamed.
package kubeproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

// TokenPrefix marks kubeconfig tokens.
const TokenPrefix = "zdk_"

// MaxNameLen bounds the free-text token name.
const MaxNameLen = 64

// Errors of token creation.
var (
	ErrInvalidTTL     = errors.New("invalid token lifetime")
	ErrTooManyTokens  = errors.New("too many open kubeconfig tokens")
	ErrInvalidName    = errors.New("invalid token name (at most 64 printable characters)")
	ErrUserDisabled   = errors.New("user is disabled")
	ErrUnknownUser    = errors.New("unknown user")
	ErrUnknownCluster = errors.New("unknown cluster")
)

var tokenRe = regexp.MustCompile(`^zdk_[A-Za-z0-9_-]{43}$`)

// ValidTokenFormat reports whether s has the form of a kubeconfig token.
func ValidTokenFormat(s string) bool { return tokenRe.MatchString(s) }

// HashToken returns the stored form of a token.
func HashToken(t string) []byte {
	sum := sha256.Sum256([]byte(t))
	return sum[:]
}

// NewToken returns a fresh kubeconfig token (256 bit).
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// ValidateName checks the optional token name.
func ValidateName(n string) error {
	if len(n) > MaxNameLen {
		return ErrInvalidName
	}
	for _, r := range n {
		if !unicode.IsPrint(r) {
			return ErrInvalidName
		}
	}
	return nil
}

// Tokens creates kubeconfig tokens.
type Tokens struct {
	cfg k8sconfig.Config
	now func() time.Time
}

// NewTokens returns the token service.
func NewTokens(cfg k8sconfig.Config) *Tokens {
	return &Tokens{cfg: cfg, now: time.Now}
}

// CreateParams describes a new token.
type CreateParams struct {
	UserID    uuid.UUID
	ClusterID uuid.UUID
	Name      string
	// TTL 0 means kubernetes.kubeconfig_token_ttl.
	TTL time.Duration
}

// Created is a created token; Token is only available here.
type Created struct {
	Token   string
	Row     sqlc.KubeconfigToken
	User    sqlc.GetUserForKubeconfigRow
	Cluster sqlc.K8sCluster
}

// TTL resolves and checks a requested lifetime.
func (t *Tokens) TTL(req time.Duration) (time.Duration, error) {
	if req == 0 {
		req = t.cfg.KubeconfigTokenTTL.Duration
	}
	if req < time.Minute || req > t.cfg.KubeconfigTokenMaxTTL.Duration {
		return 0, fmt.Errorf("%w: between 1m and %s", ErrInvalidTTL, t.cfg.KubeconfigTokenMaxTTL.Duration)
	}
	return req, nil
}

// Create creates a token using q, which should be bound to the caller's
// transaction (so it commits with the audit record).
func (t *Tokens) Create(ctx context.Context, q *sqlc.Queries, p CreateParams) (Created, error) {
	ttl, err := t.TTL(p.TTL)
	if err != nil {
		return Created{}, err
	}
	name := strings.TrimSpace(p.Name)
	if err := ValidateName(name); err != nil {
		return Created{}, err
	}
	u, err := q.GetUserForKubeconfig(ctx, p.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Created{}, ErrUnknownUser
	} else if err != nil {
		return Created{}, err
	}
	if u.Disabled {
		return Created{}, ErrUserDisabled
	}
	cl, err := q.GetK8sCluster(ctx, p.ClusterID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Created{}, ErrUnknownCluster
	} else if err != nil {
		return Created{}, err
	}
	if limit := t.cfg.MaxKubeconfigTokensPerUser; limit > 0 {
		n, err := q.CountOpenKubeconfigTokensForUser(ctx, p.UserID)
		if err != nil {
			return Created{}, err
		}
		if n >= int64(limit) {
			return Created{}, fmt.Errorf("%w (at most %d; revoke unused tokens)", ErrTooManyTokens, limit)
		}
	}
	tok, err := NewToken()
	if err != nil {
		return Created{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Created{}, err
	}
	row, err := q.CreateKubeconfigToken(ctx, sqlc.CreateKubeconfigTokenParams{
		ID: id, UserID: p.UserID, K8sClusterID: p.ClusterID, TokenHash: HashToken(tok), Name: name,
		ExpiresAt: t.now().Add(ttl).UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		return Created{}, err
	}
	return Created{Token: tok, Row: row, User: u, Cluster: cl}, nil
}
