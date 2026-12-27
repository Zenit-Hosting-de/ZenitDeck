// Package kubeproxy is the authenticating reverse proxy of the cluster agent
// to the local Kubernetes API server (docs/ARCHITECTURE.md 5.1).
//
// For every tunneled request it
//   - removes Authorization, Proxy-Authorization, all Impersonate-* and
//     X-Remote-* headers of the incoming request (the agent never takes
//     identity information from the HTTP request),
//   - sets the agent's own ServiceAccount token (projected, re-read on rotation),
//   - sets Impersonate-User / Impersonate-Group from the verified, signed
//     tunnel header (tunnelauth.Grant),
//   - for background access (no impersonation) and in readonly agent mode
//     only lets reads through: GET/HEAD without protocol upgrade and without
//     the exec/attach/portforward/proxy subresources,
//   - refuses background access to core/v1 Secrets: the agent's own
//     ServiceAccount may read its Secret (private key, certificate), which
//     must never leave the cluster through a tunnel,
//   - bounds the request body (MaxRequestBodyBytes),
//   - forwards over TLS with the in-cluster CA, including SPDY/WebSocket
//     upgrades (exec, attach, port-forward) and streaming responses (watch, logs).
package kubeproxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/tunnelauth"
)

// TokenSource returns the current bearer token of the agent's ServiceAccount.
type TokenSource interface {
	Token() (string, error)
}

// Options configures a Proxy.
type Options struct {
	// Target is the API server URL (https://kubernetes.default.svc).
	Target *url.URL
	// RootCAs verifies the API server (in-cluster CA).
	RootCAs *x509.CertPool
	Token   TokenSource
	// ReadOnlyMode refuses every non-read request (agent mode "readonly").
	ReadOnlyMode bool
	// Transport overrides the upstream transport (tests); nil builds one.
	Transport http.RoundTripper
	Logger    *slog.Logger
	// MaxRequestBodyBytes bounds the body of a tunneled request (0 =
	// DefaultMaxRequestBodyBytes). Upgraded streams (exec, attach,
	// port-forward) are not request bodies and are not affected.
	MaxRequestBodyBytes int64
}

// DefaultMaxRequestBodyBytes is well above the API server's own limit for
// object bodies (3 MiB), so it only cuts off abusive streams.
const DefaultMaxRequestBodyBytes int64 = 16 << 20

// Proxy is an http.Handler. The tunnel grant must be in the request context
// (tunnelauth.WithGrant); requests without grant are refused.
type Proxy struct {
	opts Options
	rp   *httputil.ReverseProxy
	log  *slog.Logger
}

