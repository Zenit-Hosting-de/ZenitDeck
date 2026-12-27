package helm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Masterminds/semver/v3"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/repo"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

// Credentials are basic auth credentials of a repository (stored envelope
// encrypted).
type Credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Empty reports whether no credentials are set.
func (c *Credentials) Empty() bool { return c == nil || (c.Username == "" && c.Password == "") }

// Fetcher downloads indexes and charts with size limits. Only https (http
// with Config.AllowHTTP) is used; redirects are checked the same way, and
// credentials are only sent to the repository's own origin.
type Fetcher struct {
	cfg    Config
	client *http.Client
}

const maxRedirects = 5

var (
	errBlockedAddress = invalidf("refusing to connect to disallowed address")

	prefixThisNet    = netip.MustParsePrefix("0.0.0.0/8")
	prefixCGNAT      = netip.MustParsePrefix("100.64.0.0/10")
	prefixReservedV4 = netip.MustParsePrefix("240.0.0.0/4")
	prefixNAT64      = netip.MustParsePrefix("64:ff9b::/96")
	prefixNAT64Local = netip.MustParsePrefix("64:ff9b:1::/48")
)

// isBlockedIP reports whether addr falls in a non-public range that repository
// fetches must never contact (loopback, link-local, RFC1918, ULA, unspecified,
// multicast, CGNAT, reserved IPv4, local-use NAT64, or embedded IPv4 forms
// such as ::ffff:127.0.0.1, ::127.0.0.1, and 64:ff9b::127.0.0.1).
func isBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsPrivate() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		return prefixThisNet.Contains(addr) || prefixCGNAT.Contains(addr) || prefixReservedV4.Contains(addr)
	}
	if prefixNAT64Local.Contains(addr) {
		return true
	}
	if prefixNAT64.Contains(addr) {
		b := addr.As16()
		return isBlockedIP(netip.AddrFrom4([4]byte(b[12:16])))
	}
	// Deprecated IPv4-compatible IPv6 (::a.b.c.d).
	b := addr.As16()
	for i := range 12 {
		if b[i] != 0 {
			return false
		}
	}
	return isBlockedIP(netip.AddrFrom4([4]byte(b[12:16])))
}

func safeDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errBlockedAddress
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || isBlockedIP(ip) {
				return errBlockedAddress
			}
			return nil
		},
	}
}

// newSafeDialContext resolves hostnames up front, rejects the connection if any
// returned IP is blocked, and dials the verified IP literal directly so DNS
// rebinding cannot bypass the check.
func newSafeDialContext(
	lookup func(ctx context.Context, host string) ([]netip.Addr, error),
	dial func(ctx context.Context, network, addr string) (net.Conn, error),
) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			return nil, invalidf("invalid network address")
		}
		var ips []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			ips = []netip.Addr{ip}
		} else {
			ips, err = lookup(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errors.New("host did not resolve to any address")
			}
		}
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return nil, errBlockedAddress
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

// checkedTransport validates every outgoing HTTP request (including OCI
// WWW-Authenticate Bearer realm token requests and redirects) against cfg and
// strips Authorization headers when leaving credOrigin.
type checkedTransport struct {
	base       http.RoundTripper
	cfg        Config
	credOrigin string
}

func (t *checkedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, invalidf("refusing to download from empty url")
	}
	if err := t.cfg.checkFetchURL(req.URL); err != nil {
		return nil, err
	}
	if t.credOrigin != "" && !sameOrigin(req.URL.String(), t.credOrigin) && req.Header.Get("Authorization") != "" {
		req = req.Clone(req.Context())
		req.Header.Del("Authorization")
	}
	return t.base.RoundTrip(req)
}

func redirectChecker(cfg Config) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("too many redirects")
		}
		if err := cfg.checkFetchURL(req.URL); err != nil {
			return err
		}
		// net/http drops Authorization for other hosts; also for another
		// scheme or port.
		if len(via) > 0 && !sameOrigin(req.URL.String(), via[0].URL.String()) {
			req.Header.Del("Authorization")
		}
		return nil
	}
}

var httpStatusRe = regexp.MustCompile(`\bHTTP ([1-5][0-9]{2})$`)

// IsNetworkError reports whether err represents a network, DNS, TLS, or raw
// HTTP download error whose message may reveal internal topology, resolved IPs,
// or hostnames.
func IsNetworkError(err error) bool {
	if err == nil {
		return false
	}
	var (
		netErr      net.Error
		opErr       *net.OpError
		dnsErr      *net.DNSError
		addrErr     *net.AddrError
		unknownAuth x509.UnknownAuthorityError
		hostErr     x509.HostnameError
		certErr     x509.CertificateInvalidError
		rootsErr    x509.SystemRootsError
		recErr      tls.RecordHeaderError
	)
	if errors.As(err, &netErr) || errors.As(err, &opErr) || errors.As(err, &dnsErr) || errors.As(err, &addrErr) ||
		errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &certErr) ||
		errors.As(err, &rootsErr) || errors.As(err, &recErr) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return strings.Contains(err.Error(), "download ")
}

