// Package enroll implements one-time enrollment tokens and agent registration.
package enroll

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/inventory"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/logthrottle"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/ratelimit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// TokenPrefix marks node enrollment tokens.
const TokenPrefix = "zdt_"

// MaxInventoryBytes bounds the inventory of a registration (JSON encoded).
// Larger inventories are shortened (inventory.Bound), not refused.
const MaxInventoryBytes = inventory.MaxBytes

// ErrInvalidRequest wraps validation errors of CreateToken (caller errors, not internal ones).
var ErrInvalidRequest = errors.New("invalid request")

// ErrServerNotFound is returned by CreateToken for a re-enrollment token of
// an unknown server.
var ErrServerNotFound = errors.New("server not found")

// MaxHostnameLen bounds the agent reported hostname in audit records.
const MaxHostnameLen = 256

// Options configures the service.
type Options struct {
	PublicURL       string
	GatewayEndpoint string
	// ReleasesDir holds release.pub; its fingerprint is shown with new
	// tokens for the verified installation (docs/RELEASES.md).
	ReleasesDir  string
	CertValidity time.Duration
	DefaultTTL   time.Duration
	MaxTTL       time.Duration
	// RateEvery and RateBurst limit registration attempts per client IP.
	RateEvery time.Duration
	RateBurst int
	// RateLimitAuditEvery bounds the audit entries of rate limited attempts
	// to one per client IP and interval.
	RateLimitAuditEvery time.Duration
	// RateMaxKeys bounds the number of client keys the rate limiters track
	// (ratelimit.DefaultMaxKeys if 0).
	RateMaxKeys int
	// Telemetry counts registration attempts; nil discards them.
	Telemetry *telemetry.Metrics
	// OnReenrolled is called after a server was enrolled again (its previous
	// certificates are revoked; e.g. to close the current agent connection).
	OnReenrolled func(serverID uuid.UUID)
}

// Service creates tokens and handles registrations.
type Service struct {
	pool    *pgxpool.Pool
	ca      *pki.CA
	signer  *keystore.Signer
	audit   *audit.Logger
	log     *slog.Logger
	opts    Options
	limiter *ratelimit.Limiter
	// limitedAudit throttles the audit entries of rate limited attempts.
	limitedAudit *ratelimit.Limiter
	tm           *telemetry.Metrics
	// invWarns throttles the warnings about shortened inventories.
	invWarns *logthrottle.Window
}

// NewService returns a service.
func NewService(pool *pgxpool.Pool, ca *pki.CA, signer *keystore.Signer, al *audit.Logger, log *slog.Logger, opts Options) *Service {
	if opts.RateEvery <= 0 {
		opts.RateEvery = 6 * time.Second
	}
	if opts.RateBurst <= 0 {
		opts.RateBurst = 10
	}
	if opts.RateLimitAuditEvery <= 0 {
		opts.RateLimitAuditEvery = time.Minute
	}
	if opts.RateMaxKeys <= 0 {
		opts.RateMaxKeys = ratelimit.DefaultMaxKeys
	}
	return &Service{pool: pool, ca: ca, signer: signer, audit: al, log: log, opts: opts,
		limiter:      ratelimit.NewWithMax(opts.RateEvery, opts.RateBurst, opts.RateMaxKeys),
		limitedAudit: ratelimit.NewWithMax(opts.RateLimitAuditEvery, 1, opts.RateMaxKeys),
		tm:           telemetry.Discard(opts.Telemetry),
		invWarns:     logthrottle.New(time.Minute, 10)}
}

// Token is a freshly created enrollment token. The plain value is only available here.
type Token struct {
	ID             uuid.UUID
	Value          string
	ExpiresAt      time.Time
	InstallCommand string
	// ReleaseKeyFingerprint and VerifiedInstallCommand are empty when the
	// panel has no valid release key (install.sh is unavailable then, too).
	ReleaseKeyFingerprint  string
	VerifiedInstallCommand string
}

