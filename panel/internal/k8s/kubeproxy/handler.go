package kubeproxy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/ratelimit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
)

// PathPrefix is the route of the proxy: /k8s/clusters/<cluster-id>/<api path>.
const PathPrefix = "/k8s/clusters/"

// AuditAction is the audit action of proxied non-read requests.
const AuditAction = "k8s.proxy.request"

// ErrUnauthenticated is returned for unknown, revoked or expired tokens and
// for tokens of disabled, locked or deleted users.
var ErrUnauthenticated = errors.New("unauthenticated")

// Auth is an authenticated kubeconfig token.
type Auth struct {
	TokenID     uuid.UUID
	UserID      uuid.UUID
	ClusterID   uuid.UUID
	ExpiresAt   time.Time
	Username    string
	Role        string
	ClusterName string
	AgentMode   string
}

// Store authenticates tokens.
type Store interface {
	// Authenticate returns the token with the given hash or
	// ErrUnauthenticated.
	Authenticate(ctx context.Context, hash []byte) (Auth, error)
	// Touch records the use of a token (throttled by the query).
	Touch(ctx context.Context, tokenID uuid.UUID) error
}

// Auditor writes audit records (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

// DBStore is the PostgreSQL Store.
type DBStore struct{ Pool *pgxpool.Pool }

// Authenticate implements Store.
func (s DBStore) Authenticate(ctx context.Context, hash []byte) (Auth, error) {
	r, err := sqlc.New(s.Pool).AuthenticateKubeconfigToken(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return Auth{}, ErrUnauthenticated
	}
	if err != nil {
		return Auth{}, err
	}
	return Auth{TokenID: r.ID, UserID: r.UserID, ClusterID: r.K8sClusterID, ExpiresAt: r.ExpiresAt,
		Username: r.Username, Role: r.Role, ClusterName: r.ClusterName, AgentMode: r.AgentMode}, nil
}

// Touch implements Store.
func (s DBStore) Touch(ctx context.Context, id uuid.UUID) error {
	return sqlc.New(s.Pool).TouchKubeconfigToken(ctx, id)
}

// Handler serves /k8s/clusters/<id>/...
type Handler struct {
	store   Store
	dialer  tunnel.Dialer
	audit   Auditor
	log     *slog.Logger
	cfg     k8sconfig.Config
	limiter *ratelimit.Limiter
	now     func() time.Time

	mu           sync.Mutex
	streams      map[uuid.UUID]int
	authInFlight map[string]int
}

// New returns the handler. cfg should have been validated.
func New(store Store, dialer tunnel.Dialer, al Auditor, log *slog.Logger, cfg k8sconfig.Config) *Handler {
	if log == nil {
		log = slog.Default()
	}
	def := k8sconfig.Default()
	if cfg.ProxyAuthRateLimit.Every.Duration <= 0 || cfg.ProxyAuthRateLimit.Burst < 1 {
		cfg.ProxyAuthRateLimit = def.ProxyAuthRateLimit
	}
	if cfg.ProxyMaxStreamsPerUser <= 0 {
		cfg.ProxyMaxStreamsPerUser = def.ProxyMaxStreamsPerUser
	}
	if cfg.ProxyMaxRequestBytes <= 0 {
		cfg.ProxyMaxRequestBytes = def.ProxyMaxRequestBytes
	}
	if cfg.ProxyResponseHeaderTimeout.Duration <= 0 {
		cfg.ProxyResponseHeaderTimeout = def.ProxyResponseHeaderTimeout
	}
	if cfg.ProxyRecheckInterval.Duration <= 0 {
		cfg.ProxyRecheckInterval = def.ProxyRecheckInterval
	}
	maxKeys := cfg.ProxyAuthRateLimit.MaxKeys
	if maxKeys <= 0 {
		maxKeys = ratelimit.DefaultMaxKeys
	}
	return &Handler{store: store, dialer: dialer, audit: al, log: log, cfg: cfg,
		limiter: ratelimit.NewWithMax(cfg.ProxyAuthRateLimit.Every.Duration, cfg.ProxyAuthRateLimit.Burst, maxKeys),
		now:     time.Now, streams: map[uuid.UUID]int{}, authInFlight: map[string]int{}}
}

