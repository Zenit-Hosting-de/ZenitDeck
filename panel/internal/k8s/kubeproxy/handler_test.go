package kubeproxy_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel/tunneltest"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"
)

// fakeStore authenticates tokens from a map (hash -> Auth).
type fakeStore struct {
	mu        sync.Mutex
	tokens    map[string]kubeproxy.Auth
	touched   int
	authCalls int
	fail      error
	gate      chan struct{}
	entered   chan struct{}
}

func (s *fakeStore) add(a kubeproxy.Auth) string {
	tok, _ := kubeproxy.NewToken()
	s.mu.Lock()
	s.tokens[string(kubeproxy.HashToken(tok))] = a
	s.mu.Unlock()
	return tok
}

func (s *fakeStore) revoke(tok string) {
	s.mu.Lock()
	delete(s.tokens, string(kubeproxy.HashToken(tok)))
	s.mu.Unlock()
}

func (s *fakeStore) Authenticate(_ context.Context, hash []byte) (kubeproxy.Auth, error) {
	s.mu.Lock()
	s.authCalls++
	gate, entered := s.gate, s.entered
	s.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if gate != nil {
		<-gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return kubeproxy.Auth{}, s.fail
	}
	a, ok := s.tokens[string(hash)]
	if !ok {
		return kubeproxy.Auth{}, kubeproxy.ErrUnauthenticated
	}
	return a, nil
}

func (s *fakeStore) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authCalls
}

func (s *fakeStore) Touch(context.Context, uuid.UUID) error {
	s.mu.Lock()
	s.touched++
	s.mu.Unlock()
	return nil
}

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (f *fakeAudit) Write(_ context.Context, e audit.Entry) error {
	f.mu.Lock()
	f.entries = append(f.entries, e)
	f.mu.Unlock()
	return nil
}

func (f *fakeAudit) all() []audit.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]audit.Entry(nil), f.entries...)
}

// upstream is a fake API server recording what reached it.
type upstream struct {
	mu   sync.Mutex
	seen []*http.Request
}

func (u *upstream) record(r *http.Request) {
	u.mu.Lock()
	u.seen = append(u.seen, r.Clone(context.Background()))
	u.mu.Unlock()
}

func (u *upstream) last() *http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.seen) == 0 {
		return nil
	}
	return u.seen[len(u.seen)-1]
}

func (u *upstream) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		u.record(r)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = fmt.Fprintf(w, `{"kind":"Status","path":%q,"user":%q}`, r.URL.Path, r.Header.Get("Impersonate-User"))
	})
	mux.HandleFunc("DELETE /api/v1/namespaces/forbidden", func(w http.ResponseWriter, r *http.Request) {
		u.record(r)
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("GET /api/v1/pods", func(w http.ResponseWriter, r *http.Request) {
		u.record(r)
		if r.URL.Query().Get("watch") != "true" {
			_, _ = io.WriteString(w, `{"kind":"PodList"}`)
			return
		}
		fl := w.(http.Flusher)
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "{\"type\":\"ADDED\",\"n\":%d}\n", i); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
	mux.HandleFunc("GET /api/v1/namespaces/default/pods/p/exec", func(w http.ResponseWriter, r *http.Request) {
		u.record(r)
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"v5.channel.k8s.io"}})
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(1 << 20)
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	})
	return mux
}

type env struct {
	tun   *tunneltest.Env
	store *fakeStore
	audit *fakeAudit
	api   *upstream
	srv   *httptest.Server
	auth  kubeproxy.Auth
}

func newEnv(t *testing.T, mutate func(*k8sconfig.Config)) *env {
	t.Helper()
	api := &upstream{}
	up := httptest.NewServer(api.handler())
	t.Cleanup(up.Close)
	dial, host := tunneltest.HTTPUpstream(up.URL)
	tun := tunneltest.Start(t, tunneltest.Options{Upstream: dial, UpstreamHost: host})
	cfg := k8sconfig.Default()
	cfg.ProxyAuthRateLimit.Burst = 100
	cfg.ProxyAuthRateLimit.Every = k8sconfig.D(time.Hour)
	if mutate != nil {
		mutate(&cfg)
	}
	st := &fakeStore{tokens: map[string]kubeproxy.Auth{}}
	al := &fakeAudit{}
	h := kubeproxy.New(st, tun.Gateway, al, nil, cfg)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(web.WithClientIP(r.Context(), "192.0.2.10")))
	}))
	t.Cleanup(srv.Close)
	return &env{tun: tun, store: st, audit: al, api: api, srv: srv, auth: kubeproxy.Auth{
		TokenID: uuid.New(), UserID: uuid.New(), ClusterID: tun.ClusterID, ExpiresAt: time.Now().Add(time.Hour),
		Username: "alice", Role: "operator", ClusterName: "prod", AgentMode: "full",
	}}
}