// TokenRequest describes a new enrollment token.
type TokenRequest struct {
	Name   string
	Labels map[string]string
	TTL    time.Duration
	// ServerID, if set, makes the token a re-enrollment token: the agent
	// registering with it takes over this existing server record (id, name
	// and labels are kept). Name and Labels must be empty then.
	ServerID  uuid.UUID
	CreatedBy uuid.UUID
}

// CreateToken creates a one-time node enrollment token using q, which may be bound
// to the caller's transaction (so the token and its audit record commit together).
func (s *Service) CreateToken(ctx context.Context, q *sqlc.Queries, r TokenRequest) (Token, error) {
	name, labels, ttl, createdBy := r.Name, r.Labels, r.TTL, r.CreatedBy
	if ttl <= 0 {
		ttl = s.opts.DefaultTTL
	}
	if ttl > s.opts.MaxTTL {
		return Token{}, fmt.Errorf("%w: ttl exceeds maximum of %s", ErrInvalidRequest, s.opts.MaxTTL)
	}
	if name != "" {
		if err := ValidateName(name); err != nil {
			return Token{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
	}
	if err := ValidateLabels(labels); err != nil {
		return Token{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if r.ServerID != uuid.Nil {
		if name != "" || len(labels) > 0 {
			return Token{}, fmt.Errorf("%w: name and labels are kept from the existing server on re-enrollment", ErrInvalidRequest)
		}
		if _, err := q.GetServer(ctx, r.ServerID); errors.Is(err, pgx.ErrNoRows) {
			return Token{}, ErrServerNotFound
		} else if err != nil {
			return Token{}, err
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Token{}, err
	}
	value := TokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	labelsJSON, err := json.Marshal(nonNilMap(labels))
	if err != nil {
		return Token{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Token{}, err
	}
	rec, err := q.CreateEnrollToken(ctx, sqlc.CreateEnrollTokenParams{
		ID: id, TokenHash: hashToken(value), Kind: pki.KindNode, Name: name, Labels: labelsJSON,
		ExpiresAt: time.Now().Add(ttl), CreatedBy: uuid.NullUUID{UUID: createdBy, Valid: createdBy != uuid.Nil},
		ServerID: uuid.NullUUID{UUID: r.ServerID, Valid: r.ServerID != uuid.Nil},
	})
	if err != nil {
		return Token{}, err
	}
	tok := Token{ID: id, Value: value, ExpiresAt: rec.ExpiresAt, InstallCommand: s.InstallCommand(value)}
	if fp, err := web.ReleaseKeyFingerprint(s.opts.ReleasesDir); err == nil {
		tok.ReleaseKeyFingerprint = fp
		tok.VerifiedInstallCommand = s.VerifiedInstallCommand(value, fp)
	} else {
		s.log.Warn("release key unavailable, no verified install command", "err", err)
	}
	return tok, nil
}

// InstallCommand returns the one-liner shown to the admin. The token is read
// silently into ZENITDECK_ENROLL_TOKEN instead of being passed on argv.
func (s *Service) InstallCommand(token string) string {
	_ = token
	return fmt.Sprintf("read -r -s -p 'Enroll token: ' ZENITDECK_ENROLL_TOKEN && echo && "+
		"curl -fsSL %s/install.sh | ZENITDECK_ENROLL_TOKEN=\"$ZENITDECK_ENROLL_TOKEN\" sudo --preserve-env=ZENITDECK_ENROLL_TOKEN bash -s -- --ca %s ; "+
		"unset ZENITDECK_ENROLL_TOKEN",
		s.opts.PublicURL, s.ca.Fingerprint())
}

// VerifiedInstallCommand returns the alternative to the one-liner (SECURITY.md
// 4.10, docs/RELEASES.md): install.sh is saved to a file, the fingerprint of
// the release key it verifies the agent with is printed for comparison with
// releaseKeyFP, and the token is read into ZENITDECK_ENROLL_TOKEN instead of
// being passed on argv.
func (s *Service) VerifiedInstallCommand(token, releaseKeyFP string) string {
	_ = token
	return fmt.Sprintf("curl -fsSL -o install.sh %s/install.sh\n"+
		"bash install.sh --show-key   # must print %s\n"+
		"read -r -s -p 'Enroll token: ' ZENITDECK_ENROLL_TOKEN && echo\n"+
		"ZENITDECK_ENROLL_TOKEN=\"$ZENITDECK_ENROLL_TOKEN\" sudo --preserve-env=ZENITDECK_ENROLL_TOKEN bash install.sh --ca %s\n"+
		"unset ZENITDECK_ENROLL_TOKEN",
		s.opts.PublicURL, releaseKeyFP, s.ca.Fingerprint())
}

// OpenToken is an enrollment token that can still be used.
type OpenToken struct {
	ID        uuid.UUID
	Name      string
	Labels    map[string]string
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
	// ServerID and ServerName are set for re-enrollment tokens.
	ServerID   uuid.UUID
	ServerName string
}

// ListOpenTokens returns the tokens that are neither used nor expired.
func (s *Service) ListOpenTokens(ctx context.Context, q *sqlc.Queries) ([]OpenToken, error) {
	rows, err := q.ListOpenEnrollTokens(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]OpenToken, 0, len(rows))
	for _, r := range rows {
		if r.Kind != pki.KindNode {
			continue
		}
		labels := map[string]string{}
		if err := json.Unmarshal(r.Labels, &labels); err != nil {
			return nil, fmt.Errorf("labels of token %s: %w", r.ID, err)
		}
		out = append(out, OpenToken{ID: r.ID, Name: r.Name, Labels: labels, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt,
			ServerID: r.ServerID.UUID, ServerName: r.ServerName})
	}
	return out, nil
}

// ErrTokenNotFound is returned by RevokeToken for unknown or already used tokens.
var ErrTokenNotFound = errors.New("enrollment token not found or already used")

// RevokeToken deletes an unused token (q may be bound to the caller's
// transaction, so the revocation commits together with its audit record). A
// registration with it then fails like one with an unknown token.
func (s *Service) RevokeToken(ctx context.Context, q *sqlc.Queries, id uuid.UUID) (sqlc.DeleteUnusedEnrollTokenRow, error) {
	row, err := q.DeleteUnusedEnrollToken(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrTokenNotFound
	}
	return row, err
}

// CleanupTokens deletes tokens that expired or were used more than retention
// ago and returns their number.
func (s *Service) CleanupTokens(ctx context.Context, retention time.Duration) (int64, error) {
	return sqlc.New(s.pool).DeleteStaleEnrollTokens(ctx, time.Now().Add(-retention))
}

// RunTokenCleanup calls CleanupTokens every interval until ctx ends.
func (s *Service) RunTokenCleanup(ctx context.Context, interval, retention time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		n, err := s.CleanupTokens(ctx, retention)
		switch {
		case err != nil && ctx.Err() == nil:
			s.log.Warn("enrollment token cleanup failed", "err", err)
		case n > 0:
			s.log.Info("stale enrollment tokens removed", "count", n)
		}
	}
}

// Register implements agentv1connect.EnrollmentServiceHandler.
func (s *Service) Register(ctx context.Context, req *connect.Request[agentv1.RegisterRequest]) (*connect.Response[agentv1.RegisterResponse], error) {
	ip := web.ClientIP(ctx)
	key := ratelimit.ClientKey(ip)
	fail := func(code connect.Code, result, reason string, details map[string]any) error {
		s.tm.EnrollRegistrations.WithLabelValues(result).Inc()
		_ = s.audit.Write(ctx, audit.Entry{Actor: "anonymous", IP: ip, Action: "agent.register", Result: audit.ResultDenied, Error: reason, Details: details})
		return connect.NewError(code, errors.New(reason))
	}
	if !s.limiter.Allow(key) {
		// Audited, but at most once per IP and interval so that an attacker
		// cannot flood the audit log through this unauthenticated endpoint.
		if s.limitedAudit.Allow(key) {
			return nil, fail(connect.CodeResourceExhausted, telemetry.EnrollRateLimited, "rate limited", nil)
		}
		s.tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollRateLimited).Inc()
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("rate limited"))
	}
	m := req.Msg
	if m.GetKind() != agentv1.AgentKind_AGENT_KIND_NODE {
		return nil, fail(connect.CodeUnimplemented, telemetry.EnrollError, "only node agents can register in this version", nil)
	}
	if !strings.HasPrefix(m.GetToken(), TokenPrefix) || len(m.GetToken()) > 128 {
		return nil, fail(connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, "invalid or expired token", nil)
	}
	// Validate the CSR before touching the token so malformed requests do not burn it.
	if _, err := pki.ParseCSR(m.GetCsrPem()); err != nil {
		return nil, fail(connect.CodeInvalidArgument, telemetry.EnrollInvalidCSR, "invalid CSR: "+err.Error(), nil)
	}
	inv := m.GetInventory()
	bounded, err := inventory.Bound(inv, MaxInventoryBytes)
	if err != nil {
		s.tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollError).Inc()
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if bounded.DroppedInterfaces > 0 || bounded.Truncated {
		if ok, suppressed, _ := s.invWarns.Allow(time.Now(), 0); ok {
			s.log.Warn("registration inventory too large, shortened", "ip", ip, "dropped_interfaces", bounded.DroppedInterfaces,
				"fields_truncated", bounded.Truncated, "limit_bytes", MaxInventoryBytes, "suppressed", suppressed)
		}
	}
	invJSON := bounded.JSON

	// A concurrent registration with the same name can commit between the
	// name check and the insert. The transaction (token included) is then
	// rolled back and repeated, which picks the next free suffix.
	var reg registration
	for attempt := 1; ; attempt++ {
		reg, err = s.register(ctx, m, invJSON, ip)
		if !isNameConflict(err) || attempt >= registerAttempts {
			break
		}
		s.log.Info("server name taken by a concurrent registration, retrying", "name", reg.name, "attempt", attempt)
	}
	if errors.Is(err, errTokenInvalid) {
		return nil, fail(connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, "invalid or expired token", map[string]any{"hostname": textutil.Clean(inv.GetHostname(), MaxHostnameLen)})
	}
	if errors.Is(err, errServerGone) {
		// The transaction was rolled back: the token stays unused.
		return nil, fail(connect.CodeFailedPrecondition, telemetry.EnrollError, "the server of this re-enrollment token no longer exists", map[string]any{"hostname": textutil.Clean(inv.GetHostname(), MaxHostnameLen)})
	}
	if err != nil {
		s.tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollError).Inc()
		s.log.Error("registration failed", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("registration failed"))
	}
	s.tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollOK).Inc()
	if reg.reenrolled {
		s.log.Info("agent enrolled again", "server_id", reg.id, "name", reg.name, "ip", ip, "revoked_certs", reg.revoked)
		if s.opts.OnReenrolled != nil {
			s.opts.OnReenrolled(reg.id)
		}
	} else {
		s.log.Info("agent registered", "server_id", reg.id, "name", reg.name, "ip", ip)
	}
	return connect.NewResponse(&agentv1.RegisterResponse{
		AgentId:           reg.id.String(),
		CertificatePem:    reg.issued.PEM,
		CaBundlePem:       s.ca.CertPEM(),
		GatewayEndpoint:   s.opts.GatewayEndpoint,
		SignedSigningKeys: reg.keySet,
	}), nil
}