// sanitizeIndexError returns a safe error summary suitable for storing in
// helm_repository_indexes.last_error and displaying to readonly API callers.
func sanitizeIndexError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrTooLarge) {
		return clip(err.Error(), 1000)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "upstream request timed out"
	}
	if m := httpStatusRe.FindStringSubmatch(err.Error()); m != nil {
		return "upstream returned HTTP " + m[1]
	}
	if IsNetworkError(err) {
		return "upstream request failed"
	}
	return "index refresh failed"
}

// NewFetcher returns a fetcher. base (optional) supplies the transport
// (tests: an httptest TLS client); its CheckRedirect and Timeout are
// replaced. When base or base.Transport is nil, an SSRF-safe DialContext is
// attached and environment proxies are disabled.
func NewFetcher(cfg Config, base *http.Client) *Fetcher {
	c := &http.Client{}
	if base != nil && base.Transport != nil {
		c.Transport = base.Transport
	} else {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		d := safeDialer()
		tr.DialContext = newSafeDialContext(func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}, d.DialContext)
		tr.ResponseHeaderTimeout = cfg.HTTPTimeout.Duration
		c.Transport = tr
	}
	c.CheckRedirect = redirectChecker(cfg)
	return &Fetcher{cfg: cfg, client: c}
}

// get downloads u (at most limit bytes). Credentials are sent only if u has
// the origin of credOrigin.
func (f *Fetcher) get(ctx context.Context, rawURL string, cred *Credentials, credOrigin string, limit int64) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, invalidf("invalid url")
	}
	if err := f.cfg.checkFetchURL(u); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, f.cfg.HTTPTimeout.Duration)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "zenitdeck-panel")
	if !cred.Empty() && sameOrigin(u.String(), credOrigin) {
		req.SetBasicAuth(cred.Username, cred.Password)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // without the URL (could be long)
		}
		return nil, fmt.Errorf("download %s: %w", u.Redacted(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("download %s: HTTP %d", u.Redacted(), resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrTooLarge, u.Redacted(), resp.ContentLength, limit)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", u.Redacted(), err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrTooLarge, u.Redacted(), limit)
	}
	return b, nil
}

// FetchIndex downloads and parses <repoURL>/index.yaml.
func (f *Fetcher) FetchIndex(ctx context.Context, repoURL string, cred *Credentials) (*Index, error) {
	b, err := f.get(ctx, strings.TrimRight(repoURL, "/")+"/index.yaml", cred, repoURL, f.cfg.MaxIndexBytes)
	if err != nil {
		return nil, err
	}
	return ParseIndex(b, f.cfg.MaxIndexEntries)
}

// DownloadHTTPChart downloads the archive of an index entry and verifies its
// digest (when the index has one). It returns the archive and its sha256.
func (f *Fetcher) DownloadHTTPChart(ctx context.Context, repoURL string, cv ChartVersion, cred *Credentials) ([]byte, string, error) {
	if len(cv.URLs) == 0 {
		return nil, "", invalidf("chart %s %s has no download url", cv.Name, cv.Version)
	}
	u, err := repo.ResolveReferenceURL(repoURL, cv.URLs[0])
	if err != nil {
		return nil, "", invalidf("chart %s %s has an invalid url", cv.Name, cv.Version)
	}
	b, err := f.get(ctx, u, cred, repoURL, f.cfg.MaxChartBytes)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	digest := hex.EncodeToString(sum[:])
	if want := strings.TrimPrefix(strings.ToLower(cv.Digest), "sha256:"); want != "" && want != digest {
		return nil, "", fmt.Errorf("chart %s %s: digest mismatch (index %s, downloaded %s)", cv.Name, cv.Version, want, digest)
	}
	return b, "sha256:" + digest, nil
}

// --- OCI -----------------------------------------------------------------------

// ociRepository returns the oras repository of <repoURL>/<chart>.
func (f *Fetcher) ociRepository(repoURL, chart string, cred *Credentials) (*remote.Repository, error) {
	if !f.cfg.AllowOCI {
		return nil, ErrOCIDisabled
	}
	if err := ValidateChartName(chart); err != nil {
		return nil, err
	}
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "oci" || u.Host == "" {
		return nil, invalidf("invalid OCI repository url")
	}
	ref := u.Host + strings.TrimRight(u.Path, "/") + "/" + strings.ToLower(chart)
	r, err := remote.NewRepository(ref)
	if err != nil {
		return nil, invalidf("invalid OCI reference")
	}
	ociCfg := f.cfg
	ociCfg.AllowHTTP = false // oci:// is always TLS; block http:// realm downgrades
	tr := f.client.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	client := *f.client
	client.Transport = &checkedTransport{base: tr, cfg: ociCfg, credOrigin: "https://" + u.Host}
	client.CheckRedirect = redirectChecker(ociCfg)
	ac := &auth.Client{Client: &client, Cache: auth.NewCache(), Header: http.Header{"User-Agent": {"zenitdeck-panel"}}}
	if !cred.Empty() {
		ac.Credential = auth.StaticCredential(u.Host, auth.Credential{Username: cred.Username, Password: cred.Password})
	}
	r.Client = ac
	r.PlainHTTP = false // oci:// is always TLS
	return r, nil
}

