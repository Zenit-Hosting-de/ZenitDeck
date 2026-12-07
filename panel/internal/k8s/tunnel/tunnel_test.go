package tunnel_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel/tunneltest"

	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// fakeAPIServer answers like a tiny kube-apiserver and records the identity
// headers it saw.
type fakeAPIServer struct {
	mu   sync.Mutex
	seen []http.Header
}

func (f *fakeAPIServer) record(r *http.Request) {
	f.mu.Lock()
	f.seen = append(f.seen, r.Header.Clone())
	f.mu.Unlock()
}

func (f *fakeAPIServer) last() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		return nil
	}
	return f.seen[len(f.seen)-1]
}

func (f *fakeAPIServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"kind":"NamespaceList","apiVersion":"v1","metadata":{},"items":[{"metadata":{"name":"default"}},{"metadata":{"name":%q}}]}`,
			"for-"+r.Header.Get("Impersonate-User"))
	})
	mux.HandleFunc("POST /api/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"created"}}`)
	})
	mux.HandleFunc("GET /api/v1/watch", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		fl := w.(http.Flusher)
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "{\"type\":\"ADDED\",\"n\":%d}\n", i); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	mux.HandleFunc("GET /api/v1/namespaces/default/pods/p/exec", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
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

func startEnv(t *testing.T, opts tunneltest.Options) (*tunneltest.Env, *fakeAPIServer) {
	t.Helper()
	api := &fakeAPIServer{}
	srv := httptest.NewServer(api.handler())
	t.Cleanup(srv.Close)
	opts.Upstream, opts.UpstreamHost = tunneltest.HTTPUpstream(srv.URL)
	return tunneltest.Start(t, opts), api
}

// TestClientGoRoundTrip uses client-go with UserConfig and BackgroundConfig
// through the tunnel and checks the impersonation the agent applied.
func TestClientGoRoundTrip(t *testing.T) {
	env, api := startEnv(t, tunneltest.Options{})
	ctx := context.Background()

	tests := []struct {
		name       string
		cfg        func() (*kubernetesClient, error)
		wantUser   string
		wantGroups []string
		background bool
	}{
		{
			name: "user", wantUser: "zenitdeck:user:alice", wantGroups: []string{"zenitdeck:role:operator"},
			cfg: func() (*kubernetesClient, error) {
				c, err := env.Factory.UserConfig(env.ClusterID, "alice", []string{"operator"})
				if err != nil {
					return nil, err
				}
				return newClient(c)
			},
		},
		{
			name: "background", background: true,
			cfg: func() (*kubernetesClient, error) { return newClient(env.Factory.BackgroundConfig(env.ClusterID)) },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs, err := tc.cfg()
			if err != nil {
				t.Fatal(err)
			}
			list, err := cs.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 2 || list.Items[1].Name != "for-"+tc.wantUser {
				t.Fatalf("unexpected list %+v", list.Items)
			}
			h := api.last()
			if got := h.Get("Impersonate-User"); got != tc.wantUser {
				t.Errorf("Impersonate-User = %q, want %q", got, tc.wantUser)
			}
			if got := h.Values("Impersonate-Group"); strings.Join(got, ",") != strings.Join(tc.wantGroups, ",") {
				t.Errorf("groups = %v, want %v", got, tc.wantGroups)
			}
			if (h.Get(tunneltest.HeaderBackground) == "true") != tc.background {
				t.Errorf("background header = %q", h.Get(tunneltest.HeaderBackground))
			}
		})
	}

	// Writes: allowed impersonated, refused for the background identity.
	ucfg, _ := env.Factory.UserConfig(env.ClusterID, "alice", []string{"admin"})
	ucs, _ := newClient(ucfg)
	ns := &corev1.Namespace{}
	ns.Name = "created"
	if _, err := ucs.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create as user: %v", err)
	}
	bcs, _ := newClient(env.Factory.BackgroundConfig(env.ClusterID))
	if _, err := bcs.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err == nil || !errors.Is(err, tunnel.ErrBackgroundWrite) && !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("background create: %v", err)
	}

	// Every header was single-use and bound to cluster and agent.
	nonces := map[string]bool{}
	for _, h := range env.Headers() {
		if h.GetClusterId() != env.ClusterID.String() || h.GetAgentId() != env.AgentID.String() {
			t.Errorf("header bound to %s/%s", h.GetClusterId(), h.GetAgentId())
		}
		if nonces[string(h.GetNonce())] {
			t.Error("nonce reused")
		}
		nonces[string(h.GetNonce())] = true
	}
}

