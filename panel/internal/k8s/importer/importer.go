// Package importer imports existing Kubernetes clusters
// (docs/ARCHITECTURE.md 4.2): one-time import tokens ("zdi_", 32 random
// bytes, only the SHA-256 is stored, TTL kubernetes.import_token_ttl, default
// 1 h), the import YAML served at GET /import/<token>.yaml (fetching does not
// consume the token, so the YAML can be reviewed first) and the registration
// of the cluster agent (EnrollmentService.Register with kind
// AGENT_KIND_CLUSTER), which consumes the token, creates the cluster agent,
// issues its certificate and writes the audit record in one transaction.
package importer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/ratelimit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
)

// TokenPrefix marks import tokens.
const TokenPrefix = "zdi_"

// PathPrefix is the HTTP route of the import YAML: GET /import/<token>.yaml.
const PathPrefix = "/import/"

// Errors.
var (
	ErrInvalidName  = errors.New("invalid cluster name (DNS label: lowercase letters, digits and '-', at most 63 characters)")
	ErrInvalidMode  = errors.New(`mode must be "full" or "readonly"`)
	ErrNameTaken    = errors.New("a cluster with this name exists")
	errTokenInvalid = errors.New("invalid or expired token")
)

var (
	nameRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	tokenRe = regexp.MustCompile(`^zdi_[A-Za-z0-9_-]{43}$`)
)

// ValidateName checks a cluster name.
func ValidateName(n string) error {
	if !nameRe.MatchString(n) {
		return ErrInvalidName
	}
	return nil
}

// KeySigner provides the action signing public keys (*keystore.Signer).
type KeySigner interface {
	PublicKeys() []*agentv1.SigningKey
}

// Options configures the service.
type Options struct {
	// PublicURL is the panel's https base URL (public_url).
	PublicURL string
	// GatewayEndpoint is host:port of the agent listener (agent.endpoint).
	GatewayEndpoint string
	// CertValidity of cluster agent certificates (agent.cert_validity).
	CertValidity time.Duration
	Config       k8sconfig.Config
	// OnRegistered is called after a cluster agent registered (previous
	// agents of the cluster are retired; e.g. to disconnect them).
	OnRegistered func(clusterID, agentID uuid.UUID)
}

// Service implements import tokens, the import YAML and registration.
type Service struct {
	pool    *pgxpool.Pool
	ca      *pki.CA
	signer  KeySigner
	audit   *audit.Logger
	log     *slog.Logger
	opts    Options
	limiter *ratelimit.Limiter
	now     func() time.Time
}

// New returns the service.
func New(pool *pgxpool.Pool, ca *pki.CA, signer KeySigner, al *audit.Logger, log *slog.Logger, opts Options) *Service {
	if log == nil {
		log = slog.Default()
	}
	if opts.CertValidity <= 0 {
		opts.CertValidity = 90 * 24 * time.Hour
	}
	rl := opts.Config.ImportRateLimit
	if rl.Every.Duration <= 0 {
		rl = k8sconfig.Default().ImportRateLimit
	}
	maxKeys := rl.MaxKeys
	if maxKeys <= 0 {
		maxKeys = ratelimit.DefaultMaxKeys
	}
	return &Service{pool: pool, ca: ca, signer: signer, audit: al, log: log, opts: opts,
		limiter: ratelimit.NewWithMax(rl.Every.Duration, rl.Burst, maxKeys), now: time.Now}
}

// HashToken returns the stored form of a token.
func HashToken(t string) []byte {
	sum := sha256.Sum256([]byte(t))
	return sum[:]
}

// NewToken returns a fresh import token.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// Request describes a new import.
type Request struct {
	Name      string
	Mode      string
	CreatedBy uuid.UUID
}

// Import is a created import; Token is only available here.
type Import struct {
	Cluster        sqlc.K8sCluster
	TokenID        uuid.UUID
	Token          string
	ExpiresAt      time.Time
	ManifestURL    string
	KubectlCommand string
}