func (e *env) url(path string) string {
	return e.srv.URL + kubeproxy.PathPrefix + e.tun.ClusterID.String() + path
}

func do(t *testing.T, method, url, token string, body io.Reader) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, body)
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func TestAuthentication(t *testing.T) {
	e := newEnv(t, nil)
	valid := e.store.add(e.auth)
	other := e.auth
	other.ClusterID = uuid.New()
	otherCluster := e.store.add(other)
	unknown, _ := kubeproxy.NewToken()

	tests := []struct {
		name   string
		url    string
		header string
		want   int
	}{
		{"valid", e.url("/api/v1/namespaces"), "Bearer " + valid, http.StatusOK},
		{"lowercase scheme", e.url("/api/v1/namespaces"), "bearer " + valid, http.StatusOK},
		{"missing header", e.url("/api/v1/namespaces"), "", http.StatusUnauthorized},
		{"basic auth", e.url("/api/v1/namespaces"), "Basic YTpi", http.StatusUnauthorized},
		{"session token format", e.url("/api/v1/namespaces"), "Bearer zds_" + strings.Repeat("a", 43), http.StatusUnauthorized},
		{"truncated token", e.url("/api/v1/namespaces"), "Bearer " + valid[:20], http.StatusUnauthorized},
		{"unknown token", e.url("/api/v1/namespaces"), "Bearer " + unknown, http.StatusUnauthorized},
		{"token of another cluster", e.url("/api/v1/namespaces"), "Bearer " + otherCluster, http.StatusUnauthorized},
		{"invalid cluster id", e.srv.URL + kubeproxy.PathPrefix + "nope/api", "Bearer " + valid, http.StatusNotFound},
		{"uppercase cluster id", e.srv.URL + kubeproxy.PathPrefix + strings.ToUpper(e.tun.ClusterID.String()) + "/api", "Bearer " + valid, http.StatusNotFound},
		{"dot segment", e.url("/api/v1/%2e%2e/x"), "Bearer " + valid, http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := do(t, http.MethodGet, tc.url, tc.header, nil)
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, tc.want, body)
			}
			if tc.want == http.StatusUnauthorized {
				var st struct{ Kind, Reason string }
				if json.Unmarshal([]byte(body), &st) != nil || st.Kind != "Status" || resp.Header.Get("WWW-Authenticate") == "" {
					t.Errorf("not a Kubernetes Status: %s", body)
				}
			}
		})
	}

	// The upstream request carried the impersonation but never the token.
	r := e.api.last()
	if r == nil {
		t.Fatal("no upstream request")
	}
	if r.Header.Get("Authorization") != "" {
		t.Error("token forwarded to the cluster")
	}
	if r.Header.Get("Impersonate-User") != "zenitdeck:user:alice" || strings.Join(r.Header.Values("Impersonate-Group"), ",") != "zenitdeck:role:operator" {
		t.Errorf("impersonation %v", r.Header)
	}
	if e.store.touched == 0 {
		t.Error("token use not recorded")
	}
	if len(e.audit.all()) != 0 {
		t.Errorf("reads audited: %+v", e.audit.all())
	}
}

func TestAuthRateLimit(t *testing.T) {
	e := newEnv(t, func(c *k8sconfig.Config) { c.ProxyAuthRateLimit.Burst = 5 })
	cfg := k8sconfig.Default()
	cfg.ProxyAuthRateLimit.Burst = 5
	cfg.ProxyAuthRateLimit.Every = k8sconfig.D(time.Hour)
	h := kubeproxy.New(e.store, e.tun.Gateway, e.audit, nil, cfg)
	send := func(ip, token string) int {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, kubeproxy.PathPrefix+e.tun.ClusterID.String()+"/api", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req = req.WithContext(web.WithClientIP(req.Context(), ip))
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	bad, _ := kubeproxy.NewToken()
	var got []int
	for i := 0; i < 7; i++ {
		got = append(got, send("192.0.2.10", bad))
	}
	if got[0] != http.StatusUnauthorized || got[4] != http.StatusUnauthorized || got[5] != http.StatusTooManyRequests {
		t.Fatalf("statuses %v", got)
	}
	if calls := e.store.calls(); calls != 5 {
		t.Fatalf("store.Authenticate called %d times, want 5 (rate limit must precede DB lookup)", calls)
	}
	// An exhausted IP is rejected before Authenticate even for a valid token.
	ok := e.store.add(e.auth)
	if status := send("192.0.2.10", ok); status != http.StatusTooManyRequests {
		t.Fatalf("valid token from exhausted IP: %d, want 429", status)
	}
	if calls := e.store.calls(); calls != 5 {
		t.Fatalf("store.Authenticate called %d times after exhaustion, want 5", calls)
	}
	// Another IP on the same handler is unaffected.
	if status := send("192.0.2.99", ok); status != http.StatusOK {
		t.Fatalf("valid token from other IP: %d, want 200", status)
	}
}

func TestAuthConcurrentFloodAndRemoteAddrPort(t *testing.T) {
	e := newEnv(t, func(c *k8sconfig.Config) { c.ProxyAuthRateLimit.Burst = 2 })
	cfg := k8sconfig.Default()
	cfg.ProxyAuthRateLimit.Burst = 2
	cfg.ProxyAuthRateLimit.Every = k8sconfig.D(time.Hour)
	st := &fakeStore{tokens: map[string]kubeproxy.Auth{}, gate: make(chan struct{}), entered: make(chan struct{}, 10)}
	h := kubeproxy.New(st, e.tun.Gateway, e.audit, nil, cfg)
	bad, _ := kubeproxy.NewToken()

	var wg sync.WaitGroup
	// Two requests fill the in-flight DB lookup cap.
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(port int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, kubeproxy.PathPrefix+e.tun.ClusterID.String()+"/api", nil)
			req.Header.Set("Authorization", "Bearer "+bad)
			req.RemoteAddr = fmt.Sprintf("198.51.100.7:%d", port)
			h.ServeHTTP(httptest.NewRecorder(), req)
		}(40000 + i)
	}
	<-st.entered
	<-st.entered
	// A third concurrent request from a different source port on the same IP
	// must be rejected before calling Authenticate.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, kubeproxy.PathPrefix+e.tun.ClusterID.String()+"/api", nil)
	req.Header.Set("Authorization", "Bearer "+bad)
	req.RemoteAddr = "198.51.100.7:50000"
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrent flood request: %d, want 429", rr.Code)
	}
	close(st.gate)
	wg.Wait()
	if calls := st.calls(); calls != 2 {
		t.Fatalf("store.Authenticate called %d times, want 2", calls)
	}
}

