package server

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
)

// Validity and renewal point of the public certificate the internal CA
// issues when no tls_cert_file is configured.
const (
	internalPublicCertValidity    = 365 * 24 * time.Hour
	internalPublicCertRenewBefore = 30 * 24 * time.Hour
)

// fileStamp identifies a version of a file.
type fileStamp struct {
	mod  time.Time
	size int64
}

func statFile(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{mod: fi.ModTime(), size: fi.Size()}, nil
}

// certReloader serves the configured public certificate and picks up a
// replaced certificate or key (e.g. renewed by an ACME client) without a
// restart: at most every interval it compares mtime and size of both files
// and, if one changed, loads the pair again. An invalid replacement (a
// half-written file, a key that does not match) keeps the previous
// certificate, is logged and counted in zenitdeck_tls_reload_errors_total;
// the next check tries again.
type certReloader struct {
	certFile, keyFile string
	interval          time.Duration
	log               *slog.Logger
	tm                *telemetry.Metrics
	now               func() time.Time

	mu         sync.Mutex
	cert       *tls.Certificate
	certStamp  fileStamp
	keyStamp   fileStamp
	lastCheck  time.Time
	failedPair [2]fileStamp
}

func newCertReloader(certFile, keyFile string, interval time.Duration, log *slog.Logger, tm *telemetry.Metrics) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile, interval: interval, log: log, tm: tm, now: time.Now}
	cs, ks, err := r.stamps()
	if err != nil {
		return nil, fmt.Errorf("load public TLS certificate: %w", err)
	}
	cert, err := loadKeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load public TLS certificate: %w", err)
	}
	r.set(cert, cs, ks)
	r.lastCheck = r.now()
	return r, nil
}

func (r *certReloader) stamps() (fileStamp, fileStamp, error) {
	cs, err := statFile(r.certFile)
	if err != nil {
		return fileStamp{}, fileStamp{}, err
	}
	ks, err := statFile(r.keyFile)
	if err != nil {
		return fileStamp{}, fileStamp{}, err
	}
	return cs, ks, nil
}

// loadKeyPair loads and parses the certificate pair (Leaf is set).
func loadKeyPair(certFile, keyFile string) (*tls.Certificate, error) {
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	if c.Leaf == nil {
		if c.Leaf, err = x509.ParseCertificate(c.Certificate[0]); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func (r *certReloader) set(c *tls.Certificate, cs, ks fileStamp) {
	r.cert, r.certStamp, r.keyStamp = c, cs, ks
	r.tm.SetCertificateExpiry(telemetry.CertPublicTLS, c.Leaf.NotAfter)
}

// GetCertificate implements tls.Config.GetCertificate.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if now.Sub(r.lastCheck) >= r.interval {
		r.lastCheck = now
		r.check()
	}
	return r.cert, nil
}

// check reloads the pair when a file changed. Called with mu held.
func (r *certReloader) check() {
	cs, ks, err := r.stamps()
	if err != nil {
		r.failed(err)
		return
	}
	if cs == r.certStamp && ks == r.keyStamp {
		return
	}
	pair := [2]fileStamp{cs, ks}
	cert, err := loadKeyPair(r.certFile, r.keyFile)
	if err != nil {
		// Logged and counted once per version of the files.
		if pair != r.failedPair {
			r.failedPair = pair
			r.failed(err)
		}
		return
	}
	r.failedPair = [2]fileStamp{}
	old := r.cert.Leaf
	r.set(cert, cs, ks)
	r.log.Info("public TLS certificate reloaded", "old_serial", old.SerialNumber.Text(16),
		"new_serial", cert.Leaf.SerialNumber.Text(16), "not_after", cert.Leaf.NotAfter)
}

func (r *certReloader) failed(err error) {
	r.tm.TLSReloadErrors.Inc()
	r.log.Error("public TLS certificate reload failed, keeping the current certificate",
		"cert_file", r.certFile, "key_file", r.keyFile, "err", err)
}

// publicTLSConfig serves the configured certificate (reloaded on change, see
// certReloader) or issues one from the internal CA for the host of
// public_url (renewed automatically before it expires).
func publicTLSConfig(cfg config.Config, ca *pki.CA, log *slog.Logger, tm *telemetry.Metrics) (*tls.Config, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.HTTP.TLSCertFile != "" {
		r, err := newCertReloader(cfg.HTTP.TLSCertFile, cfg.HTTP.TLSKeyFile, cfg.HTTP.TLSReloadInterval.Duration, log, tm)
		if err != nil {
			return nil, err
		}
		tc.GetCertificate = r.GetCertificate
		return tc, nil
	}
	u, err := url.Parse(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("public_url has no host")
	}
	var (
		mu   sync.Mutex
		cert *tls.Certificate
	)
	issue := func() (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		if cert == nil || time.Until(cert.Leaf.NotAfter) < internalPublicCertRenewBefore {
			c, err := ca.IssueServerCert([]string{host}, internalPublicCertValidity)
			if err != nil {
				return nil, err
			}
			cert = &c
			tm.SetCertificateExpiry(telemetry.CertPublicTLS, c.Leaf.NotAfter)
		}
		return cert, nil
	}
	if _, err := issue(); err != nil {
		return nil, fmt.Errorf("issue public TLS certificate: %w", err)
	}
	tc.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return issue() }
	return tc, nil
}