// CreateImport creates the cluster record (origin imported, status pending)
// and an import token using q, which should be bound to the caller's
// transaction (so both commit with the audit record).
func (s *Service) CreateImport(ctx context.Context, q *sqlc.Queries, r Request) (Import, error) {
	if err := ValidateName(r.Name); err != nil {
		return Import{}, err
	}
	if r.Mode != ModeFull && r.Mode != ModeReadonly {
		return Import{}, ErrInvalidMode
	}
	if !k8sconfig.ValidImage(s.opts.Config.ClusterAgentImage) {
		return Import{}, ErrNoImage
	}
	if _, err := q.GetK8sClusterByName(ctx, r.Name); err == nil {
		return Import{}, ErrNameTaken
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Import{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Import{}, err
	}
	cl, err := q.CreateK8sCluster(ctx, sqlc.CreateK8sClusterParams{ID: id, Name: r.Name, Origin: "imported", Distribution: "other",
		AgentMode: r.Mode, CreatedBy: uuid.NullUUID{UUID: r.CreatedBy, Valid: r.CreatedBy != uuid.Nil}})
	if err != nil {
		return Import{}, err
	}
	return s.createToken(ctx, q, cl, r.CreatedBy)
}

// CreateToken creates another import token for an existing cluster (e.g.
// re-import after the agent was lost).
func (s *Service) CreateToken(ctx context.Context, q *sqlc.Queries, clusterID, createdBy uuid.UUID) (Import, error) {
	if !k8sconfig.ValidImage(s.opts.Config.ClusterAgentImage) {
		return Import{}, ErrNoImage
	}
	cl, err := q.GetK8sCluster(ctx, clusterID)
	if err != nil {
		return Import{}, err
	}
	return s.createToken(ctx, q, cl, createdBy)
}

func (s *Service) createToken(ctx context.Context, q *sqlc.Queries, cl sqlc.K8sCluster, createdBy uuid.UUID) (Import, error) {
	tok, err := NewToken()
	if err != nil {
		return Import{}, err
	}
	tid, err := uuid.NewV7()
	if err != nil {
		return Import{}, err
	}
	ttl := s.opts.Config.ImportTokenTTL.Duration
	if ttl <= 0 {
		ttl = time.Hour
	}
	row, err := q.CreateImportToken(ctx, sqlc.CreateImportTokenParams{ID: tid, TokenHash: HashToken(tok), K8sClusterID: cl.ID,
		ExpiresAt: s.now().Add(ttl), CreatedBy: uuid.NullUUID{UUID: createdBy, Valid: createdBy != uuid.Nil}})
	if err != nil {
		return Import{}, err
	}
	u := s.ManifestURL(tok)
	return Import{Cluster: cl, TokenID: tid, Token: tok, ExpiresAt: row.ExpiresAt, ManifestURL: u,
		KubectlCommand: "kubectl apply -f " + u}, nil
}

// ManifestURL returns the URL of the import YAML of a token.
func (s *Service) ManifestURL(token string) string {
	return strings.TrimRight(s.opts.PublicURL, "/") + PathPrefix + token + ".yaml"
}

// Handler serves GET /import/<token>.yaml. Mount it as
// mux.Handle("GET /import/", svc.Handler()).
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ip := web.ClientIP(r.Context())
		if !s.limiter.Allow(ratelimit.ClientKey(ip)) {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, PathPrefix)
		tok, ok := strings.CutSuffix(name, ".yaml")
		if !ok || !tokenRe.MatchString(tok) {
			http.NotFound(w, r)
			return
		}
		body, err := s.Manifest(r.Context(), tok)
		switch {
		case errors.Is(err, errTokenInvalid):
			s.log.Info("import YAML requested with an invalid token", "ip", ip)
			http.NotFound(w, r)
			return
		case errors.Is(err, ErrNoImage):
			http.Error(w, "cluster agent image not configured", http.StatusServiceUnavailable)
			return
		case err != nil:
			s.log.Error("render import YAML", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		// The YAML contains the token: never cache it anywhere.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body) //nolint:gosec // G705: YAML served as text/yaml with nosniff, not HTML
	})
}