func TestDatabaseErrorIsNotUnauthorized(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.store.add(e.auth)
	e.store.fail = errors.New("db down")
	if resp, _ := do(t, http.MethodGet, e.url("/api"), "Bearer "+tok, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestAuditAndModes(t *testing.T) {
	tests := []struct {
		name       string
		mode       string
		role       string
		method     string
		path       string
		wantStatus int
		wantAudit  string // "" = no audit entry
	}{
		{"read not audited", "full", "operator", http.MethodGet, "/api/v1/pods", http.StatusOK, ""},
		{"create audited", "full", "operator", http.MethodPost, "/api/v1/namespaces", http.StatusCreated, audit.ResultOK},
		{"denied by kubernetes", "full", "readonly", http.MethodDelete, "/api/v1/namespaces/forbidden", http.StatusForbidden, audit.ResultDenied},
		{"readonly cluster refuses writes", "readonly", "admin", http.MethodPost, "/api/v1/namespaces", http.StatusForbidden, audit.ResultDenied},
		{"readonly cluster allows reads", "readonly", "admin", http.MethodGet, "/api/v1/pods", http.StatusOK, ""},
		{"self review is a read", "readonly", "admin", http.MethodPost, "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", http.StatusCreated, ""},
		{"unmappable username", "full", "admin", http.MethodPost, "/api/v1/namespaces", http.StatusForbidden, audit.ResultDenied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, nil)
			a := e.auth
			a.AgentMode, a.Role = tc.mode, tc.role
			if tc.name == "unmappable username" {
				a.Username = "bad:name"
			}
			tok := e.store.add(a)
			resp, body := do(t, tc.method, e.url(tc.path), "Bearer "+tok, strings.NewReader(`{}`))
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, tc.wantStatus, body)
			}
			entries := e.audit.all()
			if tc.wantAudit == "" {
				if len(entries) != 0 {
					t.Fatalf("unexpected audit %+v", entries)
				}
				return
			}
			if len(entries) != 1 {
				t.Fatalf("audit entries %+v", entries)
			}
			en := entries[0]
			if en.Result != tc.wantAudit || en.Action != kubeproxy.AuditAction || en.Actor != a.Username || en.IP != "192.0.2.10" ||
				en.TargetID != e.tun.ClusterID.String() || en.Details["method"] != tc.method || en.Details["path"] != tc.path ||
				en.Details["status"] != tc.wantStatus || !en.ActorUserID.Valid {
				t.Errorf("audit entry %+v", en)
			}
		})
	}
}

func TestRequestBodyLimit(t *testing.T) {
	e := newEnv(t, func(c *k8sconfig.Config) { c.ProxyMaxRequestBytes = 1024 })
	tok := e.store.add(e.auth)
	resp, body := do(t, http.MethodPost, e.url("/api/v1/namespaces"), "Bearer "+tok, strings.NewReader(strings.Repeat("x", 4096)))
	if resp.StatusCode < 400 {
		t.Fatalf("oversized body accepted: %d %s", resp.StatusCode, body)
	}
	if en := e.audit.all(); len(en) != 1 || en[0].Result == audit.ResultOK {
		t.Errorf("audit %+v", en)
	}
}

