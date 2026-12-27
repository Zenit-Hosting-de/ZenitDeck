package kubeproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"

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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackingCloser struct {
	io.Reader
	closed atomic.Bool
}

func (c *trackingCloser) Close() error {
	c.closed.Store(true)
	return nil
}

func TestHeaderStrippingConnectionAndNonCanonical(t *testing.T) {
	var got http.Header
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)
	front := newFront(t, backend, false, userGrant)

	req, _ := http.NewRequest(http.MethodGet, front.URL+"/api/v1/namespaces/default/pods", nil)
	req.Header.Set("Authorization", "Bearer client-token")
	req.Header.Set("Proxy-Authorization", "Basic secret")
	req.Header.Set("Impersonate-User", "system:admin")
	req.Header.Set("Impersonate-Group", "system:masters")
	req.Header.Set("Impersonate-Uid", "0")
	req.Header.Set("Impersonate-Extra-Scopes", "all")
	req.Header.Set("X-Remote-User", "root")
	req.Header.Set("X-Forwarded-For", "198.51.100.1")
	req.Header.Set("Forwarded", "for=198.51.100.1")
	req.Header.Add("Connection", "X-Hop-A, Impersonate-User, Authorization")
	req.Header.Set("X-Hop-A", "secret-a")
	req.Header.Set("Te", "trailers")
	req.Header.Set("X-Keep", "ok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if got.Get("Authorization") != "Bearer sa-token" ||
		got.Get("Impersonate-User") != userGrant.User ||
		strings.Join(got.Values("Impersonate-Group"), ",") != strings.Join(userGrant.Groups, ",") {
		t.Fatalf("unexpected agent identity headers: %v", got)
	}
	for _, h := range []string{
		"Proxy-Authorization", "Impersonate-Uid", "Impersonate-Extra-Scopes",
		"X-Remote-User", "X-Forwarded-For", "Forwarded", "X-Hop-A", "Connection",
	} {
		if len(got.Values(h)) != 0 {
			t.Errorf("header %s leaked upstream: %v", h, got.Values(h))
		}
	}
	if got.Get("X-Keep") != "ok" || got.Get("Te") != "trailers" {
		t.Errorf("legitimate headers lost: X-Keep=%q Te=%q", got.Get("X-Keep"), got.Get("Te"))
	}

	// Te nominated in Connection must be stripped.
	reqTe, _ := http.NewRequest(http.MethodGet, front.URL+"/api/v1/namespaces/default/pods", nil)
	reqTe.Header.Set("Connection", "te")
	reqTe.Header.Set("Te", "trailers")
	respTe, err := http.DefaultClient.Do(reqTe)
	if err != nil {
		t.Fatal(err)
	}
	respTe.Body.Close()
	if got.Get("Te") != "" {
		t.Errorf("Connection-nominated Te header leaked: %q", got.Get("Te"))
	}

	// Direct rewrite with non-canonical map keys (both user and background).
	target, _ := url.Parse("https://kubernetes.default.svc")
	p, err := New(Options{Target: target, Token: staticToken("sa-token"), Transport: failingTransport{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		grant *tunnelauth.Grant
	}{
		{"user", userGrant},
		{"background", &tunnelauth.Grant{StreamID: "bg", Background: true}},
	} {
		t.Run("non-canonical/"+tc.name, func(t *testing.T) {
			in := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/default/pods", nil)
			in = in.WithContext(contextWith(in.Context(), &upstreamAuth{token: "sa-token", grant: tc.grant}))
			in.Header["impersonate-user"] = []string{"system:admin"}
			in.Header["impersonate-group"] = []string{"system:masters"}
			in.Header["impersonate-uid"] = []string{"0"}
			in.Header["impersonate-extra-foo"] = []string{"bar"}
			in.Header["x-remote-user"] = []string{"root"}
			in.Header["x-forwarded-host"] = []string{"evil.example"}
			in.Header["forwarded"] = []string{"for=1.2.3.4"}
			in.Header["proxy-authorization"] = []string{"Basic x"}
			in.Header["connection"] = []string{"x-noncanon-hop, impersonate-user"}
			in.Header["x-noncanon-hop"] = []string{"secret"}
			in.Header["X-Keep"] = []string{"ok"}
			out := in.Clone(in.Context())
			p.rewrite(&httputil.ProxyRequest{In: in, Out: out})

			if out.Header.Get("Authorization") != "Bearer sa-token" {
				t.Errorf("Authorization = %q", out.Header.Get("Authorization"))
			}
			if tc.grant.Background {
				if len(out.Header.Values("Impersonate-User")) != 0 || len(out.Header.Values("Impersonate-Group")) != 0 {
					t.Errorf("background impersonated: %v", out.Header)
				}
			} else if out.Header.Get("Impersonate-User") != tc.grant.User {
				t.Errorf("Impersonate-User = %q", out.Header.Get("Impersonate-User"))
			}
			for k := range out.Header {
				lk := strings.ToLower(k)
				if lk == "x-noncanon-hop" || lk == "impersonate-uid" || strings.HasPrefix(lk, "impersonate-extra-") ||
					strings.HasPrefix(lk, "x-remote-") || strings.HasPrefix(lk, "x-forwarded-") ||
					lk == "forwarded" || lk == "proxy-authorization" || lk == "connection" {
					t.Errorf("header %q survived rewrite: %v", k, out.Header[k])
				}
				if tc.grant.Background && strings.HasPrefix(lk, "impersonate-") {
					t.Errorf("background header %q survived rewrite: %v", k, out.Header[k])
				}
				if k != "Impersonate-User" && k != "Impersonate-Group" && strings.HasPrefix(lk, "impersonate-") {
					t.Errorf("non-canonical impersonate header %q survived rewrite", k)
				}
			}
			if out.Header.Get("X-Keep") != "ok" {
				t.Errorf("X-Keep lost")
			}
		})
	}

	// Non-canonical upgrade headers must fail IsReadRequest.
	nonCanonUp := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/api/v1/pods"}, Header: http.Header{"upgrade": {"websocket"}}}
	if IsReadRequest(nonCanonUp) {
		t.Fatal("non-canonical upgrade header classified as read")
	}
	nonCanonConn := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/api/v1/pods"}, Header: http.Header{"connection": {"upgrade"}}}
	if IsReadRequest(nonCanonConn) {
		t.Fatal("non-canonical connection upgrade header classified as read")
	}

	// Allowed WebSocket exec upgrade preserves Upgrade while stripping
	// Connection-nominated hop-by-hop and spoofed Impersonate-* headers. Use a
	// raw HTTP/1.1 dial because WebSocket client libraries overwrite Connection.
	var execHeaders atomic.Value
	wsBackend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		execHeaders.Store(r.Header.Clone())
		websocket.Handler(func(ws *websocket.Conn) { _, _ = io.Copy(ws, ws) }).ServeHTTP(w, r)
	}))
	t.Cleanup(wsBackend.Close)
	wsFront := newFront(t, wsBackend, false, userGrant)
	u, err := url.Parse(wsFront.URL + "/api/v1/namespaces/default/pods/p/exec?command=sh")
	if err != nil {
		t.Fatal(err)
	}
	rawConn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	_ = rawConn.SetDeadline(time.Now().Add(5 * time.Second))
	rawUpgrade := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Origin: " + wsFront.URL + "\r\n" +
		"Authorization: Bearer client-token\r\n" +
		"Connection: Upgrade, X-Hop-Exec, Impersonate-Extra-Role, Authorization\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"X-Hop-Exec: secret-exec\r\n" +
		"Impersonate-User: system:admin\r\n" +
		"Impersonate-Extra-Role: cluster-admin\r\n\r\n"
	if _, err := io.WriteString(rawConn, rawUpgrade); err != nil {
		t.Fatal(err)
	}
	wsResp, err := http.ReadResponse(bufio.NewReader(rawConn), nil)
	if err != nil {
		t.Fatal(err)
	}
	wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("raw upgrade status %d, want 101", wsResp.StatusCode)
	}
	eh := execHeaders.Load().(http.Header)
	if eh.Get("Authorization") != "Bearer sa-token" || eh.Get("Impersonate-User") != userGrant.User ||
		strings.Join(eh.Values("Impersonate-Group"), ",") != strings.Join(userGrant.Groups, ",") ||
		!strings.EqualFold(eh.Get("Upgrade"), "websocket") ||
		!strings.EqualFold(eh.Get("Connection"), "upgrade") ||
		len(eh.Values("X-Hop-Exec")) != 0 || len(eh.Values("Impersonate-Extra-Role")) != 0 {
		t.Fatalf("unexpected exec upstream headers: %v", eh)
	}
}