// registration is the outcome of one registration transaction.
type registration struct {
	id     uuid.UUID
	name   string
	issued pki.IssuedCert
	keySet *agentv1.SignedKeySet
	// reenrolled is set when an existing server record was taken over;
	// revoked is the number of its certificates revoked then.
	reenrolled bool
	revoked    int64
}

// register consumes the token and creates the server, its labels, its
// certificate and the audit record in one transaction.
func (s *Service) register(ctx context.Context, m *agentv1.RegisterRequest, invJSON []byte, ip string) (registration, error) {
	var reg registration
	inv := m.GetInventory()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		tok, err := q.ConsumeEnrollToken(ctx, hashToken(m.GetToken()))
		if errors.Is(err, pgx.ErrNoRows) {
			return errTokenInvalid
		}
		if err != nil {
			return err
		}
		if tok.Kind != pki.KindNode {
			return errTokenInvalid
		}
		if tok.ServerID.Valid {
			reg, err = s.reenroll(ctx, tx, tok, m, invJSON, ip)
			return err
		}
		reg.name, err = uniqueName(ctx, q, firstNonEmpty(tok.Name, SanitizeName(inv.GetHostname()), "server"))
		if err != nil {
			return err
		}
		reg.id, err = uuid.NewV7()
		if err != nil {
			return err
		}
		if _, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: reg.id, Name: reg.name, Inventory: invJSON}); err != nil {
			return err
		}
		var labels map[string]string
		if err := json.Unmarshal(tok.Labels, &labels); err != nil {
			return err
		}
		for k, v := range labels {
			if err := q.InsertServerLabel(ctx, sqlc.InsertServerLabelParams{ServerID: reg.id, Key: k, Value: v}); err != nil {
				return err
			}
		}
		reg.issued, err = s.ca.SignAgentCSR(m.GetCsrPem(), reg.id, pki.KindNode, s.opts.CertValidity)
		if err != nil {
			return err
		}
		if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: reg.issued.Serial, AgentID: reg.id, AgentKind: pki.KindNode, NotAfter: reg.issued.NotAfter}); err != nil {
			return err
		}
		// The action signing keys are signed with the CA key the agent pins,
		// so they do not depend on the (possibly only publicly trusted) HTTPS
		// channel of this request.
		reg.keySet, err = s.ca.SignKeySet(&agentv1.SigningKeySet{
			AgentId: reg.id.String(), IssuedAt: timestamppb.Now(), Keys: s.signer.PublicKeys(),
		})
		if err != nil {
			return err
		}
		// The registration only commits together with its audit record.
		return s.audit.WriteTx(ctx, tx, audit.Entry{
			Actor: "agent:" + reg.id.String(), IP: ip, Action: "agent.register", TargetKind: "server", TargetID: reg.id.String(),
			Details: map[string]any{"name": reg.name, "hostname": textutil.Clean(inv.GetHostname(), MaxHostnameLen), "cert_serial": reg.issued.Serial, "enroll_token_id": tok.ID.String()},
		})
	})
	return reg, err
}

