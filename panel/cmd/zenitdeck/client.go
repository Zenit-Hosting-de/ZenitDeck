package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/version"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

// Clients bundles the Connect clients the CLI uses.
type Clients struct {
	Auth      apiv1connect.AuthServiceClient
	Servers   apiv1connect.ServerServiceClient
	Units     apiv1connect.ServiceUnitServiceClient
	Updates   apiv1connect.UpdateServiceClient
	Clusters  apiv1connect.LogicalClusterServiceClient
	Rollouts  apiv1connect.RolloutServiceClient
	Alerts    apiv1connect.AlertServiceClient
	K8s       apiv1connect.KubernetesServiceClient
	Tokens    apiv1connect.APITokenServiceClient
	Playbooks apiv1connect.PlaybookServiceClient
}

// newClients creates the Connect clients for baseURL authenticating with token.
func newClients(baseURL, token string, rt http.RoundTripper) *Clients {
	hc := &http.Client{Transport: &bearerTransport{base: rt, token: token, host: hostOf(baseURL)}}
	baseURL = strings.TrimRight(baseURL, "/")
	return &Clients{
		Auth:      apiv1connect.NewAuthServiceClient(hc, baseURL),
		Servers:   apiv1connect.NewServerServiceClient(hc, baseURL),
		Units:     apiv1connect.NewServiceUnitServiceClient(hc, baseURL),
		Updates:   apiv1connect.NewUpdateServiceClient(hc, baseURL),
		Clusters:  apiv1connect.NewLogicalClusterServiceClient(hc, baseURL),
		Rollouts:  apiv1connect.NewRolloutServiceClient(hc, baseURL),
		Alerts:    apiv1connect.NewAlertServiceClient(hc, baseURL),
		K8s:       apiv1connect.NewKubernetesServiceClient(hc, baseURL),
		Tokens:    apiv1connect.NewAPITokenServiceClient(hc, baseURL),
		Playbooks: apiv1connect.NewPlaybookServiceClient(hc, baseURL),
	}
}

func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return p.Host
}

// bearerTransport adds the API token to requests to the panel host only.
type bearerTransport struct {
	base  http.RoundTripper
	token string
	host  string
}

func (t *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("User-Agent", "zenitdeck-cli/"+version.String())
	if t.token != "" && r.URL.Host == t.host && r.URL.Scheme == "https" {
		r.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.base.RoundTrip(r)
}

// newTransport returns the HTTPS transport with the configured trust:
// ca_file replaces the system roots, ca_fingerprint pins a certificate of the
// presented chain (strict: the system roots are not consulted then).
func newTransport(c Config) (*http.Transport, error) {
	host := hostOf(c.PanelURL)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	var roots *x509.CertPool
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("ca_file: %w", err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ca_file %s contains no PEM certificate", c.CAFile)
		}
		tlsCfg.RootCAs = roots
	}
	if fp := strings.ToLower(c.CAFingerprint); fp != "" {
		// Standard verification is replaced by VerifyConnection, which does
		// full chain and host name verification against the pinned certificate.
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // verified in VerifyConnection
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			return verifyPinned(cs.PeerCertificates, host, fp)
		}
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}, nil
}

// verifyPinned accepts the chain if one of its certificates matches the
// fingerprint and the leaf verifies for host with that certificate as root.
func verifyPinned(chain []*x509.Certificate, host, fingerprint string) error {
	if len(chain) == 0 {
		return errors.New("panel presented no certificate")
	}
	leaf := chain[0]
	intermediates := x509.NewCertPool()
	for _, c := range chain[1:] {
		intermediates.AddCert(c)
	}
	for _, c := range chain {
		if !security.FingerprintMatches(c.Raw, fingerprint) {
			continue
		}
		pinned := x509.NewCertPool()
		pinned.AddCert(c)
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: pinned, Intermediates: intermediates}); err != nil {
			return fmt.Errorf("panel certificate does not verify against the pinned CA: %w", err)
		}
		return nil
	}
	return fmt.Errorf("no certificate of the panel matches the pinned fingerprint %s", fingerprint)
}
