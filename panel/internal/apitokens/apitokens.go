// Package apitokens implements the personal API tokens of panel users
// (Phase 3 step 2, docs/ARCHITECTURE.md 2.6, SECURITY.md 4.5).
//
// A token is "zdp_" followed by 43 base64url characters (32 random bytes,
// 256 bit). Only its SHA-256 hash is stored (api_tokens.token_hash, migration
// 00017_api_tokens.sql); the hash is looked up by an index and compared in
// constant time. A token is bound to a user and has a maximum role: the
// effective role is the smaller of the token role and the user's current
// role, so demoting a user also demotes the tokens. It is rejected when it is
// revoked or expired (expiry is mandatory) and when its user is disabled,
// locked (locked_until in the future) or deleted (ON DELETE CASCADE).
//
// Fresh second factor: a token principal counts as having completed the
// second factor (MFA=true) but with a zero MFAAt, so handler checks for a
// fresh second factor (dangerous actions, SECURITY.md 4.6) fail. Only tokens
// with the explicit dangerous flag, which can only be created from a browser
// session with a fresh second factor and live at most
// api_tokens.dangerous_max_ttl, get MFAAt = time of the request.
//
// Service implements auth.APITokenAuthenticator for
// auth.InterceptorWithAPITokens. It applies a token bucket per token
// (api_tokens.rate_limit) and one per client IP (IPv6 per /64) that only
// failed authentications consume (api_tokens.failed_auth_rate_limit): while
// it is exhausted, requests from that address are rejected before the
// database lookup. A database error during the lookup is not an invalid
// token: it is logged and returned as auth.ErrAPITokenUnavailable. Every
// authentication is counted in zenitdeck_api_token_authentications_total
// {result=ok|invalid|rate_limited|ip_limited|unavailable}.
package apitokens

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/ratelimit"
)

// Prefix of every token secret.
const Prefix = auth.APITokenPrefix

// secretLen is the length of a token secret (prefix + base64url of 32 bytes).
const secretLen = len(Prefix) + 43

// displayPrefixLen is the number of characters stored for display.
const displayPrefixLen = len(Prefix) + 6

// Errors.
var (
	// ErrInvalidToken covers unknown, malformed, revoked and expired tokens and
	// tokens of disabled, locked or deleted users (callers see only
	// "unauthenticated").
	ErrInvalidToken = errors.New("invalid api token")
	// ErrNotFound: no such token (Revoke, Get).
	ErrNotFound = errors.New("api token not found")
)

// InvalidError is a rejected parameter of Create.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

func invalid(format string, args ...any) error {
	return &InvalidError{Msg: fmt.Sprintf(format, args...)}
}

// Queries is the part of *sqlc.Queries the service needs.
type Queries interface {
	CreateAPIToken(ctx context.Context, arg sqlc.CreateAPITokenParams) (sqlc.ApiToken, error)
	GetAPITokenAuth(ctx context.Context, tokenHash []byte) (sqlc.GetAPITokenAuthRow, error)
	TouchAPIToken(ctx context.Context, arg sqlc.TouchAPITokenParams) error
	GetAPIToken(ctx context.Context, id uuid.UUID) (sqlc.GetAPITokenRow, error)
	ListAPITokens(ctx context.Context, arg sqlc.ListAPITokensParams) ([]sqlc.ListAPITokensRow, error)
	RevokeAPIToken(ctx context.Context, arg sqlc.RevokeAPITokenParams) (sqlc.ApiToken, error)
	DeleteEndedAPITokens(ctx context.Context, before time.Time) (int64, error)
}

var _ Queries = (*sqlc.Queries)(nil)

// Results of AuthenticateAPIToken (label of
// zenitdeck_api_token_authentications_total).
const (
	ResultOK          = "ok"
	ResultInvalid     = "invalid"
	ResultRateLimited = "rate_limited"
	ResultIPLimited   = "ip_limited"
	ResultUnavailable = "unavailable"
)