// reenroll lets the registering agent take over the existing server of a
// re-enrollment token (in the registration transaction tx): id, name and
// labels are kept, all previous certificates are revoked, the new one is
// issued for the existing id and the inventory is replaced.
func (s *Service) reenroll(ctx context.Context, tx pgx.Tx, tok sqlc.EnrollToken, m *agentv1.RegisterRequest, invJSON []byte, ip string) (registration, error) {
	q := sqlc.New(tx)
	reg := registration{id: tok.ServerID.UUID, reenrolled: true}
	srv, err := q.LockServer(ctx, reg.id)
	if errors.Is(err, pgx.ErrNoRows) {
		return reg, errServerGone
	}
	if err != nil {
		return reg, err
	}
	reg.name = srv.Name
	if reg.revoked, err = q.RevokeAgentCerts(ctx, reg.id); err != nil {
		return reg, err
	}
	if reg.issued, err = s.ca.SignAgentCSR(m.GetCsrPem(), reg.id, pki.KindNode, s.opts.CertValidity); err != nil {
		return reg, err
	}
	if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: reg.issued.Serial, AgentID: reg.id, AgentKind: pki.KindNode, NotAfter: reg.issued.NotAfter}); err != nil {
		return reg, err
	}
	if err := q.SetServerInventory(ctx, sqlc.SetServerInventoryParams{ID: reg.id, Inventory: invJSON}); err != nil {
		return reg, err
	}
	if reg.keySet, err = s.ca.SignKeySet(&agentv1.SigningKeySet{
		AgentId: reg.id.String(), IssuedAt: timestamppb.Now(), Keys: s.signer.PublicKeys(),
	}); err != nil {
		return reg, err
	}
	return reg, s.audit.WriteTx(ctx, tx, audit.Entry{
		Actor: "agent:" + reg.id.String(), IP: ip, Action: "agent.reenroll", TargetKind: "server", TargetID: reg.id.String(),
		Details: map[string]any{
			"name": reg.name, "hostname": textutil.Clean(m.GetInventory().GetHostname(), MaxHostnameLen),
			"cert_serial": reg.issued.Serial, "revoked_certs": reg.revoked, "enroll_token_id": tok.ID.String(),
		},
	})
}

