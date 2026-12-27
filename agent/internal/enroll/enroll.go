// Package enroll registers the agent with the panel using a one-time token.
//
// Flow (docs/ARCHITECTURE.md 4.1): generate an Ed25519 key locally, send a CSR
// together with the token and the inventory to EnrollmentService.Register,
// verify the response against the pinned CA fingerprint and persist key,
// certificate, CA bundle and identity in the state directory.
//
// Trust in the panel's HTTPS endpoint: the connection is accepted if the
// server certificate verifies against the system roots (public certificate,
// e.g. ACME) OR if it chains to a certificate in the presented chain whose
// SHA-256 fingerprint equals the pinned --ca fingerprint (panel certificate
// issued by the internal ZenitDeck CA). Merely presenting the pinned CA
// certificate is not enough: the leaf must be signed by it and be valid for
// the requested host name.
package enroll

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/protosafe"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
)

// Options configures an enrollment.
type Options struct {
	// PanelURL is the https base URL of the panel.
	PanelURL string
	// Token is the one-time enrollment token.
	Token string
	// CAFingerprint is the pinned CA fingerprint ("sha256:<hex>").
	CAFingerprint string
	// Inventory is sent to the panel along with the CSR.
	Inventory *agentv1.Inventory
	// Store receives the identity on success.
	Store *identity.Store
	// SystemRoots overrides the system trust store (nil = system roots).
	// Intended for tests.
	SystemRoots *x509.CertPool
	// Timeout bounds the whole registration call; zero means 60s.
	Timeout time.Duration
}

// Result describes a successful enrollment.
type Result struct {
	AgentID         string
	GatewayEndpoint string
	CertNotAfter    time.Time
	// SigningKeys are the action signing keys from the CA-signed key set.
	SigningKeys []*agentv1.SigningKey
	// SigningKeysIssuedAt is the issued_at of that set (rollback protection).
	SigningKeysIssuedAt time.Time
}

// Enroll performs the registration. Nothing is written to the state
// directory unless the panel response passed all checks.
func Enroll(ctx context.Context, opts Options) (*Result, error) {
	if err := config.ValidateEnrollURL(opts.PanelURL); err != nil {
		return nil, fmt.Errorf("panel URL: %w", err)
	}
	if !config.ValidFingerprint(opts.CAFingerprint) {
		return nil, errors.New(`CA fingerprint must have the form "sha256:<64 hex digits>"`)
	}
	if strings.TrimSpace(opts.Token) == "" {
		return nil, errors.New("enrollment token is empty")
	}
	if opts.Store == nil {
		return nil, errors.New("no identity store")
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	key, err := identity.NewKey()
	if err != nil {
		return nil, err
	}
	hostname := opts.Inventory.GetHostname()
	csr, err := identity.CreateCSR(key, firstNonEmpty(hostname, "zenitdeck-agent"))
	if err != nil {
		return nil, err
	}

	httpClient, err := NewHTTPClient(opts.PanelURL, opts.CAFingerprint, opts.SystemRoots)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()
	client := agentv1connect.NewEnrollmentServiceClient(httpClient, strings.TrimRight(opts.PanelURL, "/"))
	req := &agentv1.RegisterRequest{
		Token:     opts.Token,
		CsrPem:    csr,
		Kind:      agentv1.AgentKind_AGENT_KIND_NODE,
		Inventory: opts.Inventory,
	}
	// Inventory text comes from the host; invalid UTF-8 would fail the
	// request encoding and make enrollment impossible.
	protosafe.FixUTF8(req)
	resp, err := client.Register(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, fmt.Errorf("register: %w", err)
	}

	checked, err := CheckResponse(resp.Msg, key, opts.CAFingerprint)
	if err != nil {
		return nil, err
	}

	// Persist. identity.json is written last: it marks the agent as enrolled.
	st := opts.Store
	if err := st.SaveKey(key); err != nil {
		return nil, err
	}
	if err := st.SaveCertificate(resp.Msg.GetCertificatePem()); err != nil {
		return nil, err
	}
	if err := st.SaveCABundle(resp.Msg.GetCaBundlePem()); err != nil {
		return nil, err
	}
	if err := st.SaveIdentity(identity.Identity{
		AgentID:             resp.Msg.GetAgentId(),
		SigningKeys:         identity.SigningKeysFromProto(checked.SigningKeys),
		SigningKeysIssuedAt: checked.SigningKeysIssuedAt,
	}); err != nil {
		return nil, err
	}
	return checked, nil
}

// CheckResponse validates a RegisterResponse:
//   - the CA bundle contains a certificate matching the pinned fingerprint,
//   - the client certificate belongs to key, chains to the pinned CA, is valid
//     for client authentication and is issued for the returned agent_id,
//   - the gateway endpoint has the form host:port,
//   - the action signing key set is signed with the key of the pinned CA,
//     addressed to agent_id and holds at least one valid key. The HTTPS
//     channel of the enrollment may be only publicly trusted, so the agent's
//     root of trust for actions must not depend on it (SECURITY.md 4.1/4.2).
func CheckResponse(resp *agentv1.RegisterResponse, key ed25519.PrivateKey, fingerprint string) (*Result, error) {
	if resp.GetAgentId() == "" {
		return nil, errors.New("panel response without agent id")
	}
	bundle, err := security.ParseCertificatesPEM(resp.GetCaBundlePem())
	if err != nil {
		return nil, fmt.Errorf("CA bundle: %w", err)
	}
	pool, err := identity.PinnedPool(bundle, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("aborting enrollment: %w", err)
	}
	cert, err := identity.ParseClientCertificate(resp.GetCertificatePem(), key)
	if err != nil {
		return nil, err
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, fmt.Errorf("client certificate not issued by the pinned CA: %w", err)
	}
	if cert.Subject.CommonName != resp.GetAgentId() {
		return nil, fmt.Errorf("client certificate subject %q does not match agent id %q", cert.Subject.CommonName, resp.GetAgentId())
	}
	if err := config.ValidateEndpoint(resp.GetGatewayEndpoint()); err != nil {
		return nil, fmt.Errorf("gateway endpoint %q: %w", resp.GetGatewayEndpoint(), err)
	}
	set, err := verifyCAKeySet(bundle, fingerprint, resp.GetSignedSigningKeys(), resp.GetAgentId())
	if err != nil {
		return nil, fmt.Errorf("signing keys: %w", err)
	}
	return &Result{
		AgentID: resp.GetAgentId(), GatewayEndpoint: resp.GetGatewayEndpoint(), CertNotAfter: cert.NotAfter,
		SigningKeys: set.GetKeys(), SigningKeysIssuedAt: set.GetIssuedAt().AsTime(),
	}, nil
}

// verifyCAKeySet verifies a signing key set signed with the key of the CA
// certificate in bundle that matches the pinned fingerprint.
func verifyCAKeySet(bundle []*x509.Certificate, fingerprint string, sk *agentv1.SignedKeySet, agentID string) (*agentv1.SigningKeySet, error) {
	if sk == nil {
		return nil, errors.New("panel response without signed signing keys")
	}
	for _, c := range bundle {
		if !security.FingerprintMatches(c.Raw, fingerprint) {
			continue
		}
		pub, ok := c.PublicKey.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("pinned CA does not use an Ed25519 key")
		}
		v, err := security.NewVerifier([]*agentv1.SigningKey{{KeyId: sk.GetKeyId(), PublicKey: pub}})
		if err != nil {
			return nil, err
		}
		if !security.FingerprintMatches(c.Raw, sk.GetKeyId()) {
			return nil, fmt.Errorf("key set signed by %q, not by the pinned CA", sk.GetKeyId())
		}
		return v.VerifyKeySet(sk, agentID)
	}
	return nil, fmt.Errorf("no certificate in CA bundle matches pinned fingerprint %s", fingerprint)
}

