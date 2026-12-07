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
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/ratelimit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// TokenPrefix marks node enrollment tokens.
const TokenPrefix = "zdt_"

// MaxInventoryBytes bounds the inventory of a registration (JSON encoded).
const MaxInventoryBytes = 64 << 10

// ErrInvalidRequest wraps validation errors of CreateToken (caller errors, not internal ones).
var ErrInvalidRequest = errors.New("invalid request")

// Options configures the service.
type Options struct {
	PublicURL       string
	GatewayEndpoint string
	CertValidity    time.Duration
	DefaultTTL      time.Duration
	MaxTTL          time.Duration
	// RateEvery and RateBurst limit registration attempts per client IP.
	RateEvery time.Duration
	RateBurst int
	// RateLimitAuditEvery bounds the audit entries of rate limited attempts
	// to one per client IP and interval.
	RateLimitAuditEvery time.Duration
	// Telemetry counts registration attempts; nil discards them.
	Telemetry *telemetry.Metrics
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
	return &Service{pool: pool, ca: ca, signer: signer, audit: al, log: log, opts: opts,
		limiter:      ratelimit.New(opts.RateEvery, opts.RateBurst),
		limitedAudit: ratelimit.New(opts.RateLimitAuditEvery, 1),
		tm:           telemetry.Discard(opts.Telemetry)}
}

// Token is a freshly created enrollment token. The plain value is only available here.
type Token struct {
	ID             uuid.UUID
	Value          string
	ExpiresAt      time.Time
	InstallCommand string
}

// CreateToken creates a one-time node enrollment token using q, which may be bound
// to the caller's transaction (so the token and its audit record commit together).
func (s *Service) CreateToken(ctx context.Context, q *sqlc.Queries, name string, labels map[string]string, ttl time.Duration, createdBy uuid.UUID) (Token, error) {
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
	})
	if err != nil {
		return Token{}, err
	}
	return Token{ID: id, Value: value, ExpiresAt: rec.ExpiresAt, InstallCommand: s.InstallCommand(value)}, nil
}

// InstallCommand returns the one-liner shown to the admin.
func (s *Service) InstallCommand(token string) string {
	return fmt.Sprintf("curl -fsSL %s/install.sh | sudo bash -s -- --token %s --ca %s", s.opts.PublicURL, token, s.ca.Fingerprint())
}

// Register implements agentv1connect.EnrollmentServiceHandler.
func (s *Service) Register(ctx context.Context, req *connect.Request[agentv1.RegisterRequest]) (*connect.Response[agentv1.RegisterResponse], error) {
	ip := web.ClientIP(ctx)
	fail := func(code connect.Code, result, reason string, details map[string]any) error {
		s.tm.EnrollRegistrations.WithLabelValues(result).Inc()
		_ = s.audit.Write(ctx, audit.Entry{Actor: "anonymous", IP: ip, Action: "agent.register", Result: audit.ResultDenied, Error: reason, Details: details})
		return connect.NewError(code, errors.New(reason))
	}
	if !s.limiter.Allow(ip) {
		// Audited, but at most once per IP and interval so that an attacker
		// cannot flood the audit log through this unauthenticated endpoint.
		if s.limitedAudit.Allow(ip) {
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
	invJSON, err := protojson.Marshal(inv)
	if err != nil {
		s.tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollError).Inc()
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if len(invJSON) > MaxInventoryBytes {
		return nil, fail(connect.CodeInvalidArgument, telemetry.EnrollError, "inventory too large", nil)
	}

	var (
		serverID   uuid.UUID
		serverName string
		issued     pki.IssuedCert
		keySet     *agentv1.SignedKeySet
	)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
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
		serverName, err = uniqueName(ctx, q, firstNonEmpty(tok.Name, SanitizeName(inv.GetHostname()), "server"))
		if err != nil {
			return err
		}
		serverID, err = uuid.NewV7()
		if err != nil {
			return err
		}
		if _, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: serverID, Name: serverName, Inventory: invJSON}); err != nil {
			return err
		}
		var labels map[string]string
		if err := json.Unmarshal(tok.Labels, &labels); err != nil {
			return err
		}
		for k, v := range labels {
			if err := q.InsertServerLabel(ctx, sqlc.InsertServerLabelParams{ServerID: serverID, Key: k, Value: v}); err != nil {
				return err
			}
		}
		issued, err = s.ca.SignAgentCSR(m.GetCsrPem(), serverID, pki.KindNode, s.opts.CertValidity)
		if err != nil {
			return err
		}
		if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: issued.Serial, AgentID: serverID, AgentKind: pki.KindNode, NotAfter: issued.NotAfter}); err != nil {
			return err
		}
		// The action signing keys are signed with the CA key the agent pins,
		// so they do not depend on the (possibly only publicly trusted) HTTPS
		// channel of this request.
		keySet, err = s.ca.SignKeySet(&agentv1.SigningKeySet{
			AgentId: serverID.String(), IssuedAt: timestamppb.Now(), Keys: s.signer.PublicKeys(),
		})
		if err != nil {
			return err
		}
		// The registration only commits together with its audit record.
		return s.audit.WriteTx(ctx, tx, audit.Entry{
			Actor: "agent:" + serverID.String(), IP: ip, Action: "agent.register", TargetKind: "server", TargetID: serverID.String(),
			Details: map[string]any{"name": serverName, "hostname": inv.GetHostname(), "cert_serial": issued.Serial, "enroll_token_id": tok.ID.String()},
		})
	})
	if errors.Is(err, errTokenInvalid) {
		return nil, fail(connect.CodeUnauthenticated, telemetry.EnrollInvalidToken, "invalid or expired token", map[string]any{"hostname": inv.GetHostname()})
	}
	if err != nil {
		s.tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollError).Inc()
		s.log.Error("registration failed", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("registration failed"))
	}
	s.tm.EnrollRegistrations.WithLabelValues(telemetry.EnrollOK).Inc()
	s.log.Info("agent registered", "server_id", serverID, "name", serverName, "ip", ip)
	return connect.NewResponse(&agentv1.RegisterResponse{
		AgentId:           serverID.String(),
		CertificatePem:    issued.PEM,
		CaBundlePem:       s.ca.CertPEM(),
		GatewayEndpoint:   s.opts.GatewayEndpoint,
		SignedSigningKeys: keySet,
	}), nil
}

var errTokenInvalid = errors.New("token invalid")

func uniqueName(ctx context.Context, q *sqlc.Queries, base string) (string, error) {
	name := base
	for i := 2; i < 1000; i++ {
		exists, err := q.ServerNameExists(ctx, name)
		if err != nil {
			return "", err
		}
		if !exists {
			return name, nil
		}
		name = fmt.Sprintf("%s-%d", base, i)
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
