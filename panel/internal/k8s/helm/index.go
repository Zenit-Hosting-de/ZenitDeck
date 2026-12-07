package helm

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Masterminds/semver/v3"
	"github.com/google/uuid"
	"helm.sh/helm/v3/pkg/repo"
	"sigs.k8s.io/yaml"
)

// Index is the trimmed index of an HTTP repository as cached in
// helm_repository_indexes (gzip compressed JSON).
type Index struct {
	// Charts maps chart names to their versions, newest first.
	Charts map[string][]ChartVersion `json:"charts"`
}

// ChartVersion is one entry of an index.
type ChartVersion struct {
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	AppVersion  string    `json:"app_version,omitempty"`
	Description string    `json:"description,omitempty"`
	Icon        string    `json:"icon,omitempty"`
	KubeVersion string    `json:"kube_version,omitempty"`
	Type        string    `json:"type,omitempty"`
	Keywords    []string  `json:"keywords,omitempty"`
	Created     time.Time `json:"created,omitzero"`
	Deprecated  bool      `json:"deprecated,omitempty"`
	URLs        []string  `json:"urls"`
	Digest      string    `json:"digest,omitempty"`
}

// Prerelease reports whether the version is a SemVer pre-release.
func (v ChartVersion) Prerelease() bool {
	sv, err := semver.NewVersion(v.Version)
	return err == nil && sv.Prerelease() != ""
}

// Counts returns the number of charts and versions.
func (ix *Index) Counts() (charts, versions int) {
	for _, vs := range ix.Charts {
		versions += len(vs)
	}
	return len(ix.Charts), versions
}

// Latest returns the newest stable version of a chart (newest pre-release if
// there is none).
func (ix *Index) Latest(name string) (ChartVersion, bool) {
	vs := ix.Charts[name]
	for _, v := range vs {
		if !v.Prerelease() {
			return v, true
		}
	}
	if len(vs) > 0 {
		return vs[0], true
	}
	return ChartVersion{}, false
}

// Find returns a chart version ("" = Latest).
func (ix *Index) Find(name, version string) (ChartVersion, bool) {
	if version == "" {
		return ix.Latest(name)
	}
	for _, v := range ix.Charts[name] {
		if v.Version == version || strings.TrimPrefix(v.Version, "v") == strings.TrimPrefix(version, "v") {
			return v, true
		}
	}
	return ChartVersion{}, false
}

// Limits of trimmed index fields.
const (
	maxDescriptionLen = 1024
	maxKeywords       = 20
	maxKeywordLen     = 64
	maxURLs           = 5
	maxURLLen         = 2048
)

