package kubeproxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/tunnelauth"
)

type staticToken string

func (s staticToken) Token() (string, error) { return string(s), nil }

type seen struct {
	Method        string
	Authorization string
	User          string
	Groups        []string
	Others        []string // any other identity header
}

// backend is a fake TLS API server. /echo reports the identity headers it
// received, /watch streams, .../exec is a WebSocket echo.
func newBackend(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/default/pods", func(w http.ResponseWriter, r *http.Request) {
		s := seen{Method: r.Method, Authorization: r.Header.Get("Authorization"), User: r.Header.Get("Impersonate-User"), Groups: r.Header.Values("Impersonate-Group")}
		for k := range r.Header {
			lk := strings.ToLower(k)
			if (strings.HasPrefix(lk, "impersonate-") && lk != "impersonate-user" && lk != "impersonate-group") || strings.HasPrefix(lk, "x-remote-") {
				s.Others = append(s.Others, k)
			}
		}
		sort.Strings(s.Others)
		_ = json.NewEncoder(w).Encode(s)
	})
	mux.HandleFunc("/api/v1/pods", func(w http.ResponseWriter, r *http.Request) {
		// watch: the first event must reach the client before the response ends.
		_, _ = fmt.Fprintln(w, `{"type":"ADDED"}`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.Handle("/api/v1/namespaces/default/pods/p/exec", websocket.Handler(func(ws *websocket.Conn) { _, _ = io.Copy(ws, ws) }))
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newFront serves the proxy with the given grant in the request context.
func newFront(t *testing.T, backend *httptest.Server, readOnly bool, g *tunnelauth.Grant) *httptest.Server {
	t.Helper()
	target, _ := url.Parse(backend.URL)
	tr := NewTransport(backend.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs)
	p, err := New(Options{Target: target, Token: staticToken("sa-token"), ReadOnlyMode: readOnly, Transport: tr,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g != nil {
			r = r.WithContext(tunnelauth.WithGrant(r.Context(), g))
		}
		p.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	return front
}

var userGrant = &tunnelauth.Grant{StreamID: "s1", User: "zenitdeck:user:alice", Groups: []string{"zenitdeck:role:operator", "zenitdeck:authenticated"}}

func TestHeaderStrippingAndImpersonation(t *testing.T) {
	backend := newBackend(t)
	tests := []struct {
		name      string
		grant     *tunnelauth.Grant
		wantUser  string
		wantGroup []string
	}{
		{"impersonated user", userGrant, "zenitdeck:user:alice", []string{"zenitdeck:role:operator", "zenitdeck:authenticated"}},
		{"background without impersonation", &tunnelauth.Grant{StreamID: "s2", Background: true}, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			front := newFront(t, backend, false, tt.grant)
			req, _ := http.NewRequest(http.MethodGet, front.URL+"/api/v1/namespaces/default/pods", nil)
			req.Header.Set("Authorization", "Bearer stolen")
			req.Header.Set("Proxy-Authorization", "Basic x")
			req.Header.Set("Impersonate-User", "system:admin")
			req.Header.Add("impersonate-group", "system:masters")
			req.Header.Set("Impersonate-Uid", "0")
			req.Header.Set("Impersonate-Extra-Scopes", "all")
			req.Header.Set("X-Remote-User", "root")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var s seen
			if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
				t.Fatal(err)
			}
			if s.Authorization != "Bearer sa-token" {
				t.Errorf("Authorization = %q", s.Authorization)
			}
			if s.User != tt.wantUser || strings.Join(s.Groups, ",") != strings.Join(tt.wantGroup, ",") {
				t.Errorf("impersonation = %q %v", s.User, s.Groups)
			}
			if len(s.Others) > 0 {
				t.Errorf("identity headers passed through: %v", s.Others)
			}
		})
	}
}

func TestStripIdentityHeaders(t *testing.T) {
	h := http.Header{}
	for _, k := range []string{"Authorization", "Proxy-Authorization", "Impersonate-User", "Impersonate-Group", "Impersonate-Uid", "Impersonate-Extra-Foo", "X-Remote-Group", "Accept", "Content-Type"} {
		h.Set(k, "v")
	}
	h["impersonate-user"] = []string{"raw lower case key"}
	StripIdentityHeaders(h)
	var keys []string
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "Accept,Content-Type" {
		t.Fatalf("remaining headers %v", keys)
	}
}

func TestIsReadRequest(t *testing.T) {
	tests := []struct {
		method, target string
		upgrade        bool
		want           bool
	}{
		{"GET", "/api/v1/namespaces/default/pods", false, true},
		{"GET", "/api/v1/namespaces/default/pods?watch=1", false, true},
		{"HEAD", "/version", false, true},
		{"GET", "/api/v1/namespaces/default/pods/p/log", false, true},
		{"GET", "/api/v1/namespaces/default/pods/proxy", false, true}, // a pod named "proxy"
		{"GET", "/apis/apps/v1/namespaces/default/deployments/d", false, true},
		{"POST", "/api/v1/namespaces/default/pods", false, false},
		{"PUT", "/api/v1/namespaces/default/pods/p", false, false},
		{"PATCH", "/api/v1/namespaces/default/pods/p", false, false},
		{"DELETE", "/api/v1/namespaces/default/pods/p", false, false},
		{"GET", "/api/v1/namespaces/default/pods/p/exec?command=sh", false, false},
		{"GET", "/api/v1/namespaces/default/pods/p/exec?command=sh", true, false},
		{"GET", "/api/v1/namespaces/default/pods/p/attach", false, false},
		{"GET", "/api/v1/namespaces/default/pods/p/portforward", false, false},
		{"GET", "/api/v1/namespaces/default/services/s/proxy/admin", false, false},
		{"GET", "/api/v1/nodes/n1/proxy/metrics", false, false},
		{"GET", "/api/v1/proxy/namespaces/default/pods/p", false, false},
		{"GET", "/api/v1/namespaces/default/pods/p%2Fexec", false, false},
		{"GET", "/api/v1/namespaces/default/pods", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.target, nil)
			if tt.upgrade {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "websocket")
			}
			if got := IsReadRequest(r); got != tt.want {
				t.Fatalf("IsReadRequest = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReadOnlyEnforcement(t *testing.T) {
	backend := newBackend(t)
	bg := &tunnelauth.Grant{StreamID: "s", Background: true}
	tests := []struct {
		name     string
		readOnly bool
		grant    *tunnelauth.Grant
		method   string
		want     int
	}{
		{"full mode user write", false, userGrant, http.MethodPost, http.StatusOK},
		{"full mode user read", false, userGrant, http.MethodGet, http.StatusOK},
		{"readonly mode user write", true, userGrant, http.MethodPost, http.StatusForbidden},
		{"readonly mode user delete", true, userGrant, http.MethodDelete, http.StatusForbidden},
		{"readonly mode user read", true, userGrant, http.MethodGet, http.StatusOK},
		{"background write", false, bg, http.MethodPost, http.StatusForbidden},
		{"background read", false, bg, http.MethodGet, http.StatusOK},
		{"no grant", false, nil, http.MethodGet, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			front := newFront(t, backend, tt.readOnly, tt.grant)
			req, _ := http.NewRequest(tt.method, front.URL+"/api/v1/namespaces/default/pods", strings.NewReader("{}"))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tt.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tt.want)
			}
			if resp.StatusCode == http.StatusForbidden {
				var st map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&st)
				if st["kind"] != "Status" || st["reason"] != "Forbidden" {
					t.Fatalf("not a Kubernetes Status: %v", st)
				}
			}
		})
	}
}

func TestWebSocketUpgrade(t *testing.T) {
	backend := newBackend(t)
	tests := []struct {
		name     string
		readOnly bool
		grant    *tunnelauth.Grant
		wantOK   bool
	}{
		{"full mode exec", false, userGrant, true},
		{"readonly mode exec refused", true, userGrant, false},
		{"background exec refused", false, &tunnelauth.Grant{StreamID: "s", Background: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			front := newFront(t, backend, tt.readOnly, tt.grant)
			wsURL := "ws" + strings.TrimPrefix(front.URL, "http") + "/api/v1/namespaces/default/pods/p/exec?command=sh"
			ws, err := websocket.Dial(wsURL, "", front.URL)
			if !tt.wantOK {
				if err == nil {
					ws.Close()
					t.Fatal("upgrade was allowed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			for _, msg := range []string{"echo 1", "second message"} {
				if _, err := ws.Write([]byte(msg)); err != nil {
					t.Fatal(err)
				}
				buf := make([]byte, 64)
				_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
				n, err := ws.Read(buf)
				if err != nil || string(buf[:n]) != msg {
					t.Fatalf("echo %q, %v", buf[:n], err)
				}
			}
		})
	}
}

func TestWatchIsStreamed(t *testing.T) {
	front := newFront(t, newBackend(t), true, userGrant)
	resp, err := http.Get(front.URL + "/api/v1/pods?watch=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	done := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		done <- line
	}()
	select {
	case line := <-done:
		if !strings.Contains(line, "ADDED") {
			t.Fatalf("line %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch event was not flushed")
	}
}

func TestFileTokenSourceReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	now := time.Unix(1000, 0)
	src := &FileTokenSource{Path: path, Reload: time.Minute, Now: func() time.Time { return now }}
	if _, err := src.Token(); err == nil {
		t.Fatal("missing token file accepted")
	}
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("tok-1\n")
	steps := []struct {
		name    string
		advance time.Duration
		file    string
		want    string
	}{
		{"initial read", 0, "", "tok-1"},
		{"cached before reload", 30 * time.Second, "tok-2", "tok-1"},
		{"rotated token picked up", 31 * time.Second, "", "tok-2"},
		{"invalid content keeps old token", 2 * time.Minute, "bad token", "tok-2"},
	}
	for _, s := range steps {
		now = now.Add(s.advance)
		if s.file != "" {
			write(s.file)
		}
		got, err := src.Token()
		if err != nil || got != s.want {
			t.Fatalf("%s: got %q, %v; want %q", s.name, got, err, s.want)
		}
	}
}

func TestNewValidation(t *testing.T) {
	u, _ := url.Parse("http://insecure")
	if _, err := New(Options{Target: u, Token: staticToken("x")}); err == nil {
		t.Fatal("http target accepted")
	}
	u, _ = url.Parse("https://k8s")
	if _, err := New(Options{Target: u}); err == nil {
		t.Fatal("missing token source accepted")
	}
	if _, err := New(Options{Target: u, Token: staticToken("x")}); err == nil {
		t.Fatal("missing root CAs accepted")
	}
}