// New returns a Proxy.
func New(opts Options) (*Proxy, error) {
	if opts.Target == nil || opts.Target.Scheme != "https" || opts.Target.Host == "" {
		return nil, errors.New("kubeproxy: target must be an https URL")
	}
	if opts.Token == nil {
		return nil, errors.New("kubeproxy: token source required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.MaxRequestBodyBytes <= 0 {
		opts.MaxRequestBodyBytes = DefaultMaxRequestBodyBytes
	}
	if opts.Transport == nil {
		if opts.RootCAs == nil {
			return nil, errors.New("kubeproxy: root CAs required")
		}
		opts.Transport = NewTransport(opts.RootCAs)
	}
	p := &Proxy{opts: opts, log: opts.Logger}
	p.rp = &httputil.ReverseProxy{
		Rewrite:        p.rewrite,
		ModifyResponse: p.modifyResponse,
		Transport:      opts.Transport,
		FlushInterval:  -1, // watch, logs: flush immediately
		ErrorHandler:   p.errorHandler,
		ErrorLog:       nil,
	}
	return p, nil
}

// NewTransport returns the upstream transport: TLS with the given roots and
// HTTP/1.1 only (protocol upgrades need HTTP/1.1).
func NewTransport(roots *x509.CertPool) *http.Transport {
	return &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		// A non-nil empty map disables HTTP/2.
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

type ctxKey struct{}

type upstreamAuth struct {
	token string
	grant *tunnelauth.Grant
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g := tunnelauth.GrantFrom(r.Context())
	if g == nil {
		writeStatus(w, http.StatusForbidden, "Forbidden", "tunnel without verified authorization")
		return
	}
	if (g.Background || p.opts.ReadOnlyMode) && !IsReadRequest(r) {
		reason := "background access is read-only"
		if p.opts.ReadOnlyMode {
			reason = "the ZenitDeck cluster agent runs in readonly mode"
		}
		p.log.Info("tunnel request refused", "stream_id", g.StreamID, "method", r.Method, "path", r.URL.Path, "reason", reason, "requested_by", g.RequestedBy)
		writeStatus(w, http.StatusForbidden, "Forbidden", reason)
		return
	}
	if g.Background && IsSecretRequest(r) {
		p.log.Warn("tunnel request refused", "stream_id", g.StreamID, "method", r.Method, "path", r.URL.Path,
			"reason", "background access to secrets", "requested_by", g.RequestedBy)
		writeStatus(w, http.StatusForbidden, "Forbidden", "background access must not read secrets")
		return
	}
	if r.ContentLength > p.opts.MaxRequestBodyBytes {
		writeStatus(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "request body too large")
		return
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, p.opts.MaxRequestBodyBytes)
	}
	tok, err := p.opts.Token.Token()
	if err != nil {
		p.log.Error("service account token unavailable", "err", err)
		writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable", "cluster agent has no service account token")
		return
	}
	ctx := r.Context()
	r = r.WithContext(contextWith(ctx, &upstreamAuth{token: tok, grant: g}))
	p.log.Debug("tunnel request", "stream_id", g.StreamID, "method", r.Method, "path", r.URL.Path, "user", g.User, "background", g.Background)
	p.rp.ServeHTTP(w, r)
}

// rewrite builds the upstream request (ReverseProxy.Rewrite: hop-by-hop and
// X-Forwarded-* headers are already removed from pr.Out).
func (p *Proxy) rewrite(pr *httputil.ProxyRequest) {
	pr.SetURL(p.opts.Target)
	pr.Out.Host = ""
	auth := authFrom(pr.In)
	allowUpgrade := auth != nil && !auth.grant.Background && !p.opts.ReadOnlyMode &&
		headerHasToken(pr.In.Header, "Connection", "upgrade") && hasCanonicalSingleUpgrade(pr.In.Header)
	stripHopByHopHeaders(pr.Out.Header, pr.In.Header, allowUpgrade)
	StripIdentityHeaders(pr.Out.Header)
	if auth == nil { // cannot happen: ServeHTTP always sets it
		pr.Out.Header.Set("Authorization", "")
		return
	}
	pr.Out.Header.Set("Authorization", "Bearer "+auth.token)
	if !auth.grant.Background {
		pr.Out.Header.Set("Impersonate-User", auth.grant.User)
		for _, grp := range auth.grant.Groups {
			pr.Out.Header.Add("Impersonate-Group", grp)
		}
	}
}

func (p *Proxy) modifyResponse(resp *http.Response) error {
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil
	}
	req := resp.Request
	if req == nil {
		_ = resp.Body.Close()
		return errors.New("unexpected protocol upgrade response")
	}
	auth := authFrom(req)
	reqUp, reqOK := singleUpgradeValue(req.Header)
	resUp, resOK := singleUpgradeValue(resp.Header)
	allowUpgrade := auth != nil && !auth.grant.Background && !p.opts.ReadOnlyMode &&
		headerHasToken(req.Header, "Connection", "upgrade") && reqOK &&
		len(req.Header["Upgrade"]) == 1 && req.Header["Upgrade"][0] == reqUp
	if !allowUpgrade || !headerHasToken(resp.Header, "Connection", "upgrade") ||
		!resOK || !strings.EqualFold(reqUp, resUp) {
		_ = resp.Body.Close()
		return errors.New("unexpected protocol upgrade response")
	}
	return nil
}

