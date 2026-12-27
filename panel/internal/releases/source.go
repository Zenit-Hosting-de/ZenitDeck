package releases

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// Archive and download limits.
const (
	maxArchiveEntries = 512
	maxArchiveTotal   = 4 << 30
	maxArchiveRead    = maxArchiveTotal + 16<<20
	maxDownload       = 2 << 30
	maxRedirects      = 5
	maxURLErrLen      = 256
)

var (
	// blockedPrefixes lists non-public IP ranges not already covered by
	// netip.Addr's Is* classifiers.
	blockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),      // "this network" (RFC 1122)
		netip.MustParsePrefix("100.64.0.0/10"),  // CGNAT (RFC 6598)
		netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments (RFC 6890)
		netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking (RFC 2544)
		netip.MustParsePrefix("240.0.0.0/4"),    // reserved and limited broadcast
		netip.MustParsePrefix("::/96"),          // deprecated IPv4-compatible IPv6
		netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64 (RFC 8215)
	}
	nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")

	sensitiveHeaders = []string{
		"Authorization",
		"Proxy-Authorization",
		"Cookie",
		"Cookie2",
		"X-Api-Key",
		"X-Auth-Token",
		"Private-Token",
	}
)

// ExtractArchive unpacks a gzip compressed tar archive (the release asset
// zenitdeck-agent-releases-<version>.tar.gz) into dir, which must exist.
// Only regular files and directories are accepted; absolute names, ".."
// segments, links and device files are rejected. Nothing outside dir is
// written (os.Root).
func ExtractArchive(r io.Reader, dir string) error {
	return extractArchive(r, dir, maxArchiveEntries, maxArchiveTotal, maxArtifactSize, maxArchiveRead)
}

func extractArchive(r io.Reader, dir string, maxEntries int, maxTotal, maxFile, maxRead int64) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	defer gz.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	limited := &io.LimitedReader{R: gz, N: maxRead + 1}
	tr := tar.NewReader(limited)
	var total int64
	for n := 0; ; n++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if limited.N == 0 {
				return fmt.Errorf("archive exceeds %d decompressed bytes", maxRead)
			}
			return nil
		}
		if err != nil {
			if limited.N == 0 {
				return fmt.Errorf("archive exceeds %d decompressed bytes", maxRead)
			}
			return fmt.Errorf("archive: %w", err)
		}
		if n >= maxEntries {
			return fmt.Errorf("archive has more than %d entries", maxEntries)
		}
		cleanHdr := textutil.Clean(hdr.Name, maxErrValueLen)
		name, ok := archiveName(hdr.Name)
		if !ok {
			return fmt.Errorf("archive entry %q: unsafe name", cleanHdr)
		}
		if name == "" {
			continue // "./"
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxFile {
				return fmt.Errorf("archive entry %q: size %d out of range", cleanHdr, hdr.Size)
			}
			if hdr.Size > maxTotal-total {
				return fmt.Errorf("archive exceeds %d bytes", maxTotal)
			}
			total += hdr.Size
			if d := path.Dir(name); d != "." {
				if err := root.MkdirAll(d, 0o755); err != nil {
					return err
				}
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return fmt.Errorf("archive entry %q: %w", cleanHdr, err)
			}
			_, err = io.Copy(f, io.LimitReader(tr, hdr.Size))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				_ = root.Remove(name)
				if limited.N == 0 {
					return fmt.Errorf("archive exceeds %d decompressed bytes", maxRead)
				}
				return fmt.Errorf("archive entry %q: %w", cleanHdr, err)
			}
		default:
			return fmt.Errorf("archive entry %q: unsupported type %q (only files and directories)", cleanHdr, hdr.Typeflag)
		}
	}
}

// archiveName returns the cleaned relative name of a tar entry; "./" becomes "".
func archiveName(name string) (string, bool) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return "", false
	}
	for _, seg := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
		if seg == ".." {
			return "", false
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", true
	}
	return clean, true
}

// FetchOptions controls Fetch.
type FetchOptions struct {
	// Client is used for the download (default: a client with a 10 minute
	// timeout and an SSRF-safe transport). Redirects are only followed to
	// https URLs (at most 5), and sensitive headers are stripped on
	// cross-origin redirects.
	Client *http.Client
	// MaxBytes limits the download (default 2 GiB).
	MaxBytes int64
}

// Fetch downloads rawURL (https only) into a new file in dir and returns its
// path. The content is untrusted until Import verified it.
func Fetch(ctx context.Context, rawURL, dir string, opts FetchOptions) (string, error) {
	return fetch(ctx, rawURL, dir, opts, nil)
}