// TestWatchStreamAndClose reads a streaming response and closes it early.
func TestWatchStreamAndClose(t *testing.T) {
	env, _ := startEnv(t, tunneltest.Options{})
	tr := &tunnel.Transport{Dialer: env.Gateway, ClusterID: env.ClusterID, Identity: tunnel.BackgroundIdentity()}
	req, _ := http.NewRequest(http.MethodGet, "http://x/api/v1/watch", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(resp.Body)
	for i := 0; i < 3; i++ {
		var ev struct{ N int }
		if err := dec.Decode(&ev); err != nil {
			t.Fatal(err)
		}
		if ev.N != i {
			t.Fatalf("event %d: %d", i, ev.N)
		}
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	waitOpenTunnels(t, env, 0)
}

// TestWebsocketUpgrade runs a WebSocket exec-like session through the tunnel.
func TestWebsocketUpgrade(t *testing.T) {
	env, api := startEnv(t, tunneltest.Options{})
	cfg, err := env.Factory.UserConfig(env.ClusterID, "bob", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// coder/websocket takes the body over, so record its type on the way.
	var bodyType any
	rec := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := cfg.Transport.RoundTrip(r)
		if resp != nil {
			bodyType = resp.Body
		}
		return resp, err
	})
	c, _, err := websocket.Dial(ctx, "ws://"+tunnel.Host(env.ClusterID)+"/api/v1/namespaces/default/pods/p/exec?command=sh",
		&websocket.DialOptions{HTTPClient: &http.Client{Transport: rec}, Subprotocols: []string{"v5.channel.k8s.io"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, ok := bodyType.(net.Conn); !ok {
		t.Errorf("upgrade body %T is not a net.Conn", bodyType)
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	for _, msg := range []string{"hello", strings.Repeat("x", 100_000)} {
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
	if got := api.last().Get("Impersonate-User"); got != "zenitdeck:user:bob" {
		t.Errorf("Impersonate-User = %q", got)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDialErrors(t *testing.T) {
	env, _ := startEnv(t, tunneltest.Options{
		Reject: func(h *clusteragentv1.TunnelHeader) string {
			if h.GetImpersonateUser() == "zenitdeck:user:mallory" {
				return "not allowed"
			}
			return ""
		},
		Gateway: tunnel.Options{MaxTunnelsPerCluster: 2},
	})
	ctx := context.Background()
	alice, _ := tunnel.UserIdentity("alice", []string{"readonly"})
	mallory, _ := tunnel.UserIdentity("mallory", nil)

	tests := []struct {
		name    string
		cluster uuid.UUID
		id      tunnel.Identity
		want    error
	}{
		{"unknown cluster", uuid.New(), alice, tunnel.ErrNotConnected},
		{"rejected by agent", env.ClusterID, mallory, tunnel.ErrRejected},
		{"invalid identity", env.ClusterID, tunnel.Identity{User: "system:admin"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := env.Gateway.Dial(ctx, tc.cluster, tc.id)
			if err == nil {
				c.Close()
				t.Fatal("expected error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	// Tunnel limit per cluster.
	c1, err := env.Gateway.Dial(ctx, env.ClusterID, alice)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := env.Gateway.Dial(ctx, env.ClusterID, alice)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Gateway.Dial(ctx, env.ClusterID, alice); !errors.Is(err, tunnel.ErrTooManyTunnels) {
		t.Fatalf("third tunnel: %v", err)
	}
	c1.Close()
	c2.Close()
	waitOpenTunnels(t, env, 0)
	c3, err := env.Gateway.Dial(ctx, env.ClusterID, alice)
	if err != nil {
		t.Fatalf("after close: %v", err)
	}
	c3.Close()

	// After the agent disconnects, dialing fails at once.
	env.Disconnect()
	deadline := time.Now().Add(5 * time.Second)
	for env.Gateway.IsConnected(env.ClusterID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := env.Gateway.Dial(ctx, env.ClusterID, alice); !errors.Is(err, tunnel.ErrNotConnected) {
		t.Fatalf("after disconnect: %v", err)
	}
	env.Reconnect(t)
	c4, err := env.Gateway.Dial(ctx, env.ClusterID, alice)
	if err != nil {
		t.Fatalf("after reconnect: %v", err)
	}
	c4.Close()
}

func waitOpenTunnels(t *testing.T, env *tunneltest.Env, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := int(testutil.ToFloat64(env.Gateway.Collectors()[3]))
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("open tunnels = %d, want %d", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIsReadRequest(t *testing.T) {
	tests := []struct {
		method, path string
		upgrade      bool
		want         bool
	}{
		{"GET", "/api/v1/pods", false, true},
		{"HEAD", "/api", false, true},
		{"GET", "/api/v1/namespaces/a/pods/p/log", false, true},
		{"POST", "/api/v1/namespaces", false, false},
		{"DELETE", "/api/v1/namespaces/a", false, false},
		{"PATCH", "/api/v1/nodes/n", false, false},
		{"GET", "/api/v1/namespaces/a/pods/p/exec", true, false},
		{"GET", "/api/v1/namespaces/a/pods/p/exec", false, false},
		{"GET", "/api/v1/namespaces/a/pods/p/portforward", false, false},
		{"GET", "/api/v1/namespaces/a/services/s/proxy/x", false, false},
		{"GET", "/api/v1/pods", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.upgrade {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "websocket")
			}
			if got := tunnel.IsReadRequest(r); got != tc.want {
				t.Fatalf("IsReadRequest = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIdentity(t *testing.T) {
	tests := []struct {
		name    string
		user    string
		roles   []string
		wantErr bool
		groups  string
	}{
		{"single role", "alice", []string{"admin"}, false, "zenitdeck:role:admin"},
		{"dedupe and sort", "alice", []string{"readonly", "admin", "readonly"}, false, "zenitdeck:role:admin,zenitdeck:role:readonly"},
		{"unknown role", "alice", []string{"root"}, true, ""},
		{"empty user", "", nil, true, ""},
		{"control chars", "al\nice", nil, true, ""},
		{"too long", strings.Repeat("a", 65), nil, true, ""},
		{"spaces trimmed", " alice", nil, true, ""},
		{"colon refused", "ops:alice", nil, true, ""},
		{"email allowed", "alice@example.org", nil, false, ""},
		{"reserved", "zenitdeck-panel", nil, true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, err := tunnel.UserIdentity(tc.user, tc.roles)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			if id.User != "zenitdeck:user:"+tc.user || strings.Join(id.Groups, ",") != tc.groups {
				t.Fatalf("identity %+v", id)
			}
			if err := id.Validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
	invalid := []tunnel.Identity{
		{User: "admin"},
		{User: "zenitdeck:user:a", Groups: []string{"system:masters"}},
		{User: "zenitdeck:user:a", Groups: []string{"zenitdeck:role:root"}},
		{Background: true, User: "zenitdeck:user:a"},
	}
	for i, id := range invalid {
		if err := id.Validate(); err == nil {
			t.Errorf("invalid identity %d accepted", i)
		}
	}
	m, err := tunnel.RBACManagerIdentity("")
	if err != nil || m.User != tunnel.PanelUser || m.Validate() != nil {
		t.Fatalf("rbac manager identity %+v %v", m, err)
	}
}

// kubernetesClient keeps the test readable.
type kubernetesClient = kubernetes.Clientset

func newClient(cfg *rest.Config) (*kubernetes.Clientset, error) {
	return kubernetes.NewForConfig(cfg)
}