func (p *Proxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if mbe := (*http.MaxBytesError)(nil); errors.As(err, &mbe) {
		writeStatus(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "request body too large")
		return
	}
	// *url.Error carries the full upstream URL; its query can hold exec
	// commands or other sensitive arguments, so only the cause is logged.
	logErr := unwrapURLError(err)
	if errors.Is(err, context.Canceled) {
		p.log.Debug("upstream request canceled", "method", r.Method, "path", r.URL.Path, "err", logErr)
		writeStatus(w, http.StatusBadGateway, "InternalError", "request canceled")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		p.log.Warn("upstream request timed out", "method", r.Method, "path", r.URL.Path, "err", logErr)
		writeStatus(w, http.StatusGatewayTimeout, "Timeout", "timeout waiting for kubernetes API server")
		return
	}
	p.log.Warn("upstream request failed", "method", r.Method, "path", r.URL.Path, "err", logErr)
	writeStatus(w, http.StatusBadGateway, "ServiceUnavailable", "kubernetes API server unreachable")
}

// StripIdentityHeaders removes every header that could carry an identity or
// forwarding claim from the client side.
func StripIdentityHeaders(h http.Header) {
	for k := range h {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "proxy-authorization" ||
			strings.HasPrefix(lk, "impersonate-") || strings.HasPrefix(lk, "x-remote-") ||
			strings.HasPrefix(lk, "x-forwarded-") || lk == "forwarded" {
			delete(h, k)
		}
	}
}

// stripHopByHopHeaders removes RFC 7230 Section 6.1 Connection-nominated and
// standard hop-by-hop headers from out (matching header names and Connection
// tokens case-insensitively, including non-canonical map keys). When
// allowUpgrade is true and out carries a non-empty canonical Upgrade header,
// Upgrade and Connection: Upgrade are preserved.
func stripHopByHopHeaders(out, in http.Header, allowUpgrade bool) {
	nominated := map[string]bool{}
	collect := func(h http.Header) {
		for k, vals := range h {
			if !strings.EqualFold(k, "connection") {
				continue
			}
			for _, v := range vals {
				for _, tok := range strings.Split(v, ",") {
					if tok = strings.ToLower(strings.TrimSpace(tok)); tok != "" {
						nominated[tok] = true
					}
				}
			}
		}
	}
	collect(in)
	collect(out)

	keepUpgrade := allowUpgrade && hasCanonicalSingleUpgrade(out)
	for k := range out {
		lk := strings.ToLower(k)
		switch {
		case lk == "connection":
			delete(out, k)
		case lk == "upgrade":
			if !keepUpgrade || k != "Upgrade" {
				delete(out, k)
			}
		case lk == "keep-alive", lk == "proxy-authenticate", lk == "proxy-authorization",
			lk == "proxy-connection", lk == "trailer", lk == "transfer-encoding":
			delete(out, k)
		case lk == "te":
			if nominated["te"] || !isOnlyTrailers(out[k]) {
				delete(out, k)
			}
		case nominated[lk]:
			delete(out, k)
		}
	}
	if keepUpgrade {
		out.Set("Connection", "Upgrade")
	}
}

func isOnlyTrailers(vals []string) bool {
	seen := false
	for _, v := range vals {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			if !strings.EqualFold(tok, "trailers") {
				return false
			}
			seen = true
		}
	}
	return seen
}

func isPrintableASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

func unwrapURLError(err error) error {
	var ue *url.Error
	for errors.As(err, &ue) {
		if ue.Err == nil {
			break
		}
		err = ue.Err
	}
	return err
}

// Subresources that are not plain reads even with GET (they execute
// commands, open connections or reach other services).
var nonReadSubresources = map[string]bool{"exec": true, "attach": true, "portforward": true, "proxy": true}

// IsReadRequest reports whether r is a plain Kubernetes read (get, list, watch, logs).
func IsReadRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if hasHeader(r.Header, "Upgrade") || headerHasToken(r.Header, "Connection", "upgrade") {
		return false
	}
	if !canonicalPath(r.URL) {
		return false
	}
	return !nonReadSubresources[subresource(r.URL.Path)]
}