// errIPLimited rejects token requests from an address with too many failed
// authentications.
var errIPLimited = fmt.Errorf("%w: too many failed api token authentications from this address", auth.ErrAPITokenRateLimited)

// Service manages and authenticates API tokens.
type Service struct {
	q           Queries
	cfg         Config
	limiter     *ratelimit.Limiter
	failLimiter *ratelimit.Limiter
	auths       *prometheus.CounterVec
	log         *slog.Logger
	now         func() time.Time
}

var _ auth.APITokenAuthenticator = (*Service)(nil)

// New creates the service. cfg is completed with defaults and validated.
func New(q Queries, cfg Config, log *slog.Logger) (*Service, error) {
	if q == nil {
		return nil, errors.New("apitokens: queries required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	auths := prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "zenitdeck", Name: "api_token_authentications_total",
		Help: "API token authentications by result (ok, invalid, rate_limited, ip_limited, unavailable)."}, []string{"result"})
	for _, r := range []string{ResultOK, ResultInvalid, ResultRateLimited, ResultIPLimited, ResultUnavailable} {
		auths.WithLabelValues(r)
	}
	fl := cfg.FailedAuthRateLimit
	return &Service{
		q:           q,
		cfg:         cfg,
		limiter:     ratelimit.NewWithMax(cfg.RateLimit.Every.Duration, cfg.RateLimit.Burst, cfg.RateLimit.MaxKeys),
		failLimiter: ratelimit.NewWithMax(fl.Every.Duration, fl.Burst, fl.MaxKeys),
		auths:       auths,
		log:         log,
		now:         time.Now,
	}, nil
}

// Collectors returns the metrics of the service (register on the telemetry
// registry).
func (s *Service) Collectors() []prometheus.Collector { return []prometheus.Collector{s.auths} }

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

// GenerateSecret returns a new secret, its hash and display prefix.
func GenerateSecret() (secret string, hash []byte, prefix string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, "", err
	}
	secret = Prefix + base64.RawURLEncoding.EncodeToString(b)
	return secret, HashSecret(secret), secret[:displayPrefixLen], nil
}