func TestUpgradeBypassBlocked(t *testing.T) {
	e := newEnv(t, func(c *k8sconfig.Config) { c.ProxyMaxRequestBytes = 1024 })
	tok := e.store.add(e.auth)

	// Connection: upgrade on a non-upgrade path must NOT bypass ProxyMaxRequestBytes.
	req, _ := http.NewRequest(http.MethodPost, e.url("/api/v1/namespaces"), strings.NewReader(strings.Repeat("x", 4096)))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Connection", "upgrade")
	req.Header.Set("Upgrade", "websocket")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("oversized body with Connection: upgrade accepted: %d %s", resp.StatusCode, body)
	}

	// Small POST with Connection: keep-alive, upgrade on a normal path has upgrade headers stripped.
	req2, _ := http.NewRequest(http.MethodPost, e.url("/api/v1/namespaces"), strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer "+tok)
	req2.Header.Set("Connection", "keep-alive, upgrade")
	req2.Header.Set("Upgrade", "websocket")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("small POST with disallowed upgrade headers: %d, want 201", resp2.StatusCode)
	}
	r := e.api.last()
	if r == nil {
		t.Fatal("small POST did not reach upstream")
	}
	if r.Header.Get("Upgrade") != "" || strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		t.Fatalf("disallowed upgrade headers forwarded: Connection=%q Upgrade=%q", r.Header.Get("Connection"), r.Header.Get("Upgrade"))
	}

	// Self-subject review with Connection: upgrade must NOT be treated as a read.
	ro := e.auth
	ro.AgentMode = "readonly"
	roTok := e.store.add(ro)
	req3, _ := http.NewRequest(http.MethodPost, e.url("/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"), strings.NewReader(`{}`))
	req3.Header.Set("Authorization", "Bearer "+roTok)
	req3.Header.Set("Connection", "upgrade")
	req3.Header.Set("Upgrade", "websocket")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("SSAR with upgrade on readonly cluster: %d, want 403", resp3.StatusCode)
	}
}

// TestWatchEndsOnRevoke streams a watch and revokes the token meanwhile.
func TestWatchEndsOnRevoke(t *testing.T) {
	e := newEnv(t, func(c *k8sconfig.Config) { c.ProxyRecheckInterval = k8sconfig.D(50 * time.Millisecond) })
	tok := e.store.add(e.auth)
	req, _ := http.NewRequest(http.MethodGet, e.url("/api/v1/pods?watch=true"), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	for i := 0; i < 3; i++ {
		line, err := br.ReadString('\n')
		if err != nil || !strings.Contains(line, fmt.Sprintf(`"n":%d`, i)) {
			t.Fatalf("event %d: %q %v", i, line, err)
		}
	}
	e.store.revoke(tok)
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, br)
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watch continued after the token was revoked")
	}
}