// selfReviewRe matches the self subject reviews kubectl auth can-i / whoami
// create: POST requests that do not change the cluster.
var selfReviewRe = regexp.MustCompile(`^/apis/(authorization|authentication)\.k8s\.io/v1[a-z0-9]*/(selfsubjectaccessreviews|selfsubjectrulesreviews|selfsubjectreviews)$`)

// IsRead reports whether a proxied request only reads (no audit, allowed on
// read-only clusters): tunnel.IsReadRequest plus the self subject reviews.
func IsRead(r *http.Request, apiPath string) bool {
	if r.Method == http.MethodPost && !isUpgrade(r) && selfReviewRe.MatchString(apiPath) {
		return true
	}
	if isUpgradePath(apiPath) {
		return false
	}
	return tunnel.IsReadRequest(r)
}

func isUpgradePath(apiPath string) bool {
	for _, sub := range []string{"/exec", "/attach", "/portforward", "/proxy"} {
		if strings.HasSuffix(apiPath, sub) || strings.Contains(apiPath, sub+"/") {
			return true
		}
	}
	return false
}

func isAllowedUpgrade(r *http.Request, apiPath string) bool {
	return isUpgrade(r) && strings.TrimSpace(r.Header.Get("Upgrade")) != "" && isUpgradePath(apiPath)
}

// splitPath returns the cluster id and the API path (escaped and unescaped).
func splitPath(u *url.URL) (uuid.UUID, string, string, error) {
	esc := u.EscapedPath()
	if !strings.HasPrefix(esc, PathPrefix) {
		return uuid.Nil, "", "", errors.New("not a proxy path")
	}
	rest := esc[len(PathPrefix):]
	idPart, apiEsc, _ := strings.Cut(rest, "/")
	id, err := uuid.Parse(idPart)
	if err != nil || len(idPart) != 36 || strings.ToLower(idPart) != idPart {
		return uuid.Nil, "", "", errors.New("invalid cluster id")
	}
	apiEsc = "/" + apiEsc
	api, err := url.PathUnescape(apiEsc)
	if err != nil {
		return uuid.Nil, "", "", errors.New("invalid path")
	}
	for _, seg := range strings.Split(api, "/") {
		if seg == "." || seg == ".." {
			return uuid.Nil, "", "", errors.New("invalid path")
		}
	}
	return id, api, apiEsc, nil
}