// HashSecret returns the stored hash of a secret.
func HashSecret(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// ValidSecretFormat reports whether s looks like a token secret.
func ValidSecretFormat(s string) bool {
	if len(s) != secretLen || s[:len(Prefix)] != Prefix {
		return false
	}
	for _, c := range s[len(Prefix):] {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// tokenState is the data needed to decide whether a token is valid.
type tokenState struct {
	userID      uuid.UUID
	username    string
	displayName string
	role        string
	userRole    string
	dangerous   bool
	expiresAt   time.Time
	revokedAt   *time.Time
	disabled    bool
	lockedUntil *time.Time
}

// principal decides whether a token is valid at now and builds its principal.
func principal(t tokenState, now time.Time) (auth.Principal, error) {
	switch {
	case t.revokedAt != nil:
		return auth.Principal{}, fmt.Errorf("%w: revoked", ErrInvalidToken)
	case !now.Before(t.expiresAt):
		return auth.Principal{}, fmt.Errorf("%w: expired", ErrInvalidToken)
	case t.disabled:
		return auth.Principal{}, fmt.Errorf("%w: user disabled", ErrInvalidToken)
	case t.lockedUntil != nil && t.lockedUntil.After(now):
		return auth.Principal{}, fmt.Errorf("%w: user locked", ErrInvalidToken)
	}
	tr, err := auth.ParseRole(t.role)
	if err != nil {
		return auth.Principal{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	ur, err := auth.ParseRole(t.userRole)
	if err != nil {
		return auth.Principal{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	p := auth.Principal{
		UserID: t.userID, Username: t.username, DisplayName: t.displayName,
		Role: min(tr, ur), MFA: true,
	}
	if t.dangerous {
		p.MFAAt = now
	}
	return p, nil
}

func (s *Service) lookup(ctx context.Context, secret string) (sqlc.GetAPITokenAuthRow, auth.Principal, error) {
	if !ValidSecretFormat(secret) {
		return sqlc.GetAPITokenAuthRow{}, auth.Principal{}, ErrInvalidToken
	}
	hash := HashSecret(secret)
	row, err := s.q.GetAPITokenAuth(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, auth.Principal{}, ErrInvalidToken
	}
	if err != nil {
		// Never log the secret or its hash.
		s.log.Warn("api token: lookup failed", "err", err)
		return row, auth.Principal{}, fmt.Errorf("%w: %w", auth.ErrAPITokenUnavailable, err)
	}
	if subtle.ConstantTimeCompare(row.TokenHash, hash) != 1 {
		return row, auth.Principal{}, ErrInvalidToken
	}
	p, err := principal(tokenState{
		userID: row.UserID, username: row.Username, displayName: row.DisplayName,
		role: row.Role, userRole: row.UserRole, dangerous: row.Dangerous,
		expiresAt: row.ExpiresAt, revokedAt: row.RevokedAt,
		disabled: row.Disabled, lockedUntil: row.LockedUntil,
	}, s.now())
	return row, p, err
}

// AuthenticateAPIToken implements auth.APITokenAuthenticator.
func (s *Service) AuthenticateAPIToken(ctx context.Context, secret, ip string) (auth.Principal, auth.APITokenInfo, error) {
	ipKey := ratelimit.ClientKey(ip)
	if s.failLimiter.Exhausted(ipKey) {
		s.count(ResultIPLimited)
		return auth.Principal{}, auth.APITokenInfo{}, errIPLimited
	}
	row, p, err := s.lookup(ctx, secret)
	switch {
	case errors.Is(err, auth.ErrAPITokenUnavailable):
		s.count(ResultUnavailable)
		return auth.Principal{}, auth.APITokenInfo{}, err
	case err != nil:
		s.failLimiter.Allow(ipKey)
		s.count(ResultInvalid)
		return auth.Principal{}, auth.APITokenInfo{}, err
	}
	if !s.limiter.Allow(row.ID.String()) {
		s.count(ResultRateLimited)
		return auth.Principal{}, auth.APITokenInfo{}, auth.ErrAPITokenRateLimited
	}
	now := s.now()
	if row.LastUsedAt == nil || now.Sub(*row.LastUsedAt) >= s.cfg.TouchInterval.Duration || row.LastUsedIp != ip {
		if err := s.q.TouchAPIToken(ctx, sqlc.TouchAPITokenParams{ID: row.ID, UsedAt: &now, Ip: truncate(ip, 64)}); err != nil {
			s.log.Debug("api token: recording use failed", "token", row.ID, "err", err)
		}
	}
	s.count(ResultOK)
	return p, auth.APITokenInfo{ID: row.ID, Dangerous: row.Dangerous}, nil
}

func (s *Service) count(result string) { s.auths.WithLabelValues(result).Inc() }

// RevalidateAPIToken implements auth.APITokenAuthenticator.
func (s *Service) RevalidateAPIToken(ctx context.Context, secret string) (auth.Principal, error) {
	_, p, err := s.lookup(ctx, secret)
	return p, err
}

var nameRE = regexp.MustCompile(`^[\p{L}\p{N} ._:@-]{1,64}$`)

// ValidName reports whether name is a valid token name.
func ValidName(name string) bool {
	return nameRE.MatchString(name) && name[0] != ' ' && name[len(name)-1] != ' '
}

// CreateParams describes a new token.
type CreateParams struct {
	// Owner is the creating principal; the token belongs to Owner.UserID.
	Owner auth.Principal
	Name  string
	// Role: RoleNone means Owner.Role. Must not exceed Owner.Role.
	Role auth.Role
	// ExpiresAt: zero means now + default_ttl.
	ExpiresAt time.Time
	Dangerous bool
}

// Created is a new token with its secret (shown once).
type Created struct {
	Token  sqlc.ApiToken
	Secret string
}

// Create validates p and stores a new token. Authorization (who may create a
// dangerous token) is up to the caller.
func (s *Service) Create(ctx context.Context, p CreateParams) (Created, error) {
	if !ValidName(p.Name) {
		return Created{}, invalid("name must be 1..64 characters (letters, digits, space, '._:@-'), without leading or trailing space")
	}
	if p.Owner.UserID == uuid.Nil || p.Owner.Role == auth.RoleNone {
		return Created{}, invalid("owner required")
	}
	role := p.Role
	if role == auth.RoleNone {
		role = p.Owner.Role
	}
	if role < auth.RoleReadonly || role > auth.RoleAdmin {
		return Created{}, invalid("invalid role")
	}
	if role > p.Owner.Role {
		return Created{}, invalid("role %s exceeds your role %s", role, p.Owner.Role)
	}
	now := s.now()
	maxTTL := s.cfg.MaxTTL.Duration
	if p.Dangerous {
		maxTTL = s.cfg.DangerousMaxTTL.Duration
	}
	exp := p.ExpiresAt
	if exp.IsZero() {
		exp = now.Add(min(s.cfg.DefaultTTL.Duration, maxTTL))
	}
	if !exp.After(now.Add(time.Minute)) {
		return Created{}, invalid("expires_at must be at least one minute in the future")
	}
	if exp.After(now.Add(maxTTL)) {
		return Created{}, invalid("expires_at must be at most %s in the future", maxTTL)
	}
	secret, hash, prefix, err := GenerateSecret()
	if err != nil {
		return Created{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Created{}, err
	}
	t, err := s.q.CreateAPIToken(ctx, sqlc.CreateAPITokenParams{
		ID: id, UserID: p.Owner.UserID, Name: p.Name, TokenHash: hash, Prefix: prefix,
		Role: role.String(), Dangerous: p.Dangerous, ExpiresAt: exp.UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		return Created{}, err
	}
	return Created{Token: t, Secret: secret}, nil
}

// Get returns a token by id.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (sqlc.GetAPITokenRow, error) {
	t, err := s.q.GetAPIToken(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	return t, nil
}

// List returns the tokens of user (uuid.Nil: all users).
func (s *Service) List(ctx context.Context, user uuid.UUID, includeEnded bool) ([]sqlc.ListAPITokensRow, error) {
	return s.q.ListAPITokens(ctx, sqlc.ListAPITokensParams{
		UserID: uuid.NullUUID{UUID: user, Valid: user != uuid.Nil}, IncludeEnded: includeEnded, Now: s.now(),
	})
}

// Revoke revokes a token. Revoking a revoked token returns ErrNotFound.
func (s *Service) Revoke(ctx context.Context, id uuid.UUID, revokedBy string) (sqlc.ApiToken, error) {
	t, err := s.q.RevokeAPIToken(ctx, sqlc.RevokeAPITokenParams{ID: id, Now: s.now(), RevokedBy: truncate(revokedBy, 256)})
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	return t, nil
}

// Cleanup deletes tokens that ended more than retention ago.
func (s *Service) Cleanup(ctx context.Context) (int64, error) {
	return s.q.DeleteEndedAPITokens(ctx, s.now().Add(-s.cfg.Retention.Duration))
}

// RunCleanup runs Cleanup every cleanup_interval until ctx ends.
func (s *Service) RunCleanup(ctx context.Context) {
	t := time.NewTicker(s.cfg.CleanupInterval.Duration)
	defer t.Stop()
	for {
		if n, err := s.Cleanup(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("api token cleanup failed", "err", err)
		} else if n > 0 {
			s.log.Info("api tokens cleaned up", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
