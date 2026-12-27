package setup

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
)

// HealthURL returns the URL of the panel's own /healthz endpoint, derived
// from http.listen (an unspecified host is probed on loopback) and the TLS
// mode (http.insecure: plain HTTP).
func HealthURL(cfg config.Config) (string, error) {
	host, port, err := net.SplitHostPort(cfg.HTTP.Listen)
	if err != nil || port == "" {
		return "", fmt.Errorf("http.listen %q: expected host:port", cfg.HTTP.Listen)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	scheme := "https"
	if cfg.HTTP.Insecure {
		scheme = "http"
	}
	return (&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port), Path: "/healthz"}).String(), nil
}

// ProbeOptions configure Probe.
type ProbeOptions struct {
	Timeout time.Duration
	// SkipVerify disables certificate verification. It is meant only for
	// probing the panel's own listener (whose certificate is issued for the
	// public name, not for the listen address); the probe sends no
	// credentials and only evaluates the status code.
	SkipVerify bool
}

// Probe requests u and succeeds on HTTP 200 (the panel answers 503 when
// the database is unreachable).
func Probe(ctx context.Context, u string, o ProbeOptions) error {
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Second
	}
	tr := &http.Transport{
		Proxy:             nil, // never send the probe through a proxy from the environment
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: o.SkipVerify}, // #nosec G402 -- only for the panel's own listener, see ProbeOptions
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Timeout:   o.Timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("unexpected redirect")
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return errors.New(scrubError(err))
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New(scrubError(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d %s", scrubURL(u), resp.StatusCode, scrubSecrets(string(trimBody(body))))
	}
	return nil
}

func trimBody(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}