func TestStreamLimitPerUser(t *testing.T) {
	e := newEnv(t, func(c *k8sconfig.Config) { c.ProxyMaxStreamsPerUser = 1 })
	tok := e.store.add(e.auth)
	req, _ := http.NewRequest(http.MethodGet, e.url("/api/v1/pods?watch=true"), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := do(t, http.MethodGet, e.url("/api/v1/pods"), "Bearer "+tok, nil); r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second stream: %d", r.StatusCode)
	}
	resp.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, _ := do(t, http.MethodGet, e.url("/api/v1/pods"), "Bearer "+tok, nil)
		if r.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot not released: %d", r.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestExecWebsocket(t *testing.T) {
	e := newEnv(t, nil)
	a := e.auth
	a.Role = "admin"
	tok := e.store.add(a)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(e.url("/api/v1/namespaces/default/pods/p/exec?command=sh&stdin=true"), "http")
	c, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPHeader:   http.Header{"Authorization": {"Bearer " + tok}},
		Subprotocols: []string{"v5.channel.k8s.io"},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	for _, msg := range []string{"ls", strings.Repeat("y", 70_000)} {
		if err := c.Write(ctx, websocket.MessageBinary, []byte(msg)); err != nil {
			t.Fatal(err)
		}
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "echo:"+msg {
			t.Fatalf("echo mismatch (%d bytes)", len(data))
		}
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	en := e.audit.all()
	if len(en) != 1 || en[0].Result != audit.ResultOK || en[0].Details["status"] != http.StatusSwitchingProtocols || en[0].Details["upgrade"] != true {
		t.Fatalf("exec audit %+v", en)
	}
	if r := e.api.last(); r.Header.Get("Impersonate-User") != "zenitdeck:user:alice" || r.Header.Get("Authorization") != "" {
		t.Errorf("upstream headers %v", r.Header)
	}
}

func TestAgentDisconnected(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.store.add(e.auth)
	e.tun.Disconnect()
	deadline := time.Now().Add(5 * time.Second)
	for e.tun.Gateway.IsConnected(e.tun.ClusterID) {
		if time.Now().After(deadline) {
			t.Fatal("still connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	resp, body := do(t, http.MethodPost, e.url("/api/v1/namespaces"), "Bearer "+tok, strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d %s", resp.StatusCode, body)
	}
	if en := e.audit.all(); len(en) != 1 || en[0].Result != audit.ResultError {
		t.Fatalf("audit %+v", en)
	}
}

type failingDialer struct {
	err   error
	calls atomic.Int32
}

func (d *failingDialer) Dial(context.Context, uuid.UUID, tunnel.Identity) (*tunnel.Conn, error) {
	d.calls.Add(1)
	return nil, d.err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestHeaderStrippingAndConnectionHopByHop(t *testing.T) {
	e := newEnv(t, nil)
	a := e.auth
	a.Role = "admin"
	tok := e.store.add(a)

	// End-to-end request with spoofed Impersonate-*, X-Remote-*, forwarding,
	// Cookie, Proxy-Authorization, and Connection-nominated hop-by-hop headers.
	req, _ := http.NewRequest(http.MethodGet, e.url("/api/v1/namespaces"), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Proxy-Authorization", "Basic secret")
	req.Header.Set("Cookie", "zds=secret")
	req.Header.Set("Impersonate-User", "system:admin")
	req.Header.Add("Impersonate-Group", "system:masters")
	req.Header.Set("Impersonate-Uid", "0")
	req.Header.Set("Impersonate-Extra-Scopes", "all")
	req.Header.Set("Impersonate-Extra-Custom", "evil")
	req.Header.Set("X-Remote-User", "root")
	req.Header.Set("X-Remote-Group", "wheel")
	req.Header.Set("X-Remote-Extra-Key", "val")
	req.Header.Set("X-Forwarded-For", "198.51.100.1")
	req.Header.Set("X-Forwarded-Prefix", "/admin")
	req.Header.Set("Forwarded", "for=198.51.100.1")
	req.Header.Add("Connection", "X-Hop-A, x-hop-b")
	req.Header.Set("X-Hop-A", "secret-a")
	req.Header.Set("X-Hop-B", "secret-b")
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
	r := e.api.last()
	if r == nil {
		t.Fatal("no upstream request")
	}
	if r.Header.Get("Impersonate-User") != "zenitdeck:user:alice" ||
		strings.Join(r.Header.Values("Impersonate-Group"), ",") != "zenitdeck:role:admin" {
		t.Fatalf("unexpected impersonation: %v", r.Header)
	}
	for _, h := range []string{
		"Authorization", "Proxy-Authorization", "Cookie",
		"Impersonate-Uid", "Impersonate-Extra-Scopes", "Impersonate-Extra-Custom",
		"X-Remote-User", "X-Remote-Group", "X-Remote-Extra-Key",
		"X-Forwarded-For", "X-Forwarded-Prefix", "Forwarded",
		"X-Hop-A", "X-Hop-B",
	} {
		if vals := r.Header.Values(h); len(vals) != 0 {
			t.Errorf("header %s leaked upstream: %v", h, vals)
		}
	}
	// tunnel.Transport sets out.Close = true for non-upgrade requests, which
	// emits Connection: close; client-nominated tokens must never appear.
	if conn := strings.ToLower(strings.Join(r.Header.Values("Connection"), ",")); conn != "" && conn != "close" {
		t.Errorf("unexpected Connection header upstream: %q", conn)
	}
	if got := r.Header.Get("X-Keep"); got != "ok" {
		t.Errorf("X-Keep = %q, want ok", got)
	}
	if got := r.Header.Get("Te"); got != "trailers" {
		t.Errorf("Te = %q, want trailers", got)
	}

	// Te nominated in Connection must be stripped.
	reqTe, _ := http.NewRequest(http.MethodGet, e.url("/api/v1/namespaces"), nil)
	reqTe.Header.Set("Authorization", "Bearer "+tok)
	reqTe.Header.Set("Connection", "te")
	reqTe.Header.Set("Te", "trailers")
	respTe, err := http.DefaultClient.Do(reqTe)
	if err != nil {
		t.Fatal(err)
	}
	respTe.Body.Close()
	if r := e.api.last(); r.Header.Get("Te") != "" {
		t.Errorf("Connection-nominated Te header leaked: %q", r.Header.Get("Te"))
	}

	// Direct ServeHTTP invocation with non-canonical map keys (out.Header.Del
	// would miss these; map delete must remove them).
	h := kubeproxy.New(e.store, e.tun.Gateway, e.audit, nil, k8sconfig.Default())
	rawReq := httptest.NewRequest(http.MethodGet, kubeproxy.PathPrefix+e.tun.ClusterID.String()+"/api/v1/namespaces", nil)
	rawReq.Header.Set("Authorization", "Bearer "+tok)
	rawReq.Header["impersonate-user"] = []string{"system:admin"}
	rawReq.Header["impersonate-group"] = []string{"system:masters"}
	rawReq.Header["impersonate-uid"] = []string{"0"}
	rawReq.Header["impersonate-extra-foo"] = []string{"bar"}
	rawReq.Header["x-remote-user"] = []string{"root"}
	rawReq.Header["x-forwarded-host"] = []string{"evil.example"}
	rawReq.Header["proxy-authorization"] = []string{"Basic evil"}
	rawReq.Header["cookie"] = []string{"zds=evil"}
	rawReq.Header["connection"] = []string{"x-noncanon-hop"}
	rawReq.Header["x-noncanon-hop"] = []string{"secret"}
	rawReq = rawReq.WithContext(web.WithClientIP(rawReq.Context(), "192.0.2.10"))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, rawReq)
	if rr.Code != http.StatusOK {
		t.Fatalf("non-canonical request status %d: %s", rr.Code, rr.Body.String())
	}
	r = e.api.last()
	if r.Header.Get("Impersonate-User") != "zenitdeck:user:alice" ||
		strings.Join(r.Header.Values("Impersonate-Group"), ",") != "zenitdeck:role:admin" {
		t.Fatalf("non-canonical impersonation leaked: %v", r.Header)
	}
	for _, k := range []string{"Impersonate-Uid", "Impersonate-Extra-Foo", "X-Remote-User", "X-Forwarded-Host", "Proxy-Authorization", "Cookie", "X-Noncanon-Hop"} {
		if len(r.Header.Values(k)) != 0 {
			t.Errorf("non-canonical header %s leaked upstream: %v", k, r.Header.Values(k))
		}
	}

	// Non-canonical Upgrade header without Connection: upgrade must not be
	// treated as a read on a readonly cluster.
	ro := e.auth
	ro.AgentMode = "readonly"
	roTok := e.store.add(ro)
	roReq := httptest.NewRequest(http.MethodPost, kubeproxy.PathPrefix+e.tun.ClusterID.String()+"/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", strings.NewReader(`{}`))
	roReq.Header.Set("Authorization", "Bearer "+roTok)
	roReq.Header["upgrade"] = []string{"websocket"}
	roReq = roReq.WithContext(web.WithClientIP(roReq.Context(), "192.0.2.10"))
	roRR := httptest.NewRecorder()
	h.ServeHTTP(roRR, roReq)
	if roRR.Code != http.StatusForbidden {
		t.Fatalf("non-canonical Upgrade SSAR on readonly cluster: %d, want 403", roRR.Code)
	}

	// Allowed WebSocket /exec upgrade keeps Upgrade while stripping
	// Connection-nominated hop-by-hop and Impersonate-* headers. Use a raw
	// HTTP/1.1 dial because WebSocket client libraries overwrite Connection.
	u, err := url.Parse(e.url("/api/v1/namespaces/default/pods/p/exec?command=sh"))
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
		"Authorization: Bearer " + tok + "\r\n" +
		"Connection: Upgrade, X-Hop-Exec, Impersonate-Extra-Role\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: v5.channel.k8s.io\r\n" +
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
	r = e.api.last()
	if r.Header.Get("Impersonate-User") != "zenitdeck:user:alice" ||
		strings.Join(r.Header.Values("Impersonate-Group"), ",") != "zenitdeck:role:admin" ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.EqualFold(r.Header.Get("Connection"), "upgrade") ||
		len(r.Header.Values("Impersonate-Extra-Role")) != 0 ||
		len(r.Header.Values("X-Hop-Exec")) != 0 {
		t.Fatalf("unexpected exec headers: %v", r.Header)
	}
}

func TestErrorScrubbing(t *testing.T) {
	clusterID := uuid.New()
	st := &fakeStore{tokens: map[string]kubeproxy.Auth{}}
	baseAuth := kubeproxy.Auth{
		TokenID: uuid.New(), UserID: uuid.New(), ClusterID: clusterID, ExpiresAt: time.Now().Add(time.Hour),
		Username: "alice", Role: "operator", ClusterName: "prod", AgentMode: "full",
	}
	tok := st.add(baseAuth)

	t.Run("upstream error scrubbed from response and audit", func(t *testing.T) {
		var logBuf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logBuf, nil))
		al := &fakeAudit{}
		dialer := &failingDialer{err: &url.Error{
			Op:  "Get",
			URL: "http://10.96.0.1:443/api/v1/namespaces?token=hunter2",
			Err: errors.New("dial tcp 10.96.0.1:443: /etc/secret/key: token=supersecret"),
		}}
		h := kubeproxy.New(st, dialer, al, log, k8sconfig.Default())
		req := httptest.NewRequest(http.MethodPost, kubeproxy.PathPrefix+clusterID.String()+"/api/v1/namespaces", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req = req.WithContext(web.WithClientIP(req.Context(), "192.0.2.10"))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want 502", rr.Code)
		}
		if rr.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("missing X-Content-Type-Options: nosniff")
		}
		body := rr.Body.String()
		if !strings.Contains(body, "cluster unreachable") {
			t.Fatalf("unexpected body: %s", body)
		}
		for _, leak := range []string{"10.96.0.1", "/etc/secret/key", "supersecret", "hunter2"} {
			if strings.Contains(body, leak) {
				t.Errorf("response leaked %q: %s", leak, body)
			}
		}
		entries := al.all()
		if len(entries) != 1 || entries[0].Result != audit.ResultError || entries[0].Error != "cluster unreachable" {
			t.Fatalf("unexpected audit: %+v", entries)
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "10.96.0.1") || !strings.Contains(logged, "supersecret") {
			t.Errorf("expected error cause in server log, got %q", logged)
		}
		if strings.Contains(logged, "hunter2") {
			t.Errorf("query secret leaked to server log: %q", logged)
		}
	})

	t.Run("context canceled and deadline exceeded", func(t *testing.T) {
		for _, tc := range []struct {
			err     error
			want    int
			wantMsg string
		}{
			{context.Canceled, http.StatusBadGateway, "request canceled"},
			{context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout waiting for the cluster"},
		} {
			h := kubeproxy.New(st, &failingDialer{err: tc.err}, &fakeAudit{}, slog.New(slog.NewTextHandler(io.Discard, nil)), k8sconfig.Default())
			req := httptest.NewRequest(http.MethodGet, kubeproxy.PathPrefix+clusterID.String()+"/api/v1/pods", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.want || !strings.Contains(rr.Body.String(), tc.wantMsg) {
				t.Fatalf("err=%v: got %d %s, want %d %q", tc.err, rr.Code, rr.Body.String(), tc.want, tc.wantMsg)
			}
		}
	})

	t.Run("unmappable identity error scrubbed", func(t *testing.T) {
		var logBuf bytes.Buffer
		badAuth := baseAuth
		badAuth.Role = "weird_internal_role"
		badTok := st.add(badAuth)
		al := &fakeAudit{}
		h := kubeproxy.New(st, &failingDialer{}, al, slog.New(slog.NewTextHandler(&logBuf, nil)), k8sconfig.Default())
		req := httptest.NewRequest(http.MethodPost, kubeproxy.PathPrefix+clusterID.String()+"/api/v1/namespaces", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+badTok)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status %d, want 403", rr.Code)
		}
		if strings.Contains(rr.Body.String(), "weird_internal_role") || strings.Contains(rr.Body.String(), "unknown role") {
			t.Fatalf("identity error leaked: %s", rr.Body.String())
		}
		if !strings.Contains(logBuf.String(), "weird_internal_role") {
			t.Errorf("expected full identity error in server log, got %q", logBuf.String())
		}
	})

	t.Run("mismatched 101 upgrade response rejected and audited as error", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("not hijackable")
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
			_ = rw.Flush()
		}))
		t.Cleanup(up.Close)
		dial, host := tunneltest.HTTPUpstream(up.URL)
		tun := tunneltest.Start(t, tunneltest.Options{Upstream: dial, UpstreamHost: host})
		localSt := &fakeStore{tokens: map[string]kubeproxy.Auth{}}
		localAuth := baseAuth
		localAuth.ClusterID = tun.ClusterID
		localTok := localSt.add(localAuth)
		al := &fakeAudit{}
		h := kubeproxy.New(localSt, tun.Gateway, al, slog.New(slog.NewTextHandler(io.Discard, nil)), k8sconfig.Default())
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)

		req, _ := http.NewRequest(http.MethodGet, srv.URL+kubeproxy.PathPrefix+tun.ClusterID.String()+"/api/v1/namespaces/default/pods/p/exec", nil)
		req.Header.Set("Authorization", "Bearer "+localTok)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status %d, want 502", resp.StatusCode)
		}
		entries := al.all()
		if len(entries) != 1 || entries[0].Result != audit.ResultError {
			t.Fatalf("mismatched 101 audit = %+v, want single ResultError", entries)
		}
	})
}