var (
	errTokenInvalid = errors.New("token invalid")
	errServerGone   = errors.New("server of the re-enrollment token no longer exists")
)

// registerAttempts bounds the retries of a registration whose server name was
// taken by a concurrent registration.
const registerAttempts = 5

// maxNameLen is the maximum length of a server name (ValidateName).
const maxNameLen = 63

// uniqueViolation is the SQLSTATE of a unique constraint violation.
const uniqueViolation = "23505"

// isNameConflict reports a unique violation of servers.name.
func isNameConflict(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == uniqueViolation && pe.ConstraintName == "servers_name_key"
}

// nameWithSuffix returns base for n < 2, otherwise base-n. base is shortened
// (and trailing '.' and '-' removed) so that the result is a valid name of at
// most 63 characters.
func nameWithSuffix(base string, n int) string {
	suffix := ""
	if n >= 2 {
		suffix = fmt.Sprintf("-%d", n)
	}
	if len(base)+len(suffix) > maxNameLen {
		base = strings.TrimRight(base[:maxNameLen-len(suffix)], ".-")
	}
	return base + suffix
}

// uniqueName returns the first free name of base, base-2, base-3, ...
func uniqueName(ctx context.Context, q *sqlc.Queries, base string) (string, error) {
	for i := 1; i < 1000; i++ {
		name := nameWithSuffix(base, i)
		exists, err := q.ServerNameExists(ctx, name)
		if err != nil {
			return "", err
		}
		if !exists {
			return name, nil
		}
	}
	return "", errors.New("no free server name")
}