// bearer extracts a well-formed token from the Authorization header.
func bearer(r *http.Request) (string, bool) {
	h := r.Header.Values("Authorization")
	if len(h) != 1 {
		return "", false
	}
	scheme, tok, ok := strings.Cut(h[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	return tok, ValidTokenFormat(tok)
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ip := web.ClientIP(r.Context())
	if ip == "" {
		ip = r.RemoteAddr
		if host, _, err := net.SplitHostPort(ip); err == nil {
			ip = host
		}
	}
	clusterID, apiPath, apiEsc, err := splitPath(r.URL)
	if err != nil {
		writeStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	clientKey := ratelimit.ClientKey(ip)
	// Reject already rate-limited client IPs before touching PostgreSQL so
	// unauthenticated floods cannot exhaust database connections. Legitimate
	// clients only consume failure budget on failed auth (matching apitokens),
	// while concurrent in-flight DB lookups per IP are capped at Burst.
	if h.limiter.Exhausted(clientKey) {
		w.Header().Set("Retry-After", "1")
		writeStatus(w, http.StatusTooManyRequests, "TooManyRequests", "too many failed authentications")
		return
	}
	tok, ok := bearer(r)
	if !ok {
		if !h.limiter.Allow(clientKey) {
			w.Header().Set("Retry-After", "1")
			writeStatus(w, http.StatusTooManyRequests, "TooManyRequests", "too many failed authentications")
			return
		}
		writeStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}
	if !h.acquireAuth(clientKey) {
		w.Header().Set("Retry-After", "1")
		writeStatus(w, http.StatusTooManyRequests, "TooManyRequests", "too many failed authentications")
		return
	}
	a, err := h.store.Authenticate(r.Context(), HashToken(tok))
	h.releaseAuth(clientKey)
	if err != nil && !errors.Is(err, ErrUnauthenticated) {
		h.log.Error("kubeconfig token lookup failed", "err", err)
		writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable", "authentication unavailable")
		return
	}
	// The token is bound to the cluster: a token of another cluster is
	// treated like an unknown one.
	if err != nil || a.ClusterID != clusterID {
		if !h.limiter.Allow(clientKey) {
			w.Header().Set("Retry-After", "1")
			writeStatus(w, http.StatusTooManyRequests, "TooManyRequests", "too many failed authentications")
			return
		}
		writeStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}

	read := IsRead(r, apiPath)
	allowedUpgrade := isAllowedUpgrade(r, apiPath)
	entry := audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: a.UserID, Valid: true}, Actor: a.Username, IP: ip,
		Action: AuditAction, TargetKind: "k8s_cluster", TargetID: clusterID.String(),
		Details: map[string]any{"method": r.Method, "path": truncate(apiPath, 512), "token_id": a.TokenID.String(),
			"cluster": a.ClusterName, "upgrade": allowedUpgrade},
	}
	deny := func(code int, reason, msg string) {
		if !read {
			entry.Result, entry.Error = audit.ResultDenied, msg
			entry.Details["status"] = code
			h.writeAudit(r.Context(), entry)
		}
		writeStatus(w, code, reason, msg)
	}
	if a.AgentMode == "readonly" && !read {
		deny(http.StatusForbidden, "Forbidden", "the cluster is imported read-only")
		return
	}
	ident, err := tunnel.UserIdentity(a.Username, []string{a.Role})
	if err != nil {
		deny(http.StatusForbidden, "Forbidden", "user cannot be mapped to Kubernetes: "+err.Error())
		return
	}
	if !h.acquire(a.UserID) {
		deny(http.StatusTooManyRequests, "TooManyRequests", "too many concurrent requests of this user")
		return
	}
	defer h.release(a.UserID)

	tctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	if err := h.store.Touch(tctx, a.TokenID); err != nil {
		h.log.Warn("kubeconfig token touch failed", "err", err)
	}
	cancel()

	// The request ends when the token expires or stops being valid.
	ctx, cancelReq := context.WithDeadline(r.Context(), a.ExpiresAt)
	defer cancelReq()
	go h.recheck(ctx, cancelReq, tok, a)

	if r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, h.cfg.ProxyMaxRequestBytes)
	}
	var (
		status int
		perr   error
	)
	rp := &httputil.ReverseProxy{
		Transport: &tunnel.Transport{Dialer: h.dialer, ClusterID: clusterID, Identity: ident,
			ResponseHeaderTimeout: h.cfg.ProxyResponseHeaderTimeout.Duration},
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host = "http", tunnel.Host(clusterID)
			out.URL.Path, out.URL.RawPath = apiPath, ""
			if apiEsc != apiPath {
				out.URL.RawPath = apiEsc
			}
			out.Host = tunnel.Host(clusterID)
			for k := range out.Header {
				lk := strings.ToLower(k)
				if lk == "authorization" || lk == "cookie" || strings.HasPrefix(lk, "impersonate-") ||
					strings.HasPrefix(lk, "x-forwarded-") || strings.HasPrefix(lk, "x-remote-") || lk == "forwarded" {
					out.Header.Del(k)
				}
			}
			if !allowedUpgrade {
				out.Header.Del("Upgrade")
				stripUpgradeConnection(out.Header)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			status = resp.StatusCode
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			perr = err
			code, reason, msg := errorStatus(err)
			h.log.Warn("kubeconfig proxy request failed", "cluster", clusterID, "user", a.Username, "status", code, "err", err)
			status = code
			writeStatus(w, code, reason, msg)
		},
		ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelDebug),
	}
	if !read {
		// Audited once the response status is known (for exec/attach and
		// port-forward: after the upgrade); streams are not held back.
		rp.ModifyResponse = func(resp *http.Response) error {
			status = resp.StatusCode
			h.auditResult(r.Context(), entry, status, nil)
			return nil
		}
		eh := rp.ErrorHandler
		rp.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
			eh(w, req, err)
			if perr != nil {
				h.auditResult(r.Context(), entry, status, perr)
			}
		}
	}
	rp.ServeHTTP(w, r.WithContext(ctx))
}