// ParseIndex parses an index.yaml (YAML or JSON) into the trimmed form:
// entries with invalid names or versions are skipped, at most maxEntries
// versions are accepted.
func ParseIndex(data []byte, maxEntries int) (*Index, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, invalidf("empty index")
	}
	var f repo.IndexFile
	var err error
	if json.Valid(data) {
		err = json.Unmarshal(data, &f)
	} else {
		err = yaml.Unmarshal(data, &f)
	}
	if err != nil {
		return nil, invalidf("index cannot be parsed: %s", shortErr(err))
	}
	if f.APIVersion == "" {
		return nil, invalidf("index has no apiVersion")
	}
	total := 0
	for _, vs := range f.Entries {
		total += len(vs)
	}
	if total > maxEntries {
		return nil, fmt.Errorf("%w: index has %d chart versions (limit %d)", ErrTooLarge, total, maxEntries)
	}
	ix := &Index{Charts: map[string][]ChartVersion{}}
	for name, vs := range f.Entries {
		if ValidateChartName(name) != nil {
			continue
		}
		type sv struct {
			v  *semver.Version
			cv ChartVersion
		}
		var list []sv
		for _, e := range vs {
			if e == nil || e.Metadata == nil || e.Name != name {
				continue
			}
			ver, err := semver.NewVersion(e.Version)
			if err != nil || len(e.Version) > 128 || len(e.URLs) == 0 {
				continue
			}
			cv := ChartVersion{
				Name: name, Version: e.Version, AppVersion: clip(e.AppVersion, 128),
				Description: clip(e.Description, maxDescriptionLen), Icon: httpsOnly(e.Icon),
				KubeVersion: clip(e.KubeVersion, 128), Type: clip(e.Type, 32),
				Created: e.Created, Deprecated: e.Deprecated, Digest: clip(e.Digest, 128),
			}
			for i, k := range e.Keywords {
				if i >= maxKeywords {
					break
				}
				cv.Keywords = append(cv.Keywords, clip(k, maxKeywordLen))
			}
			for _, u := range e.URLs {
				if len(cv.URLs) >= maxURLs {
					break
				}
				if u != "" && len(u) <= maxURLLen {
					cv.URLs = append(cv.URLs, u)
				}
			}
			if len(cv.URLs) == 0 {
				continue
			}
			list = append(list, sv{ver, cv})
		}
		if len(list) == 0 {
			continue
		}
		sort.SliceStable(list, func(i, j int) bool { return list[i].v.GreaterThan(list[j].v) })
		out := make([]ChartVersion, len(list))
		for i, x := range list {
			out[i] = x.cv
		}
		ix.Charts[name] = out
	}
	return ix, nil
}

// clip shortens s to at most n bytes (valid UTF-8).
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// httpsOnly returns u if it is an https URL (icons are shown by the browser).
func httpsOnly(u string) string {
	if len(u) > maxURLLen {
		return ""
	}
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" || p.Host == "" || p.User != nil {
		return ""
	}
	return u
}

// encodeIndex returns the stored form and its digest.
func encodeIndex(ix *Index) (content []byte, digest string, err error) {
	raw, err := json.Marshal(ix)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if _, err := zw.Write(raw); err != nil {
		return nil, "", err
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), hex.EncodeToString(sum[:]), nil
}

// decodeIndex reads the stored form (decompressed size bounded by limit).
func decodeIndex(content []byte, limit int64) (*Index, error) {
	zr, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, ErrTooLarge
	}
	ix := &Index{}
	if err := json.Unmarshal(raw, ix); err != nil {
		return nil, err
	}
	if ix.Charts == nil {
		ix.Charts = map[string][]ChartVersion{}
	}
	return ix, nil
}

// indexCache keeps decoded indexes by repository and digest.
type indexCache struct {
	mu      sync.Mutex
	entries map[uuid.UUID]cachedIndex
}

type cachedIndex struct {
	digest string
	ix     *Index
}

func newIndexCache() *indexCache { return &indexCache{entries: map[uuid.UUID]cachedIndex{}} }

func (c *indexCache) get(id uuid.UUID, digest string) (*Index, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	if !ok || e.digest != digest {
		return nil, false
	}
	return e.ix, true
}

func (c *indexCache) put(id uuid.UUID, digest string, ix *Index) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[id] = cachedIndex{digest: digest, ix: ix}
}

func (c *indexCache) drop(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, id)
}

// SearchResult is a chart found by Search.
type SearchResult struct {
	RepositoryID   uuid.UUID
	RepositoryName string
	Latest         ChartVersion
}

// search matches charts of one index (query: case-insensitive substring of
// name, description or keyword).
func (ix *Index) search(query string, includeDeprecated bool) []ChartVersion {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []ChartVersion
	for name := range ix.Charts {
		latest, ok := ix.Latest(name)
		if !ok || (latest.Deprecated && !includeDeprecated) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(name), q) &&
			!strings.Contains(strings.ToLower(latest.Description), q) && !keywordMatch(latest.Keywords, q) {
			continue
		}
		out = append(out, latest)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func keywordMatch(ks []string, q string) bool {
	for _, k := range ks {
		if strings.Contains(strings.ToLower(k), q) {
			return true
		}
	}
	return false
}
