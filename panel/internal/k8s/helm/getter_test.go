package helm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"k8s.io/client-go/rest"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel/tunneltest"
)

// fakeKubeAPI answers what helm list needs (version, release Secrets) and
// records the impersonation headers it received.
type fakeKubeAPI struct {
	mu    sync.Mutex
	users map[string]bool
	paths []string
}

func (f *fakeKubeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.users[r.Header.Get("Impersonate-User")+"|"+strings.Join(r.Header.Values("Impersonate-Group"), ",")+"|"+r.Header.Get(tunneltest.HeaderBackground)] = true
	f.paths = append(f.paths, r.URL.Path)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/version":
		_, _ = w.Write([]byte(`{"major":"1","minor":"33","gitVersion":"v1.33.0"}`))
	case "/api/v1/namespaces/apps/secrets", "/api/v1/secrets":
		_, _ = w.Write([]byte(`{"kind":"SecretList","apiVersion":"v1","metadata":{},"items":[]}`))
	case "/api/v1/namespaces/locked/secrets":
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,
			"message":"secrets is forbidden: User \"zenitdeck:user:alice\" cannot list resource \"secrets\""}`))
	default:
		http.NotFound(w, r)
	}
}

func TestTunnelConfigsImpersonate(t *testing.T) {
	api := &fakeKubeAPI{users: map[string]bool{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	opts := tunneltest.Options{}
	opts.Upstream, opts.UpstreamHost = tunneltest.HTTPUpstream(srv.URL)
	env := tunneltest.Start(t, opts)
	r := &Releases{Configs: TunnelConfigs{Factory: env.Factory}, Config: DefaultConfig()}

	tests := []struct {
		name      string
		namespace string
		user      User
		wantErr   bool
		wantPath  string
	}{
		{"namespace", "apps", alice, false, "/api/v1/namespaces/apps/secrets"},
		{"all namespaces", "", alice, false, "/api/v1/secrets"},
		{"forbidden", "locked", alice, true, "/api/v1/namespaces/locked/secrets"},
		{"invalid user", "apps", User{Name: "zenitdeck-panel", Role: "admin"}, true, ""},
		{"invalid role", "apps", User{Name: "bob", Role: "root"}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rels, _, err := r.List(context.Background(), env.ClusterID, tt.namespace, tt.user, false)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err %v", err)
			}
			if err == nil && len(rels) != 0 {
				t.Fatalf("releases %v", rels)
			}
			if tt.wantPath != "" {
				api.mu.Lock()
				found := false
				for _, p := range api.paths {
					found = found || p == tt.wantPath
				}
				api.mu.Unlock()
				if !found {
					t.Fatalf("%s not requested", tt.wantPath)
				}
			}
		})
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.users) != 1 || !api.users["zenitdeck:user:alice|zenitdeck:role:operator|"] {
		t.Fatalf("requests were not (only) impersonated as alice: %v", api.users)
	}
}

type recordingFactory struct {
	user  string
	roles []string
}

func (f *recordingFactory) UserConfig(_ uuid.UUID, username string, roles []string) (*rest.Config, error) {
	f.user, f.roles = username, roles
	return &rest.Config{Host: "http://127.0.0.1:1"}, nil
}

func TestTunnelConfigsArguments(t *testing.T) {
	f := &recordingFactory{}
	cfg, err := TunnelConfigs{Factory: f}.For(context.Background(), uuid.New(), "apps", User{Name: "bob", Role: "readonly"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.user != "bob" || len(f.roles) != 1 || f.roles[0] != "readonly" {
		t.Fatalf("factory called with %q %v", f.user, f.roles)
	}
	g, ok := cfg.RESTClientGetter.(*RESTClientGetter)
	if !ok {
		t.Fatalf("getter %T", cfg.RESTClientGetter)
	}
	if ns, set, _ := g.ToRawKubeConfigLoader().Namespace(); ns != "apps" || !set {
		t.Fatalf("namespace %q %v", ns, set)
	}
	if _, err := (TunnelConfigs{Factory: f}).For(context.Background(), uuid.New(), "Bad NS", User{Name: "bob", Role: "readonly"}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid namespace accepted: %v", err)
	}
}
