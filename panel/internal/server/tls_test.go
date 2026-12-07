package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
)

func testCA(t *testing.T) *pki.CA {
	t.Helper()
	data, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(data)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// writePair writes a fresh certificate for localhost and returns its serial.
func writePair(t *testing.T, ca *pki.CA, certFile, keyFile string) string {
	t.Helper()
	c, err := ca.IssueServerCert([]string{"localhost"}, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	var certPEM bytes.Buffer
	for _, der := range c.Certificate {
		_ = pem.Encode(&certPEM, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	writeFile(t, certFile, certPEM.Bytes())
	writeFile(t, keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	return c.Leaf.SerialNumber.String()
}

// writeFile replaces path atomically, like a certificate manager does.
func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// servedSerial performs a TLS handshake against tc and returns the serial of
// the presented certificate.
func servedSerial(t *testing.T, tc *tls.Config, roots *x509.CertPool) string {
	t.Helper()
	cliConn, srvConn := net.Pipe()
	defer cliConn.Close()
	defer srvConn.Close()
	go func() {
		s := tls.Server(srvConn, tc)
		_ = s.Handshake()
	}()
	c := tls.Client(cliConn, &tls.Config{ServerName: "localhost", RootCAs: roots, MinVersion: tls.VersionTLS12})
	_ = cliConn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := c.Handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	return c.ConnectionState().PeerCertificates[0].SerialNumber.String()
}

// TestPublicTLSReload swaps the configured certificate files: a valid pair is
// served after the next check, an invalid one keeps the previous certificate
// and counts a reload error.
func TestPublicTLSReload(t *testing.T) {
	ca := testCA(t)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	first := writePair(t, ca, certFile, keyFile)
	tm := telemetry.New()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := newCertReloader(certFile, keyFile, time.Minute, quiet, tm)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.now = func() time.Time { return now }
	tc := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: r.GetCertificate}
	roots := ca.Pool()
	if got := servedSerial(t, tc, roots); got != first {
		t.Fatalf("initial serial %s, want %s", got, first)
	}

	tests := []struct {
		name string
		// replace changes the files and returns the serial expected after the
		// next check ("" = the one served before).
		replace    func(t *testing.T) string
		advance    time.Duration
		wantErrors float64
	}{
		{"valid swap before the interval", func(t *testing.T) string { writePair(t, ca, certFile, keyFile); return "" }, 10 * time.Second, 0},
		{"picked up after the interval", func(*testing.T) string { return "new" }, time.Minute, 0},
		{"garbage certificate", func(t *testing.T) string { writeFile(t, certFile, []byte("garbage")); return "" }, time.Minute, 1},
		{"garbage logged once per version", func(*testing.T) string { return "" }, time.Minute, 1},
		{"key that does not match", func(t *testing.T) string {
			other := filepath.Join(dir, "other.key")
			writePair(t, ca, filepath.Join(dir, "other.crt"), other)
			writePair(t, ca, certFile, keyFile)
			data, err := os.ReadFile(other)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, keyFile, data)
			return ""
		}, time.Minute, 2},
		{"missing key file", func(t *testing.T) string {
			if err := os.Remove(keyFile); err != nil {
				t.Fatal(err)
			}
			return ""
		}, time.Minute, 3},
		{"valid pair again", func(t *testing.T) string { return writePair(t, ca, certFile, keyFile) }, time.Minute, 3},
	}
	served := first
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.replace(t)
			now = now.Add(tt.advance)
			got := servedSerial(t, tc, roots)
			switch want {
			case "":
				if got != served {
					t.Fatalf("serial changed to %s, want %s", got, served)
				}
			case "new":
				if got == served {
					t.Fatalf("swapped certificate not picked up (still %s)", got)
				}
				served = got
			default:
				if got != want {
					t.Fatalf("serial %s, want %s", got, want)
				}
				served = got
			}
			if e := testutil.ToFloat64(tm.TLSReloadErrors); e != tt.wantErrors {
				t.Fatalf("tls_reload_errors_total = %v, want %v", e, tt.wantErrors)
			}
			if exp := testutil.ToFloat64(tm.CertificateNotAfter.WithLabelValues(telemetry.CertPublicTLS)); exp == 0 {
				t.Fatal("public_tls expiry not exported")
			}
		})
	}
}

// TestPublicTLSConfigInternalCA checks the certificate issued from the
// internal CA when no file is configured, and its exported expiry.
func TestPublicTLSConfigInternalCA(t *testing.T) {
	ca := testCA(t)
	tm := telemetry.New()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	tests := []struct {
		name      string
		publicURL string
		wantErr   bool
	}{
		{"hostname", "https://localhost", false},
		{"no host", "https://", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc, err := publicTLSConfig(config.Config{PublicURL: tt.publicURL}, ca, quiet, tm)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			servedSerial(t, tc, ca.Pool())
			if exp := testutil.ToFloat64(tm.CertificateNotAfter.WithLabelValues(telemetry.CertPublicTLS)); exp < float64(time.Now().Add(300*24*time.Hour).Unix()) {
				t.Fatalf("public_tls expiry %v", exp)
			}
		})
	}
}

// TestPublicTLSConfigMissingFile checks that a missing configured file fails at startup.
func TestPublicTLSConfigMissingFile(t *testing.T) {
	cfg := config.Config{PublicURL: "https://localhost"}
	cfg.HTTP.TLSCertFile, cfg.HTTP.TLSKeyFile = "/nonexistent/tls.crt", "/nonexistent/tls.key"
	cfg.HTTP.TLSReloadInterval.Duration = time.Minute
	if _, err := publicTLSConfig(cfg, testCA(t), slog.New(slog.NewTextHandler(io.Discard, nil)), telemetry.New()); err == nil {
		t.Fatal("missing certificate file accepted")
	}
}