func TestBodyLimitsEarlyAndChunked(t *testing.T) {
	t.Run("oversized Content-Length rejected before dial", func(t *testing.T) {
		clusterID := uuid.New()
		st := &fakeStore{tokens: map[string]kubeproxy.Auth{}}
		tok := st.add(kubeproxy.Auth{
			TokenID: uuid.New(), UserID: uuid.New(), ClusterID: clusterID, ExpiresAt: time.Now().Add(time.Hour),
			Username: "alice", Role: "operator", ClusterName: "prod", AgentMode: "full",
		})
		cfg := k8sconfig.Default()
		cfg.ProxyMaxRequestBytes = 1024
		dialer := &failingDialer{err: errors.New("should not be called")}
		al := &fakeAudit{}
		h := kubeproxy.New(st, dialer, al, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
		req := httptest.NewRequest(http.MethodPost, kubeproxy.PathPrefix+clusterID.String()+"/api/v1/namespaces", strings.NewReader(strings.Repeat("x", 2048)))
		req.Header.Set("Authorization", "Bearer "+tok)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d, want 413", rr.Code)
		}
		if dialer.calls.Load() != 0 {
			t.Fatalf("dialer called %d times, want 0", dialer.calls.Load())
		}
		if entries := al.all(); len(entries) != 1 || entries[0].Result != audit.ResultDenied {
			t.Fatalf("audit %+v", entries)
		}
	})

	t.Run("oversized chunked body rejected", func(t *testing.T) {
		e := newEnv(t, func(c *k8sconfig.Config) { c.ProxyMaxRequestBytes = 1024 })
		tok := e.store.add(e.auth)
		body := io.LimitReader(zeroReader{}, 1<<20) // unknown length -> chunked
		req, _ := http.NewRequest(http.MethodPost, e.url("/api/v1/namespaces"), body)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d, want 413", resp.StatusCode)
		}
	})
}