func fetch(ctx context.Context, rawURL, dir string, opts FetchOptions, headers http.Header) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" {
		shown := textutil.Clean(rawURL, maxURLErrLen)
		if err == nil && u != nil {
			shown = cleanURL(u)
		}
		return "", fmt.Errorf("release URL %q must be an absolute https URL", shown)
	}
	var c http.Client
	if opts.Client != nil {
		c = *opts.Client
	} else {
		c = http.Client{Timeout: 10 * time.Minute}
	}
	// Only attach the SSRF-safe dialer when no custom transport was injected,
	// so callers and tests using httptest on 127.0.0.1 keep working.
	if c.Transport == nil {
		tr := newSafeTransport()
		defer tr.CloseIdleConnections()
		c.Transport = tr
	}
	origCheckRedirect := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkRedirect(req, via); err != nil {
			return err
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}
		return nil
	}
	limit := opts.MaxBytes
	if limit <= 0 {
		limit = maxDownload
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	for k, vs := range headers {
		req.Header[k] = append([]string(nil), vs...)
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: HTTP %d", cleanURL(u), resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return "", fmt.Errorf("download exceeds %d bytes", limit)
	}
	f, err := os.CreateTemp(dir, "release-*.tar.gz")
	if err != nil {
		return "", err
	}
	readLimit := limit
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, readLimit))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > limit {
		err = fmt.Errorf("download exceeds %d bytes", limit)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("download: %w", err)
	}
	return f.Name(), nil
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return errors.New("too many redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("refusing redirect to empty URL")
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "https" {
		if len(via) > 0 && via[len(via)-1] != nil && via[len(via)-1].URL != nil &&
			strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && scheme == "http" {
			return fmt.Errorf("refusing redirect downgrade to non-https URL %s", cleanURL(req.URL))
		}
		return fmt.Errorf("refusing redirect to non-https URL %s", cleanURL(req.URL))
	}
	if req.URL.Host == "" || req.URL.Hostname() == "" {
		return errors.New("refusing redirect to URL without host")
	}
	for _, prev := range via {
		if prev == nil || !sameOrigin(req.URL, prev.URL) {
			stripSensitiveHeaders(req.Header)
			break
		}
	}
	return nil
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
		for _, s := range sensitiveHeaders {
			if strings.EqualFold(k, s) {
				delete(h, k)
				break
			}
		}
	}
}

func cleanURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	return textutil.Clean(u.Redacted(), maxURLErrLen)
}

func newSafeTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		// Do not honor HTTP(S)_PROXY: proxying bypasses safeDialContext SSRF checks.
		Proxy:                 nil,
		DialContext:           safeDialContext(dialer, net.DefaultResolver.LookupNetIP),
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
}

func safeDialContext(dialer *net.Dialer, lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if isBlockedIP(ip) {
				return nil, fmt.Errorf("refusing connection to non-public address %s", ip)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ipNet := "ip"
		switch network {
		case "tcp4":
			ipNet = "ip4"
		case "tcp6":
			ipNet = "ip6"
		}
		ips, err := lookup(ctx, ipNet, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no addresses resolved for %s", textutil.Clean(host, maxURLErrLen))
		}
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return nil, fmt.Errorf("refusing connection to non-public address %s", ip)
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func isBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" || ip.Is4In6() {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	if nat64WellKnownPrefix.Contains(ip) {
		b := ip.As16()
		return isBlockedIP(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	return false
}

// PrepareSource turns a source argument into a directory with the release
// layout: a directory is used as is, a .tar.gz file or https URL is
// unpacked into a temporary directory below tmpDir. cleanup removes
// temporary data and is never nil. Temporary data is removed automatically
// if PrepareSource returns an error.
func PrepareSource(ctx context.Context, source, tmpDir string, fo FetchOptions) (dir string, cleanup func(), err error) {
	cleanup = func() {}
	lower := strings.ToLower(source)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		work, err := os.MkdirTemp(tmpDir, "zenitdeck-release-")
		if err != nil {
			return "", cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(work) }
		archive, err := Fetch(ctx, source, work, fo)
		if err != nil {
			cleanup()
			return "", func() {}, err
		}
		out := filepath.Join(work, "tree")
		if err := os.Mkdir(out, 0o700); err != nil {
			cleanup()
			return "", func() {}, err
		}
		if err := extractFile(archive, out); err != nil {
			cleanup()
			return "", func() {}, err
		}
		_ = os.Remove(archive)
		return out, cleanup, nil
	}
	st, err := os.Stat(source)
	if err != nil {
		return "", cleanup, err
	}
	if st.IsDir() {
		return source, cleanup, nil
	}
	work, err := os.MkdirTemp(tmpDir, "zenitdeck-release-")
	if err != nil {
		return "", cleanup, err
	}
	cleanup = func() { _ = os.RemoveAll(work) }
	if err := extractFile(source, work); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return work, cleanup, nil
}

func extractFile(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	return ExtractArchive(f, dir)
}
