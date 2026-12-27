// Package enroll registers the cluster agent with the panel
// (EnrollmentService.Register, kind AGENT_KIND_CLUSTER; docs/ARCHITECTURE.md 4.2).
//
// The trust rules are the same as for the node agent: the HTTPS endpoint of
// the panel is accepted if it is publicly trusted or chains to the pinned CA;
// the response itself (client certificate, CA bundle, signed signing key set)
// is only accepted if it is anchored in the pinned CA fingerprint.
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

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
)

// Options configures a registration.
type Options struct {
	PanelURL      string
	Token         string
	CAFingerprint string
	ClusterID     string
	// Inventory is sent along (hostname = pod name, arch, ...). Optional.
	Inventory *agentv1.Inventory
	// SystemRoots overrides the system trust store (tests).
	SystemRoots *x509.CertPool
	Timeout     time.Duration
}

// Enroll generates a key, registers and returns the verified material. It
// persists nothing; the caller stores the result in the Secret.
func Enroll(ctx context.Context, opts Options) (*identity.Material, error) {
	if err := config.ValidatePanelURL(opts.PanelURL); err != nil {
		return nil, fmt.Errorf("panel URL: %w", err)
	}
	if !config.ValidFingerprint(opts.CAFingerprint) {
		return nil, errors.New(`CA fingerprint must have the form "sha256:<64 hex digits>"`)
	}
	if strings.TrimSpace(opts.Token) == "" {
		return nil, errors.New("enrollment token is empty")
	}
	if !config.ValidClusterID(opts.ClusterID) {
		return nil, errors.New("invalid cluster id")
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
	csr, err := identity.CreateCSR(key, "zenitdeck-cluster-agent")
	if err != nil {
		return nil, err
	}
	httpClient, err := NewHTTPClient(opts.PanelURL, opts.CAFingerprint, opts.SystemRoots)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()
	client := agentv1connect.NewEnrollmentServiceClient(httpClient, strings.TrimRight(opts.PanelURL, "/"))
	resp, err := client.Register(ctx, connect.NewRequest(&agentv1.RegisterRequest{
		Token:     opts.Token,
		CsrPem:    csr,
		Kind:      agentv1.AgentKind_AGENT_KIND_CLUSTER,
		Inventory: opts.Inventory,
	}))
	if err != nil {
		return nil, fmt.Errorf("register: %w", err)
	}
	return CheckResponse(resp.Msg, key, opts.CAFingerprint, opts.ClusterID)
}

// CheckResponse validates a RegisterResponse (see package documentation) and
// returns the material to persist.
func CheckResponse(resp *agentv1.RegisterResponse, key ed25519.PrivateKey, fingerprint, clusterID string) (*identity.Material, error) {
	if resp.GetAgentId() == "" {
		return nil, errors.New("panel response without agent id")
	}
	bundle, err := security.ParseCertificatesPEM(resp.GetCaBundlePem())
	if err != nil {
		return nil, fmt.Errorf("CA bundle: %w", err)
	}
	pool, err := identity.PinnedPool(bundle, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("aborting registration: %w", err)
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
	return &identity.Material{
		Key:     key,
		CertPEM: resp.GetCertificatePem(),
		CAPEM:   resp.GetCaBundlePem(),
		Identity: identity.Identity{
			AgentID:             resp.GetAgentId(),
			ClusterID:           clusterID,
			GatewayEndpoint:     resp.GetGatewayEndpoint(),
			SigningKeys:         identity.SigningKeysFromProto(set.GetKeys()),
			SigningKeysIssuedAt: set.GetIssuedAt().AsTime(),
		},
	}, nil
}

func verifyCAKeySet(bundle []*x509.Certificate, fingerprint string, sk *agentv1.SignedKeySet, agentID string) (*agentv1.SigningKeySet, error) {
	if sk == nil {
		return nil, errors.New("panel response without signed signing keys")
	}
	if !security.FingerprintMatches(caDER(bundle, fingerprint), sk.GetKeyId()) {
		return nil, fmt.Errorf("key set signed by %q, not by the pinned CA", sk.GetKeyId())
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
		return v.VerifyKeySet(sk, agentID)
	}
	return nil, fmt.Errorf("no certificate in CA bundle matches pinned fingerprint %s", fingerprint)
}

func caDER(bundle []*x509.Certificate, fingerprint string) []byte {
	for _, c := range bundle {
		if security.FingerprintMatches(c.Raw, fingerprint) {
			return c.Raw
		}
	}
	return nil
}

// NewHTTPClient returns an HTTP client for the panel's public endpoint.
func NewHTTPClient(panelURL, fingerprint string, systemRoots *x509.CertPool) (*http.Client, error) {
	u, err := url.Parse(panelURL)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
		// Replaced by VerifyConnection (full chain + host name verification
		// against the system roots or the pinned CA).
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
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			const maxRedirects = 5
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			if req == nil || req.URL == nil {
				return errors.New("refusing redirect without target URL")
			}
			origURL := u
			prevURL := u
			if len(via) > 0 {
				origURL = via[0].URL
				prevURL = via[len(via)-1].URL
			}
			baseScheme := strings.ToLower(u.Scheme)
			origScheme := strings.ToLower(origURL.Scheme)
			prevScheme := strings.ToLower(prevURL.Scheme)
			reqScheme := strings.ToLower(req.URL.Scheme)
			if prevScheme == "https" && reqScheme != "https" {
				return fmt.Errorf("refusing redirect from https to %s", reqScheme)
			}
			if baseScheme == "https" && reqScheme != "https" {
				return fmt.Errorf("refusing redirect from https to %s", reqScheme)
			}
			if reqScheme != "https" && !(baseScheme == "http" && origScheme == "http" && reqScheme == "http") {
				return fmt.Errorf("refusing redirect to non-https scheme %q", reqScheme)
			}
			if !sameOrigin(u, req.URL) || !sameOrigin(origURL, req.URL) || !sameOrigin(prevURL, req.URL) {
				stripSensitiveHeaders(req.Header)
			}
			return nil
		},
	}, nil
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
			strings.Contains(lk, "api-key") {
			h.Del(k)
		}
	}
}

// VerifyPeer accepts the chain if the leaf verifies for host against
// systemRoots (nil = system store) or against a presented certificate that
// matches the pinned fingerprint.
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
	_, sysErr := leaf.Verify(opts)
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