func TestCanceledWatchStream(t *testing.T) {
	watchEnded := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/pods", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") != "true" {
			_, _ = io.WriteString(w, `{"kind":"PodList"}`)
			return
		}
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "{\"type\":\"ADDED\",\"n\":0}\n")
		fl.Flush()
		<-r.Context().Done()
		select {
		case watchEnded <- struct{}{}:
		default:
		}
	})
	up := httptest.NewServer(mux)
	t.Cleanup(up.Close)
	dial, host := tunneltest.HTTPUpstream(up.URL)
	tun := tunneltest.Start(t, tunneltest.Options{Upstream: dial, UpstreamHost: host})
	cfg := k8sconfig.Default()
	cfg.ProxyMaxStreamsPerUser = 1
	cfg.ProxyAuthRateLimit.Burst = 100
	cfg.ProxyAuthRateLimit.Every = k8sconfig.D(time.Hour)
	st := &fakeStore{tokens: map[string]kubeproxy.Auth{}}
	auth := kubeproxy.Auth{
		TokenID: uuid.New(), UserID: uuid.New(), ClusterID: tun.ClusterID, ExpiresAt: time.Now().Add(time.Hour),
		Username: "alice", Role: "operator", ClusterName: "prod", AgentMode: "full",
	}
	tok := st.add(auth)
	h := kubeproxy.New(st, tun.Gateway, &fakeAudit{}, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+kubeproxy.PathPrefix+tun.ClusterID.String()+"/api/v1/pods?watch=true", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, `"n":0`) {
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
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, _ := do(t, http.MethodGet, srv.URL+kubeproxy.PathPrefix+tun.ClusterID.String()+"/api/v1/pods", "Bearer "+tok, nil)
		if r.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stream slot not released after cancellation: %d", r.StatusCode)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMultiValueAndNonCanonicalUpgradeRejected(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" || strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(up.Close)
	dial, host := tunneltest.HTTPUpstream(up.URL)
	tun := tunneltest.Start(t, tunneltest.Options{Upstream: dial, UpstreamHost: host})
	st := &fakeStore{tokens: map[string]kubeproxy.Auth{}}
	auth := kubeproxy.Auth{
		TokenID: uuid.New(), UserID: uuid.New(), ClusterID: tun.ClusterID, ExpiresAt: time.Now().Add(time.Hour),
		Username: "alice", Role: "admin", ClusterName: "prod", AgentMode: "full",
	}
	tok := st.add(auth)
	h := kubeproxy.New(st, tun.Gateway, &fakeAudit{}, slog.New(slog.NewTextHandler(io.Discard, nil)), k8sconfig.Default())

	for _, tc := range []struct {
		name string
		hdr  http.Header
	}{
		{
			name: "multi-value Upgrade headers",
			hdr: http.Header{
				"Authorization": {"Bearer " + tok},
				"Connection":    {"Upgrade"},
				"Upgrade":       {"websocket", "h2c"},
			},
		},
		{
			name: "canonical and non-canonical Upgrade headers",
			hdr: http.Header{
				"Authorization": {"Bearer " + tok},
				"Connection":    {"Upgrade"},
				"Upgrade":       {"websocket"},
				"upgrade":       {"h2c"},
			},
		},
		{
			name: "non-canonical upgrade header only",
			hdr: http.Header{
				"Authorization": {"Bearer " + tok},
				"Connection":    {"Upgrade"},
				"upgrade":       {"websocket"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, kubeproxy.PathPrefix+tun.ClusterID.String()+"/api/v1/namespaces/default/pods/p/exec", nil)
			req.Header = tc.hdr.Clone()
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d, want 200 (upgrade headers must be stripped)", rr.Code)
			}
		})
	}
}