// OCIVersions lists the SemVer tags of a chart, newest first (at most limit).
func (f *Fetcher) OCIVersions(ctx context.Context, repoURL, chart string, cred *Credentials, limit int) ([]string, error) {
	r, err := f.ociRepository(repoURL, chart, cred)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, f.cfg.HTTPTimeout.Duration)
	defer cancel()
	var vs []*semver.Version
	const maxTags = 100000
	n := 0
	err = r.Tags(ctx, "", func(tags []string) error {
		for _, t := range tags {
			if n++; n > maxTags {
				return fmt.Errorf("%w: more than %d tags", ErrTooLarge, maxTags)
			}
			if v, err := semver.StrictNewVersion(strings.ReplaceAll(t, "_", "+")); err == nil {
				vs = append(vs, v)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list tags of %s: %w", chart, err)
	}
	sort.Sort(sort.Reverse(semver.Collection(vs)))
	out := make([]string, 0, min(len(vs), limit))
	for _, v := range vs {
		if len(out) >= limit {
			break
		}
		out = append(out, v.String())
	}
	return out, nil
}

// maxManifestBytes bounds an OCI manifest.
const maxManifestBytes = 4 << 20

// PullOCIChart downloads a chart version from a registry. It returns the
// archive and the digest of the chart layer.
func (f *Fetcher) PullOCIChart(ctx context.Context, repoURL, chart, version string, cred *Credentials) ([]byte, string, error) {
	if err := ValidateVersion(version); err != nil {
		return nil, "", err
	}
	r, err := f.ociRepository(repoURL, chart, cred)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, f.cfg.HTTPTimeout.Duration)
	defer cancel()
	tag := strings.ReplaceAll(version, "+", "_")
	_, mb, err := oras.FetchBytes(ctx, r, tag, oras.FetchBytesOptions{MaxBytes: maxManifestBytes})
	if err != nil {
		return nil, "", fmt.Errorf("fetch manifest of %s:%s: %w", chart, version, err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return nil, "", fmt.Errorf("manifest of %s:%s cannot be parsed", chart, version)
	}
	if m.Config.MediaType != registry.ConfigMediaType {
		return nil, "", fmt.Errorf("%s:%s is not a Helm chart (config media type %q)", chart, version, clip(m.Config.MediaType, 100))
	}
	var layer *ocispec.Descriptor
	for i := range m.Layers {
		if mt := m.Layers[i].MediaType; mt == registry.ChartLayerMediaType || mt == registry.LegacyChartLayerMediaType {
			layer = &m.Layers[i]
			break
		}
	}
	if layer == nil {
		return nil, "", fmt.Errorf("%s:%s has no chart layer", chart, version)
	}
	if layer.Size <= 0 || layer.Size > f.cfg.MaxChartBytes {
		return nil, "", fmt.Errorf("%w: chart layer is %d bytes (limit %d)", ErrTooLarge, layer.Size, f.cfg.MaxChartBytes)
	}
	// FetchAll verifies size and digest of the layer.
	b, err := content.FetchAll(ctx, r.Blobs(), *layer)
	if err != nil {
		return nil, "", fmt.Errorf("fetch chart layer of %s:%s: %w", chart, version, err)
	}
	return b, layer.Digest.String(), nil
}

// chartCache keeps recently downloaded chart archives (plan → apply).
type chartCache struct {
	max int
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[string]chartCacheEntry
}

type chartCacheEntry struct {
	data   []byte
	digest string
	at     time.Time
}

func newChartCache(entries int, ttl time.Duration) *chartCache {
	return &chartCache{max: entries, ttl: ttl, now: time.Now, entries: map[string]chartCacheEntry{}}
}

func (c *chartCache) lock()   { c.mu.Lock() }
func (c *chartCache) unlock() { c.mu.Unlock() }

func (c *chartCache) get(key string) ([]byte, string, bool) {
	if c.max == 0 {
		return nil, "", false
	}
	c.lock()
	defer c.unlock()
	e, ok := c.entries[key]
	if !ok || c.now().Sub(e.at) > c.ttl {
		delete(c.entries, key)
		return nil, "", false
	}
	return e.data, e.digest, true
}

func (c *chartCache) put(key string, data []byte, digest string) {
	if c.max == 0 {
		return
	}
	c.lock()
	defer c.unlock()
	now := c.now()
	for k, e := range c.entries {
		if now.Sub(e.at) > c.ttl {
			delete(c.entries, k)
		}
	}
	for len(c.entries) >= c.max {
		var oldest string
		var at time.Time
		for k, e := range c.entries {
			if oldest == "" || e.at.Before(at) {
				oldest, at = k, e.at
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = chartCacheEntry{data: bytes.Clone(data), digest: digest, at: now}
}

func (c *chartCache) drop(prefix string) {
	c.lock()
	defer c.unlock()
	for k := range c.entries {
		if strings.HasPrefix(k, prefix) {
			delete(c.entries, k)
		}
	}
}
