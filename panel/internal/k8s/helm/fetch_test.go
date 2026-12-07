package helm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/registry"
)

// demoChart returns a small application chart with a ConfigMap and a Secret.
func demoChart(version string) *chart.Chart {
	return &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "demo", Version: version, AppVersion: "2.0",
			Description: "Demo chart", Type: "application"},
		Templates: []*chart.File{
			{Name: "templates/cm.yaml", Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\ndata:\n  greeting: {{ .Values.greeting | quote }}\n")},
			{Name: "templates/secret.yaml", Data: []byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: {{ .Release.Name }}\nstringData:\n  password: {{ .Values.password | quote }}\n")},
			{Name: "templates/NOTES.txt", Data: []byte("Installed {{ .Release.Name }}.\n")},
		},
		Values: map[string]any{"greeting": "hello", "password": "default-pw"},
		Raw:    []*chart.File{{Name: "values.yaml", Data: []byte("greeting: hello\npassword: default-pw\n")}},
		Files:  []*chart.File{{Name: "README.md", Data: []byte("# Demo\n")}},
	}
}

// chartArchive packages a chart (.tgz bytes).
func chartArchive(t *testing.T, ch *chart.Chart) []byte {
	t.Helper()
	p, err := chartutil.Save(ch, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// repoServer is an HTTP chart repository (TLS).
type repoServer struct {
	*httptest.Server
	mu       sync.Mutex
	auth     map[string]string // path -> Authorization header seen
	archive  []byte
	digest   string
	external *httptest.Server
}

func newRepoServer(t *testing.T, archive []byte, indexDigest string) *repoServer {
	t.Helper()
	rs := &repoServer{auth: map[string]string{}, archive: archive, digest: indexDigest}
	rs.external = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.auth["external"+r.URL.Path] = r.Header.Get("Authorization")
		rs.mu.Unlock()
		_, _ = w.Write(rs.archive)
	}))
	t.Cleanup(rs.external.Close)
	rs.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.auth[r.URL.Path] = r.Header.Get("Authorization")
		rs.mu.Unlock()
		switch r.URL.Path {
		case "/charts/index.yaml":
			fmt.Fprintf(w, `apiVersion: v1
entries:
  demo:
  - apiVersion: v2
    name: demo
    version: 1.0.0
    appVersion: "2.0"
    description: Demo chart
    keywords: [demo, example]
    icon: http://insecure.example.com/icon.png
    digest: %s
    urls: [demo-1.0.0.tgz]
  - apiVersion: v2
    name: demo
    version: 1.1.0-rc.1
    urls: [demo-1.1.0-rc.1.tgz]
  - apiVersion: v2
    name: demo
    version: 0.9.0
    deprecated: true
    urls: [%s/ext/demo-0.9.0.tgz]
  - apiVersion: v2
    name: demo
    version: not-semver
    urls: [x.tgz]
  ../evil:
  - apiVersion: v2
    name: ../evil
    version: 1.0.0
    urls: [x.tgz]
  other:
  - apiVersion: v2
    name: other
    version: 3.0.0
    description: Something else
    urls: [other-3.0.0.tgz]
generated: "2026-01-01T00:00:00Z"
`, rs.digest, rs.external.URL)
		case "/charts/demo-1.0.0.tgz":
			_, _ = w.Write(rs.archive)
		case "/redirect/index.yaml":
			http.Redirect(w, r, strings.Replace(rs.URL, "https://", "http://", 1)+"/charts/index.yaml", http.StatusFound)
		case "/big/index.yaml":
			_, _ = w.Write([]byte("apiVersion: v1\nentries: {}\n# " + strings.Repeat("x", 4096) + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *repoServer) authSeen(path string) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.auth[path]
}

func TestFetchIndex(t *testing.T) {
	archive := chartArchive(t, demoChart("1.0.0"))
	rs := newRepoServer(t, archive, sha(archive))
	cfg := DefaultConfig()
	f := NewFetcher(cfg, rs.Client())
	cred := &Credentials{Username: "bot", Password: "pw"}

	ix, err := f.FetchIndex(context.Background(), rs.URL+"/charts", cred)
	if err != nil {
		t.Fatal(err)
	}
	if rs.authSeen("/charts/index.yaml") == "" {
		t.Fatal("credentials not sent to the repository")
	}
	charts, versions := ix.Counts()
	if charts != 2 || versions != 4 {
		t.Fatalf("got %d charts / %d versions: %+v", charts, versions, ix.Charts)
	}
	latest, _ := ix.Latest("demo")
	if latest.Version != "1.0.0" || latest.Icon != "" {
		t.Fatalf("latest %+v (pre-release must be skipped, http icon dropped)", latest)
	}
	if got := ix.Charts["demo"][0].Version; got != "1.1.0-rc.1" {
		t.Fatalf("not sorted newest first: %s", got)
	}

	tests := []struct {
		name  string
		query string
		depr  bool
		want  []string
	}{
		{"all", "", false, []string{"demo", "other"}},
		{"keyword", "EXAMPLE", false, []string{"demo"}},
		{"description", "else", false, []string{"other"}},
		{"none", "nothing", false, nil},
	}
	for _, tt := range tests {
		t.Run("search "+tt.name, func(t *testing.T) {
			var got []string
			for _, v := range ix.search(tt.query, tt.depr) {
				got = append(got, v.Name)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}

	// Encoded/decoded index is identical.
	content, digest, err := encodeIndex(ix)
	if err != nil || len(digest) != 64 {
		t.Fatal(err)
	}
	back, err := decodeIndex(content, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(ix)
	b, _ := json.Marshal(back)
	if string(a) != string(b) {
		t.Fatalf("roundtrip differs:\n%s\n%s", a, b)
	}
	if _, err := decodeIndex(content, 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("decoded size not bounded: %v", err)
	}
}

func TestFetchErrors(t *testing.T) {
	archive := chartArchive(t, demoChart("1.0.0"))
	rs := newRepoServer(t, archive, sha(archive))
	small := DefaultConfig()
	small.MaxIndexBytes = 1024
	fewEntries := DefaultConfig()
	fewEntries.MaxIndexEntries = 2
	tests := []struct {
		name    string
		cfg     Config
		url     string
		wantErr string
	}{
		{"not found", DefaultConfig(), rs.URL + "/missing", "HTTP 404"},
		{"too large", small, rs.URL + "/big", "size limit"},
		{"too many entries", fewEntries, rs.URL + "/charts", "size limit"},
		{"redirect to http", DefaultConfig(), rs.URL + "/redirect", "http://"},
		{"plain http", DefaultConfig(), strings.Replace(rs.URL, "https://", "http://", 1) + "/charts", "http://"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewFetcher(tt.cfg, rs.Client()).FetchIndex(context.Background(), tt.url, nil)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestDownloadHTTPChart(t *testing.T) {
	archive := chartArchive(t, demoChart("1.0.0"))
	rs := newRepoServer(t, archive, sha(archive))
	f := NewFetcher(DefaultConfig(), rs.Client())
	cred := &Credentials{Username: "bot", Password: "pw"}
	ix, err := f.FetchIndex(context.Background(), rs.URL+"/charts", cred)
	if err != nil {
		t.Fatal(err)
	}
	v100, _ := ix.Find("demo", "1.0.0")
	v090, _ := ix.Find("demo", "0.9.0")
	bad := v100
	bad.Digest = strings.Repeat("0", 64)
	tiny := DefaultConfig()
	tiny.MaxChartBytes = 100

	tests := []struct {
		name     string
		f        *Fetcher
		cv       ChartVersion
		wantErr  string
		authPath string
		wantAuth bool
	}{
		{"relative url, digest ok", f, v100, "", "/charts/demo-1.0.0.tgz", true},
		{"absolute url on another host: no credentials", f, v090, "", "external/ext/demo-0.9.0.tgz", false},
		{"digest mismatch", f, bad, "digest mismatch", "", false},
		{"too large", NewFetcher(tiny, rs.Client()), v100, "size limit", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, digest, err := tt.f.DownloadHTTPChart(context.Background(), rs.URL+"/charts", tt.cv, cred)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if digest != "sha256:"+sha(archive) || len(b) != len(archive) {
				t.Fatalf("digest %s", digest)
			}
			if got := rs.authSeen(tt.authPath) != ""; got != tt.wantAuth {
				t.Fatalf("credentials sent=%v, want %v", got, tt.wantAuth)
			}
			ch, err := LoadArchive(b)
			if err != nil || ch.Metadata.Name != "demo" {
				t.Fatalf("load: %v", err)
			}
		})
	}
}

func TestLoadArchiveDependencies(t *testing.T) {
	ch := demoChart("1.0.0")
	ch.Metadata.Dependencies = []*chart.Dependency{{Name: "redis", Version: "1.0.0", Repository: "https://charts.example.com"}}
	if _, err := LoadArchive(chartArchive(t, ch)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing bundled dependency accepted: %v", err)
	}
	if _, err := LoadArchive([]byte("not a tarball")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("garbage accepted: %v", err)
	}
}

// ociRegistry is a minimal OCI distribution server with one chart.
func ociRegistry(t *testing.T, archive []byte, user, pass string) *httptest.Server {
	t.Helper()
	layerDigest := "sha256:" + sha(archive)
	config := []byte(`{"name":"demo","version":"1.0.0","apiVersion":"v2"}`)
	configDigest := "sha256:" + sha(config)
	manifest, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": registry.ConfigMediaType, "digest": configDigest, "size": len(config)},
		"layers": []any{map[string]any{"mediaType": registry.ChartLayerMediaType, "digest": layerDigest, "size": len(archive)}},
	})
	manifestDigest := "sha256:" + sha(manifest)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != pass {
			w.Header().Set("Www-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/charts/demo/tags/list":
			_, _ = w.Write([]byte(`{"name":"charts/demo","tags":["0.9.0","1.0.0","latest","1.1.0-rc.1"]}`))
		case "/v2/charts/demo/manifests/1.0.0", "/v2/charts/demo/manifests/" + manifestDigest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", manifestDigest)
			w.Header().Set("Content-Length", fmt.Sprint(len(manifest)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifest)
			}
		case "/v2/charts/demo/blobs/" + layerDigest:
			w.Header().Set("Content-Length", fmt.Sprint(len(archive)))
			_, _ = w.Write(archive)
		case "/v2/charts/demo/blobs/" + configDigest:
			_, _ = w.Write(config)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOCI(t *testing.T) {
	archive := chartArchive(t, demoChart("1.0.0"))
	srv := ociRegistry(t, archive, "bot", "pw")
	repoURL := "oci://" + strings.TrimPrefix(srv.URL, "https://") + "/charts"
	cred := &Credentials{Username: "bot", Password: "pw"}
	disabled := DefaultConfig()
	disabled.AllowOCI = false
	small := DefaultConfig()
	small.MaxChartBytes = 64

	t.Run("versions", func(t *testing.T) {
		vs, err := NewFetcher(DefaultConfig(), srv.Client()).OCIVersions(context.Background(), repoURL, "demo", cred, 10)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(vs, ",") != "1.1.0-rc.1,1.0.0,0.9.0" {
			t.Fatalf("versions %v", vs)
		}
	})
	tests := []struct {
		name    string
		cfg     Config
		cred    *Credentials
		version string
		wantErr error
		errText string
	}{
		{"pull", DefaultConfig(), cred, "1.0.0", nil, ""},
		{"oci disabled", disabled, cred, "1.0.0", ErrOCIDisabled, ""},
		{"wrong credentials", DefaultConfig(), &Credentials{Username: "bot", Password: "nope"}, "1.0.0", nil, "401"},
		{"too large", small, cred, "1.0.0", ErrTooLarge, ""},
		{"unknown version", DefaultConfig(), cred, "2.0.0", nil, "fetch manifest"},
		{"invalid version", DefaultConfig(), cred, "latest", ErrInvalid, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, digest, err := NewFetcher(tt.cfg, srv.Client()).PullOCIChart(context.Background(), repoURL, "demo", tt.version, tt.cred)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err %v, want %v", err, tt.wantErr)
				}
			case tt.errText != "":
				if err == nil || !strings.Contains(err.Error(), tt.errText) {
					t.Fatalf("err %v, want %q", err, tt.errText)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if digest != "sha256:"+sha(archive) || len(b) != len(archive) {
					t.Fatalf("digest %s", digest)
				}
			}
		})
	}
	t.Run("versions disabled", func(t *testing.T) {
		if _, err := NewFetcher(disabled, srv.Client()).OCIVersions(context.Background(), repoURL, "demo", cred, 10); !errors.Is(err, ErrOCIDisabled) {
			t.Fatalf("err %v", err)
		}
	})
}

func TestChartCache(t *testing.T) {
	c := newChartCache(2, 1e9)
	id := uuid.New().String()
	c.put(id+"/a", []byte("a"), "da")
	c.put(id+"/b", []byte("b"), "db")
	c.put(id+"/c", []byte("c"), "dc")
	if _, _, ok := c.get(id + "/a"); ok {
		t.Fatal("oldest entry not evicted")
	}
	if d, dg, ok := c.get(id + "/c"); !ok || string(d) != "c" || dg != "dc" {
		t.Fatal("entry missing")
	}
	c.drop(id + "/")
	if _, _, ok := c.get(id + "/b"); ok {
		t.Fatal("drop did not remove entries")
	}
}