func TestErrorScrubbing(t *testing.T) {
	target, _ := url.Parse("https://kubernetes.default.svc")

	t.Run("nested url.Error scrubbed from response and query omitted from log", func(t *testing.T) {
		var buf bytes.Buffer
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			inner := &url.Error{Op: "Get", URL: "https://10.96.0.1:443/api?secretarg=hunter2", Err: errors.New("dial tcp 10.96.0.1:443: /var/run/secrets/token: bearer=supersecret")}
			return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: inner}
		})
		p, err := New(Options{Target: target, Token: staticToken("t"), Transport: tr,
			Logger: slog.New(slog.NewTextHandler(&buf, nil))})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/default/pods/p/log?secretarg=hunter2", nil)
		r = r.WithContext(tunnelauth.WithGrant(r.Context(), userGrant))
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want 502", w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, "kubernetes API server unreachable") {
			t.Fatalf("unexpected body: %s", body)
		}
		for _, leak := range []string{"10.96.0.1", "/var/run/secrets/token", "supersecret", "hunter2"} {
			if strings.Contains(body, leak) {
				t.Errorf("response leaked %q: %s", leak, body)
			}
		}
		if strings.Contains(buf.String(), "hunter2") || !strings.Contains(buf.String(), "supersecret") {
			t.Errorf("unexpected server log: %q", buf.String())
		}
	})

	t.Run("canceled and deadline exceeded", func(t *testing.T) {
		for _, tc := range []struct {
			err     error
			want    int
			wantMsg string
		}{
			{context.Canceled, http.StatusBadGateway, "request canceled"},
			{context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout waiting for kubernetes API server"},
		} {
			p, err := New(Options{Target: target, Token: staticToken("t"),
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, tc.err }),
				Logger:    slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, "/api/v1/pods", nil)
			r = r.WithContext(tunnelauth.WithGrant(r.Context(), userGrant))
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.wantMsg) {
				t.Fatalf("err=%v: got %d %s, want %d %q", tc.err, w.Code, w.Body.String(), tc.want, tc.wantMsg)
			}
		}
	})

	t.Run("missing token file path not leaked", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "secret-sa-token")
		p, err := New(Options{Target: target, Token: &FileTokenSource{Path: missing}, Transport: failingTransport{},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/pods", nil)
		r = r.WithContext(tunnelauth.WithGrant(r.Context(), userGrant))
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "secret-sa-token") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("unsolicited 101 closed and rejected", func(t *testing.T) {
		tc := &trackingCloser{Reader: strings.NewReader("")}
		p, err := New(Options{Target: target, Token: staticToken("t"),
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusSwitchingProtocols,
					Header:     http.Header{"Connection": {"Upgrade"}, "Upgrade": {"h2c"}},
					Body:       tc,
					Request:    r,
				}, nil
			}),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/default/pods/p/exec", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r = r.WithContext(tunnelauth.WithGrant(r.Context(), userGrant))
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want 502", w.Code)
		}
		if !tc.closed.Load() {
			t.Fatal("mismatched 101 response body was not closed")
		}
	})
}