// Manifest renders the import YAML for a usable token (without consuming it).
func (s *Service) Manifest(ctx context.Context, token string) ([]byte, error) {
	row, err := sqlc.New(s.pool).GetUsableImportToken(ctx, HashToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	return Render(ManifestParams{
		ClusterID: row.K8sClusterID.String(), ClusterName: row.ClusterName, Mode: row.AgentMode, Token: token,
		PanelURL: s.opts.PublicURL, AgentEndpoint: s.opts.GatewayEndpoint, CAFingerprint: s.ca.Fingerprint(),
		Config: s.opts.Config,
	})
}

// MaxPodNameLen bounds the pod name (inventory hostname) stored for an agent.
const MaxPodNameLen = 253

// Register handles EnrollmentService.Register for AGENT_KIND_CLUSTER: it
// consumes the import token, retires previous agents of the cluster (their
// certificates are revoked), creates the cluster agent, issues its
// certificate (kind "cluster", CN = agent id) and writes the audit record in
// one transaction. A failed transaction leaves the token unused.
func (s *Service) Register(ctx context.Context, req *connect.Request[agentv1.RegisterRequest]) (*connect.Response[agentv1.RegisterResponse], error) {
	ip := web.ClientIP(ctx)
	m := req.Msg
	fail := func(code connect.Code, reason string, details map[string]any) error {
		_ = s.audit.Write(ctx, audit.Entry{Actor: "anonymous", IP: ip, Action: "cluster_agent.register", Result: audit.ResultDenied,
			Error: reason, Details: details})
		return connect.NewError(code, errors.New(reason))
	}
	if !s.limiter.Allow(ratelimit.ClientKey(ip)) {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("rate limited"))
	}
	if m.GetKind() != agentv1.AgentKind_AGENT_KIND_CLUSTER {
		return nil, fail(connect.CodeInvalidArgument, "not a cluster agent registration", nil)
	}
	if !tokenRe.MatchString(m.GetToken()) {
		return nil, fail(connect.CodeUnauthenticated, errTokenInvalid.Error(), nil)
	}
	if _, err := pki.ParseCSR(m.GetCsrPem()); err != nil {
		return nil, fail(connect.CodeInvalidArgument, "invalid CSR: "+err.Error(), nil)
	}
	podName := textutil.Clean(m.GetInventory().GetHostname(), MaxPodNameLen)
	var (
		agentID, clusterID uuid.UUID
		issued             pki.IssuedCert
		keySet             *agentv1.SignedKeySet
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		tok, err := q.ConsumeImportToken(ctx, HashToken(m.GetToken()))
		if errors.Is(err, pgx.ErrNoRows) {
			return errTokenInvalid
		}
		if err != nil {
			return err
		}
		clusterID = tok.K8sClusterID
		if agentID, err = uuid.NewV7(); err != nil {
			return err
		}
		if _, err := q.CreateClusterAgent(ctx, sqlc.CreateClusterAgentParams{ID: agentID, K8sClusterID: clusterID, PodName: podName}); err != nil {
			return err
		}
		retired, err := q.RetireClusterAgents(ctx, sqlc.RetireClusterAgentsParams{ClusterID: clusterID, Keep: agentID})
		if err != nil {
			return err
		}
		var revoked int64
		for _, old := range retired {
			n, err := q.RevokeAgentCerts(ctx, old)
			if err != nil {
				return err
			}
			revoked += n
		}
		if issued, err = s.ca.SignAgentCSR(m.GetCsrPem(), agentID, pki.KindCluster, s.opts.CertValidity); err != nil {
			return err
		}
		if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: issued.Serial, AgentID: agentID, AgentKind: pki.KindCluster, NotAfter: issued.NotAfter}); err != nil {
			return err
		}
		if err := q.SetK8sClusterRegistered(ctx, sqlc.SetK8sClusterRegisteredParams{ID: clusterID, Version: "", Distribution: "other"}); err != nil {
			return err
		}
		keySet, err = s.ca.SignKeySet(&agentv1.SigningKeySet{AgentId: agentID.String(), IssuedAt: timestamppb.New(s.now()), Keys: s.signer.PublicKeys()})
		if err != nil {
			return err
		}
		retiredIDs := make([]string, 0, len(retired))
		for _, r := range retired {
			retiredIDs = append(retiredIDs, r.String())
		}
		return s.audit.WriteTx(ctx, tx, audit.Entry{Actor: "agent:" + agentID.String(), IP: ip, Action: "cluster_agent.register",
			TargetKind: "k8s_cluster", TargetID: clusterID.String(), Result: audit.ResultOK,
			Details: map[string]any{"agent_id": agentID.String(), "pod_name": podName, "cert_serial": issued.Serial,
				"import_token_id": tok.ID.String(), "retired_agents": retiredIDs, "revoked_certs": revoked}})
	})
	if errors.Is(err, errTokenInvalid) {
		return nil, fail(connect.CodeUnauthenticated, errTokenInvalid.Error(), map[string]any{"pod_name": podName})
	}
	if err != nil {
		s.log.Error("cluster agent registration failed", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("registration failed"))
	}
	s.log.Info("cluster agent registered", "cluster_id", clusterID, "agent_id", agentID, "ip", ip)
	if s.opts.OnRegistered != nil {
		s.opts.OnRegistered(clusterID, agentID)
	}
	return connect.NewResponse(&agentv1.RegisterResponse{
		AgentId: agentID.String(), CertificatePem: issued.PEM, CaBundlePem: s.ca.CertPEM(),
		GatewayEndpoint: s.opts.GatewayEndpoint, SignedSigningKeys: keySet,
	}), nil
}

// CleanupTokens deletes used and expired import tokens older than retention.
func (s *Service) CleanupTokens(ctx context.Context, retention time.Duration) (int64, error) {
	return sqlc.New(s.pool).DeleteStaleImportTokens(ctx, s.now().Add(-retention))
}

// Dispatch returns an EnrollmentService handler that sends cluster agent
// registrations (kind AGENT_KIND_CLUSTER) to cluster and everything else to
// node (the existing *enroll.Service). Mount it instead of node:
//
//	agentv1connect.NewEnrollmentServiceHandler(importer.Dispatch(enrollSvc, importSvc), opts...)
func Dispatch(node agentv1connect.EnrollmentServiceHandler, cluster *Service) agentv1connect.EnrollmentServiceHandler {
	return dispatcher{node: node, cluster: cluster}
}

type dispatcher struct {
	agentv1connect.UnimplementedEnrollmentServiceHandler
	node    agentv1connect.EnrollmentServiceHandler
	cluster *Service
}

func (d dispatcher) Register(ctx context.Context, req *connect.Request[agentv1.RegisterRequest]) (*connect.Response[agentv1.RegisterResponse], error) {
	if req.Msg.GetKind() == agentv1.AgentKind_AGENT_KIND_CLUSTER {
		return d.cluster.Register(ctx, req)
	}
	return d.node.Register(ctx, req)
}