// canonicalPath reports whether u has a plain path that every party segments
// the same way: no encoded characters, no empty, "." or ".." segments and no
// backslashes. Anything else could make the API server (or a component in
// front of it) resolve a different path than the one checked here.
func canonicalPath(u *url.URL) bool {
	if u.RawPath != "" || !strings.HasPrefix(u.Path, "/") || strings.ContainsAny(u.Path, "\\") ||
		strings.Contains(u.Path, "//") || strings.Contains(u.Path, "..") {
		return false
	}
	for _, seg := range strings.Split(strings.Trim(u.Path, "/"), "/") {
		if seg == "." {
			return false
		}
	}
	return true
}

// IsSecretRequest reports whether r addresses core/v1 Secrets (a single
// Secret, a collection or a legacy watch path) or has a path that cannot be
// classified reliably.
func IsSecretRequest(r *http.Request) bool {
	if !canonicalPath(r.URL) {
		return true
	}
	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(segs) < 3 || segs[0] != "api" {
		return false
	}
	rest := segs[2:]
	if rest[0] == "watch" {
		rest = rest[1:]
	}
	if len(rest) >= 3 && rest[0] == "namespaces" {
		rest = rest[2:]
	}
	return len(rest) >= 1 && rest[0] == "secrets"
}

// subresource returns the subresource of a Kubernetes API path, or "" if none.
// The deprecated /api/v1/proxy/... form is reported as "proxy".
func subresource(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	var rest []string
	switch {
	case len(segs) >= 2 && segs[0] == "api":
		rest = segs[2:]
	case len(segs) >= 3 && segs[0] == "apis":
		rest = segs[3:]
	default:
		return ""
	}
	if len(rest) >= 1 && rest[0] == "proxy" {
		return "proxy"
	}
	if len(rest) >= 3 && rest[0] == "namespaces" {
		rest = rest[2:]
	}
	if len(rest) >= 3 {
		return rest[2]
	}
	return ""
}

func headerValues(h http.Header, name string) []string {
	var out []string
	for k, vals := range h {
		if strings.EqualFold(k, name) {
			out = append(out, vals...)
		}
	}
	return out
}

func hasHeader(h http.Header, name string) bool {
	for _, v := range headerValues(h, name) {
		if v != "" {
			return true
		}
	}
	return false
}

func singleUpgradeValue(h http.Header) (string, bool) {
	vals := headerValues(h, "Upgrade")
	if len(vals) != 1 {
		return "", false
	}
	v := vals[0]
	if strings.TrimSpace(v) == "" || strings.Contains(v, ",") || !isPrintableASCII(v) {
		return "", false
	}
	return v, true
}

func hasCanonicalSingleUpgrade(h http.Header) bool {
	up, ok := singleUpgradeValue(h)
	return ok && len(h["Upgrade"]) == 1 && h["Upgrade"][0] == up
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range headerValues(h, name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// writeStatus writes a Kubernetes metav1.Status so that client-go reports a
// meaningful error.
func writeStatus(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": "Status", "apiVersion": "v1", "metadata": map[string]any{},
		"status": "Failure", "message": "zenitdeck: " + msg, "reason": reason, "code": code,
	})
}

// FileTokenSource reads a projected ServiceAccount token from a file and
// re-reads it after Reload, so kubelet rotation takes effect. A failed
// re-read keeps the previous token.
type FileTokenSource struct {
	Path   string
	Reload time.Duration
	Now    func() time.Time

	mu     sync.Mutex
	token  string
	readAt time.Time
}

// Token implements TokenSource.
func (f *FileTokenSource) Token() (string, error) {
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && now().Sub(f.readAt) < f.Reload {
		return f.token, nil
	}
	data, err := os.ReadFile(f.Path)
	if err == nil {
		tok := strings.TrimSpace(string(data))
		if tok == "" || strings.ContainsAny(tok, " \r\n\t") {
			err = fmt.Errorf("token file %s: invalid content", f.Path)
		} else {
			f.token, f.readAt = tok, now()
			return tok, nil
		}
	}
	if f.token != "" {
		return f.token, nil
	}
	return "", err
}