var (
	nameRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)
	labelKeyRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._/-]{0,61}[a-zA-Z0-9])?$`)
	invalidRe  = regexp.MustCompile(`[^a-z0-9.-]+`)
)

// ValidateName checks a server name (DNS-label like, max 63 chars).
func ValidateName(n string) error {
	if !nameRe.MatchString(n) {
		return fmt.Errorf("invalid server name %q (lowercase letters, digits, '.', '-')", n)
	}
	return nil
}

// ValidateLabels checks label keys and values.
func ValidateLabels(l map[string]string) error {
	if len(l) > 64 {
		return errors.New("too many labels")
	}
	for k, v := range l {
		if !labelKeyRe.MatchString(k) {
			return fmt.Errorf("invalid label key %q", k)
		}
		if len(v) > 256 {
			return fmt.Errorf("label %q value too long", k)
		}
	}
	return nil
}

// SanitizeName turns a hostname into a valid server name.
func SanitizeName(h string) string {
	h = invalidRe.ReplaceAllString(strings.ToLower(h), "-")
	h = strings.Trim(h, ".-")
	if len(h) > 63 {
		h = strings.Trim(h[:63], ".-")
	}
	if !nameRe.MatchString(h) {
		return ""
	}
	return h
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func hashToken(t string) []byte {
	sum := sha256.Sum256([]byte(t))
	return sum[:]
}
