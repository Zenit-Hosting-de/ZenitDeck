package kubeproxy

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/tunnelauth"
)

func TestIsReadRequestNonCanonicalPaths(t *testing.T) {
	for _, p := range []string{
		"/api/v1/namespaces/default/pods/p/./exec",
		"/api/v1/namespaces/default/pods/p/exec/.",
		"/api/v1/namespaces/default/services/s/./proxy/admin",
		"/api/v1/nodes/n1/./proxy",
		`/api/v1/namespaces/default/pods/p\exec`,
		"/api/v1//namespaces/default/pods/p/exec",
		"/api/v1/namespaces/default/pods/p/../q/exec",
	} {
		t.Run(p, func(t *testing.T) {
			r := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: p}, Header: http.Header{}}
			if IsReadRequest(r) {
				t.Fatalf("non-canonical path %q classified as read", p)
			}
		})
	}
}

func TestIsSecretRequest(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"/api/v1/namespaces/zenitdeck-system/secrets/zenitdeck-cluster-agent", true},
		{"/api/v1/namespaces/zenitdeck-system/secrets", true},
		{"/api/v1/secrets", true},
		{"/api/v1/watch/namespaces/zenitdeck-system/secrets/zenitdeck-cluster-agent", true},
		{"/api/v1/watch/secrets", true},
		{"/api/v1/namespaces/zenitdeck-system/secrets/./zenitdeck-cluster-agent", true},
		{"/api/v1/namespaces/secrets", false}, // a namespace named "secrets"
		{"/api/v1/namespaces/default/pods/secrets", false},
		{"/api/v1/namespaces/default/configmaps", false},
		{"/apis/apps/v1/namespaces/default/secrets", false}, // not core/v1
		{"/version", false},
		{"/api", false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			r := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: tt.path}, Header: http.Header{}}
			if got := IsSecretRequest(r); got != tt.want {
				t.Fatalf("IsSecretRequest = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBackgroundSecretAccessRefused(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"kind":"Secret"}`)
	}))
	t.Cleanup(backend.Close)
	tests := []struct {
		name  string
		grant *tunnelauth.Grant
		want  int
	}{
		{"background", &tunnelauth.Grant{StreamID: "s", Background: true}, http.StatusForbidden},
		// An impersonated user is subject to its own RBAC in the API server.
		{"impersonated user", userGrant, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hits.Store(0)
			front := newFront(t, backend, false, tt.grant)
			resp, err := http.Get(front.URL + "/api/v1/namespaces/zenitdeck-system/secrets/zenitdeck-cluster-agent")
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tt.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tt.want)
			}
			if tt.want == http.StatusForbidden && hits.Load() != 0 {
				t.Fatal("refused request reached the API server")
			}
		})
	}
}

func TestRequestBodyLimit(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", int(n%10)))
	}))
	t.Cleanup(backend.Close)
	target, _ := url.Parse(backend.URL)
	p, err := New(Options{
		Target: target, Token: staticToken("t"), MaxRequestBodyBytes: 1024,
		Transport: NewTransport(backend.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs),
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.ServeHTTP(w, r.WithContext(tunnelauth.WithGrant(r.Context(), userGrant)))
	}))
	t.Cleanup(front.Close)

	tests := []struct {
		name    string
		size    int
		chunked bool
		want    int
	}{
		{"small", 512, false, http.StatusOK},
		{"exact limit", 1024, false, http.StatusOK},
		{"content-length too large", 4096, false, http.StatusRequestEntityTooLarge},
		{"chunked too large", 1 << 20, true, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body io.Reader = bytes.NewReader(make([]byte, tt.size))
			if tt.chunked {
				body = io.LimitReader(zeroReader{}, int64(tt.size)) // unknown length: chunked
			}
			req, _ := http.NewRequest(http.MethodPost, front.URL+"/api/v1/namespaces/default/configmaps", body)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tt.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tt.want)
			}
		})
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type failingTransport struct{}

func (failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: errors.New("connection refused")}
}

func TestUpstreamErrorLogOmitsQuery(t *testing.T) {
	var buf bytes.Buffer
	target, _ := url.Parse("https://kubernetes.default.svc")
	p, err := New(Options{Target: target, Token: staticToken("t"), Transport: failingTransport{},
		Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/default/pods/p/log?container=c&secretarg=hunter2", nil)
	r = r.WithContext(tunnelauth.WithGrant(r.Context(), userGrant))
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d", w.Code)
	}
	if strings.Contains(buf.String(), "hunter2") || !strings.Contains(buf.String(), "connection refused") {
		t.Fatalf("log %q", buf.String())
	}
}

// FuzzIsReadRequest checks that a path accepted as a read cannot reach a
// non-read subresource after the API server (or any intermediary) cleans or
// unescapes it, and that classification never panics.
func FuzzIsReadRequest(f *testing.F) {
	for _, s := range []string{
		"/api/v1/namespaces/default/pods",
		"/api/v1/namespaces/default/pods/p/exec",
		"/api/v1/namespaces/default/pods/p/./exec",
		"/api/v1/nodes/n/proxy/metrics",
		"/apis/apps/v1/namespaces/d/deployments/x",
		"/api/v1/namespaces/default/pods/p%2Fexec",
		"/api/v1/proxy/namespaces/default/pods/p",
		"/api/v1/watch/namespaces/ns/secrets/s",
		"//api/v1",
		"/",
		"",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		u, err := url.ParseRequestURI(raw)
		if err != nil {
			return
		}
		r := &http.Request{Method: http.MethodGet, URL: u, Header: http.Header{}}
		read := IsReadRequest(r)
		secret := IsSecretRequest(r)
		if !read {
			return
		}
		cleaned := path.Clean(u.Path)
		if cleaned != strings.TrimSuffix(u.Path, "/") && cleaned != u.Path {
			t.Fatalf("non-canonical path %q (clean %q) accepted as read", u.Path, cleaned)
		}
		if sub := subresource(cleaned); nonReadSubresources[sub] {
			t.Fatalf("path %q reaches subresource %q after cleaning", u.Path, sub)
		}
		cr := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: cleaned}, Header: http.Header{}}
		if IsSecretRequest(cr) != secret {
			t.Fatalf("secret classification of %q changes after cleaning", u.Path)
		}
	})
}