func TestCanceledWatchAndExecStreams(t *testing.T) {
	watchEnded := make(chan struct{}, 1)
	execEnded := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/pods", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, `{"type":"ADDED"}`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		select {
		case watchEnded <- struct{}{}:
		default:
		}
	})
	mux.Handle("/api/v1/namespaces/default/pods/p/exec", websocket.Handler(func(ws *websocket.Conn) {
		defer func() {
			select {
			case execEnded <- struct{}{}:
			default:
			}
		}()
		_, _ = io.Copy(ws, ws)
	}))
	backend := httptest.NewTLSServer(mux)
	t.Cleanup(backend.Close)
	front := newFront(t, backend, false, userGrant)

	// Canceled watch stream.
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, front.URL+"/api/v1/pods?watch=1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, "ADDED") {
		resp.Body.Close()
		t.Fatalf("first event: %q %v", line, err)
	}
	cancel()
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	select {
	case <-watchEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream watch did not observe cancellation")
	}

	// Closed WebSocket exec stream tears down upstream handler cleanly.
	wsURL := "ws" + strings.TrimPrefix(front.URL, "http") + "/api/v1/namespaces/default/pods/p/exec?command=sh"
	ws, err := websocket.Dial(wsURL, "", front.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Write([]byte("ping")); err != nil {
		ws.Close()
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := ws.Read(buf); err != nil {
		ws.Close()
		t.Fatal(err)
	}
	_ = ws.Close()
	select {
	case <-execEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream exec handler did not exit after client close")
	}
}

func TestMultiValueAndNonCanonicalUpgradeRejected(t *testing.T) {
	target, _ := url.Parse("https://kubernetes.default.svc")
	for _, tc := range []struct {
		name string
		hdr  http.Header
	}{
		{
			name: "multi-value Upgrade headers",
			hdr: http.Header{
				"Connection": {"Upgrade"},
				"Upgrade":    {"websocket", "h2c"},
			},
		},
		{
			name: "canonical and non-canonical Upgrade headers",
			hdr: http.Header{
				"Connection": {"Upgrade"},
				"Upgrade":    {"websocket"},
				"upgrade":    {"h2c"},
			},
		},
		{
			name: "non-canonical upgrade header only",
			hdr: http.Header{
				"Connection": {"Upgrade"},
				"upgrade":    {"websocket"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tcBody := &trackingCloser{Reader: strings.NewReader("")}
			var forwarded http.Header
			p, err := New(Options{Target: target, Token: staticToken("t"),
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					forwarded = r.Header.Clone()
					return &http.Response{
						StatusCode: http.StatusSwitchingProtocols,
						Header:     http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
						Body:       tcBody,
						Request:    r,
					}, nil
				}),
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/default/pods/p/exec", nil)
			r.Header = tc.hdr.Clone()
			r = r.WithContext(tunnelauth.WithGrant(r.Context(), userGrant))
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			if w.Code != http.StatusBadGateway {
				t.Fatalf("status %d, want 502", w.Code)
			}
			if forwarded.Get("Upgrade") != "" || forwarded.Get("upgrade") != "" || strings.Contains(strings.ToLower(forwarded.Get("Connection")), "upgrade") {
				t.Fatalf("upgrade headers forwarded: %v", forwarded)
			}
			if !tcBody.closed.Load() {
				t.Fatal("rejected 101 response body was not closed")
			}
		})
	}
}
