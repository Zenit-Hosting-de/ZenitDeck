package k8sprov

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// MaxChecksumFileBytes bounds the sha256sum file.
const MaxChecksumFileBytes = 1 << 20

var artifactNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// Downloader fetches release artifacts.
type Downloader interface {
	// Fetch writes the body of rawURL to w. It fails if the body exceeds
	// limit bytes or the status is not 200.
	Fetch(ctx context.Context, rawURL string, w io.Writer, limit int64) (int64, error)
}

// HTTPDownloader downloads over HTTPS (proxy from the environment).
type HTTPDownloader struct {
	Client *http.Client
}

// NewHTTPDownloader returns a downloader trusting the system roots plus the
// optional PEM CA bundle file.
func NewHTTPDownloader(caBundle string) (*HTTPDownloader, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if caBundle != "" {
		pem, err := os.ReadFile(caBundle)
		if err != nil {
			return nil, fmt.Errorf("read ca_bundle: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("ca_bundle contains no certificates")
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	return &HTTPDownloader{Client: &http.Client{
		Transport: tr,
		// Redirects (GitHub release downloads) must stay on https.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return errors.New("redirect to non-https URL")
			}
			return nil
		},
	}}, nil
}

// Fetch implements Downloader.
func (d *HTTPDownloader) Fetch(ctx context.Context, rawURL string, w io.Writer, limit int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "zenitdeck-agent")
	resp, err := d.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GET %s: HTTP %d", redactURL(rawURL), resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return 0, fmt.Errorf("GET %s: artifact too large (%d bytes)", redactURL(rawURL), resp.ContentLength)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, fmt.Errorf("GET %s: artifact exceeds %d bytes", redactURL(rawURL), limit)
	}
	return n, nil
}

func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return "(invalid URL)"
	}
	u.User = nil
	u.RawQuery = ""
	return u.String()
}

// artifactURL builds the URL of file for version.
func artifactURL(base, version, file string) string {
	b := strings.TrimSuffix(strings.ReplaceAll(base, "{version}", pathEscape(version)), "/")
	return b + "/" + pathEscape(file)
}

// pathEscape escapes a path segment including "+", which some servers (S3)
// would otherwise read as a space.
func pathEscape(s string) string {
	return strings.ReplaceAll(url.PathEscape(s), "+", "%2B")
}

// ParseChecksums parses a sha256sum file ("<hex>  <name>" or "<hex> *<name>").
func ParseChecksums(data []byte) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		sum := strings.ToLower(f[0])
		name := strings.TrimPrefix(f[1], "*")
		if !hexSumRe.MatchString(sum) || !artifactNameRe.MatchString(name) {
			continue
		}
		if prev, dup := out[name]; dup && prev != sum {
			return nil, fmt.Errorf("checksum file lists %s twice with different sums", name)
		}
		out[name] = sum
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("checksum file contains no entries")
	}
	return out, nil
}

// fetcher downloads and verifies artifacts of one distribution version.
type fetcher struct {
	dl      Downloader
	cfg     *Config
	dc      *DistroConfig
	version string
	dir     string // staging directory (absolute, including root)
	sums    map[string]string
}

func (f *fetcher) loadChecksums(ctx context.Context, file string) error {
	var buf bytes.Buffer
	ctx, cancel := context.WithTimeout(ctx, time.Duration(f.cfg.DownloadTimeoutSeconds)*time.Second)
	defer cancel()
	if _, err := f.dl.Fetch(ctx, artifactURL(f.dc.ArtifactBaseURL, f.version, file), &buf, MaxChecksumFileBytes); err != nil {
		return fmt.Errorf("download %s: %w", file, err)
	}
	sums, err := ParseChecksums(buf.Bytes())
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	f.sums = sums
	return nil
}

// fetch downloads file into the staging directory and verifies its SHA-256
// against the checksum file and the optional local pin. It returns the path
// of the verified file; the caller removes it.
func (f *fetcher) fetch(ctx context.Context, file string) (string, string, error) {
	want, ok := f.sums[file]
	if !ok {
		return "", "", fmt.Errorf("%s is not listed in the checksum file", file)
	}
	pin, pinned := f.dc.PinnedSHA256[f.version+"/"+file]
	if pinned && pin != want {
		return "", "", fmt.Errorf("%s: checksum file does not match the pinned SHA-256", file)
	}
	if !pinned && f.dc.RequirePins {
		return "", "", fmt.Errorf("%s: no pinned SHA-256 configured (require_pins)", file)
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp(f.dir, "download-*")
	if err != nil {
		return "", "", err
	}
	name := tmp.Name()
	fail := func(err error) (string, string, error) {
		_ = tmp.Close()
		_ = os.Remove(name)
		return "", "", err
	}
	h := sha256.New()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(f.cfg.DownloadTimeoutSeconds)*time.Second)
	defer cancel()
	if _, err := f.dl.Fetch(ctx, artifactURL(f.dc.ArtifactBaseURL, f.version, file), io.MultiWriter(tmp, h), f.cfg.MaxArtifactBytes); err != nil {
		return fail(fmt.Errorf("download %s: %w", file, err))
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fail(fmt.Errorf("%s: SHA-256 mismatch (got %s, want %s)", file, got, want))
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return "", "", err
	}
	return name, got, nil
}
