package helm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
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

// NewFetcher returns a fetcher. base (optional) supplies the transport
// (tests: an httptest TLS client); its CheckRedirect and Timeout are
// replaced.
func NewFetcher(cfg Config, base *http.Client) *Fetcher {
	c := &http.Client{}
	if base != nil && base.Transport != nil {
		c.Transport = base.Transport
	} else {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = cfg.HTTPTimeout.Duration
		c.Transport = tr
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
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
	ac := &auth.Client{Client: f.client, Cache: auth.NewCache(), Header: http.Header{"User-Agent": {"zenitdeck-panel"}}}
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