// NewHTTPClient returns an HTTP client for the panel's public endpoint that
// applies the trust rules described in the package documentation.
func NewHTTPClient(panelURL, fingerprint string, systemRoots *x509.CertPool) (*http.Client, error) {
	u, err := url.Parse(panelURL)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
		// Standard verification is replaced by VerifyConnection below, which
		// performs full chain and host name verification against either the
		// system roots or the pinned CA.
		InsecureSkipVerify: true, //nolint:gosec // verified in VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			return VerifyPeer(cs.PeerCertificates, host, fingerprint, systemRoots)
		},
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			const maxRedirects = 5
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			origURL := u
			prevURL := u
			if len(via) > 0 {
				origURL = via[0].URL
				prevURL = via[len(via)-1].URL
			}
			origScheme := strings.ToLower(origURL.Scheme)
			prevScheme := strings.ToLower(prevURL.Scheme)
			reqScheme := strings.ToLower(req.URL.Scheme)
			if prevScheme == "https" && reqScheme != "https" {
				return fmt.Errorf("refusing redirect from https to %s", reqScheme)
			}
			if reqScheme != "https" && !(origScheme == "http" && reqScheme == "http") {
				return fmt.Errorf("refusing redirect to non-https scheme %q", reqScheme)
			}
			if !sameOrigin(origURL, req.URL) || !sameOrigin(prevURL, req.URL) {
				if req.Method != http.MethodGet && req.Method != http.MethodHead {
					return errors.New("refusing cross-origin redirect for non-idempotent request")
				}
				stripSensitiveHeaders(req.Header)
			}
			return nil
		},
	}
	return client, nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func stripSensitiveHeaders(h http.Header) {
	for k := range h {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "authorization") ||
			strings.Contains(lk, "cookie") ||
			strings.Contains(lk, "token") ||
			lk == "x-api-key" ||
			lk == "api-key" {
			h.Del(k)
		}
	}
}

// VerifyPeer accepts the presented chain if the leaf verifies for host against
// systemRoots (nil = system trust store), or against a certificate of the
// presented chain that matches the pinned fingerprint.
func VerifyPeer(chain []*x509.Certificate, host, fingerprint string, systemRoots *x509.CertPool) error {
	if len(chain) == 0 {
		return errors.New("server presented no certificate")
	}
	leaf := chain[0]
	intermediates := x509.NewCertPool()
	for _, c := range chain[1:] {
		intermediates.AddCert(c)
	}
	opts := x509.VerifyOptions{DNSName: host, Roots: systemRoots, Intermediates: intermediates}
	sysErr := func() error { _, err := leaf.Verify(opts); return err }()
	if sysErr == nil {
		return nil
	}
	for _, c := range chain {
		if !security.FingerprintMatches(c.Raw, fingerprint) {
			continue
		}
		pinned := x509.NewCertPool()
		pinned.AddCert(c)
		opts.Roots = pinned
		if _, err := leaf.Verify(opts); err != nil {
			return fmt.Errorf("server certificate does not verify against the pinned CA: %w", err)
		}
		return nil
	}
	return fmt.Errorf("server certificate is neither publicly trusted (%w) nor issued by the pinned CA %s", sysErr, fingerprint)
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