// auditResult writes the audit record of a non-read request.
func (h *Handler) auditResult(ctx context.Context, e audit.Entry, status int, err error) {
	e.Details["status"] = status
	switch {
	case err != nil:
		e.Result, e.Error = audit.ResultError, err.Error()
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Result, e.Error = audit.ResultDenied, http.StatusText(status)
	case status >= 400:
		e.Result, e.Error = audit.ResultError, http.StatusText(status)
	default:
		e.Result = audit.ResultOK
	}
	h.writeAudit(ctx, e)
}

func (h *Handler) writeAudit(ctx context.Context, e audit.Entry) {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := h.audit.Write(actx, e); err != nil {
		h.log.Error("audit write failed", "action", e.Action, "err", err)
	}
}

// recheck ends a long-lived request when its token stops being valid
// (revoked, user disabled, locked or deleted, role or cluster changed).
func (h *Handler) recheck(ctx context.Context, cancel context.CancelFunc, tok string, a Auth) {
	t := time.NewTicker(h.cfg.ProxyRecheckInterval.Duration)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cur, err := h.store.Authenticate(ctx, HashToken(tok))
		if err != nil && !errors.Is(err, ErrUnauthenticated) {
			if ctx.Err() == nil {
				h.log.Warn("kubeconfig token re-check failed", "err", err)
			}
			continue // transient database error: keep the stream
		}
		if err != nil || cur.ClusterID != a.ClusterID || cur.Role != a.Role || cur.Username != a.Username || cur.AgentMode != a.AgentMode {
			h.log.Info("ending kubeconfig proxy stream: token no longer valid", "user", a.Username, "token_id", a.TokenID)
			cancel()
			return
		}
	}
}

func (h *Handler) acquire(user uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streams[user] >= h.cfg.ProxyMaxStreamsPerUser {
		return false
	}
	h.streams[user]++
	return true
}

func (h *Handler) release(user uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streams[user] <= 1 {
		delete(h.streams, user)
		return
	}
	h.streams[user]--
}

func (h *Handler) acquireAuth(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.authInFlight[key] >= h.cfg.ProxyAuthRateLimit.Burst {
		return false
	}
	h.authInFlight[key]++
	return true
}

func (h *Handler) releaseAuth(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.authInFlight[key] <= 1 {
		delete(h.authInFlight, key)
		return
	}
	h.authInFlight[key]--
}

func stripUpgradeConnection(h http.Header) {
	vals := h.Values("Connection")
	if len(vals) == 0 {
		return
	}
	var kept []string
	for _, v := range vals {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok != "" && !strings.EqualFold(tok, "upgrade") {
				kept = append(kept, tok)
			}
		}
	}
	h.Del("Connection")
	if len(kept) > 0 {
		h.Set("Connection", strings.Join(kept, ", "))
	}
}

// errorStatus maps tunnel errors to an HTTP status.
func errorStatus(err error) (int, string, string) {
	switch {
	case errors.Is(err, tunnel.ErrNotConnected), errors.Is(err, tunnel.ErrDisconnected):
		return http.StatusServiceUnavailable, "ServiceUnavailable", "the cluster agent is not connected"
	case errors.Is(err, tunnel.ErrTooManyTunnels):
		return http.StatusTooManyRequests, "TooManyRequests", "too many open tunnels to this cluster"
	case errors.Is(err, tunnel.ErrRejected):
		return http.StatusForbidden, "Forbidden", "the cluster agent rejected the request"
	case errors.Is(err, tunnel.ErrOpenTimeout), errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "Timeout", "timeout waiting for the cluster"
	case errors.Is(err, context.Canceled):
		return http.StatusBadGateway, "InternalError", "request canceled"
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "request body too large"
	}
	return http.StatusBadGateway, "InternalError", "cluster unreachable"
}

func isUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Connection") {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), "upgrade") {
				return true
			}
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// writeStatus writes a Kubernetes Status object (what kubectl expects).
func writeStatus(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="zenitdeck"`)
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": "Status", "apiVersion": "v1", "metadata": map[string]any{},
		"status": "Failure", "message": msg, "reason": reason, "code": code,
	})
}
