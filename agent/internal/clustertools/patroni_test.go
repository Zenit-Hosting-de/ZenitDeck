package clustertools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type patroniFake struct {
	mu       sync.Mutex
	cluster  []byte
	posts    map[string]map[string]string
	auth     []string
	postCode int
}

func (p *patroniFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	u, pw, _ := r.BasicAuth()
	p.auth = append(p.auth, u+":"+pw)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/cluster":
		_, _ = w.Write(p.cluster)
	case r.Method == http.MethodPost && (r.URL.Path == "/switchover" || r.URL.Path == "/failover"):
		var body map[string]string
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		p.posts[r.URL.Path] = body
		code := p.postCode
		if code == 0 {
			code = http.StatusOK
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte("Successfully switched over to \"pg-node2\""))
	case r.URL.Path == "/redirect":
		http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

func newPatroniTest(t *testing.T) (*Service, *patroniFake, string) {
	t.Helper()
	fake := &patroniFake{cluster: fixture(t, "patroni_cluster.json"), posts: map[string]map[string]string{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	pw := filepath.Join(t.TempDir(), "patroni.pw")
	if err := os.WriteFile(pw, []byte("RestPW\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Patroni.AllowedURLs = []string{srv.URL}
	cfg.Patroni.Username = "patroni"
	cfg.Patroni.PasswordFile = pw
	return newTestService(t, cfg, newFake(nil)), fake, srv.URL
}

func TestPatroniStatus(t *testing.T) {
	s, fake, _ := newPatroniTest(t)
	st, err := s.PatroniStatus(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if st.Leader != "pg-node1" || len(st.Members) != 4 || st.Scope != "pg-main" {
		t.Fatalf("status %v", st)
	}
	if fake.auth[0] != "patroni:RestPW" {
		t.Fatalf("auth %v", fake.auth)
	}
	if _, err := s.PatroniStatus(context.Background(), "http://127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "allowed_urls") {
		t.Fatalf("err = %v", err)
	}
}

func TestPatroniSwitchoverFailover(t *testing.T) {
	tests := []struct {
		name     string
		run      func(s *Service) (*agentv1.ClusterToolCommandResult, error)
		postCode int
		wantErr  string
		wantPost map[string]map[string]string
	}{
		{
			name: "switchover with candidate",
			run: func(s *Service) (*agentv1.ClusterToolCommandResult, error) {
				return s.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node1", Candidate: "pg-node2"})
			},
			wantPost: map[string]map[string]string{"/switchover": {"leader": "pg-node1", "candidate": "pg-node2"}},
		},
		{
			name: "switchover without candidate",
			run: func(s *Service) (*agentv1.ClusterToolCommandResult, error) {
				return s.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node1"})
			},
			wantPost: map[string]map[string]string{"/switchover": {"leader": "pg-node1"}},
		},
		{
			name: "switchover wrong leader",
			run: func(s *Service) (*agentv1.ClusterToolCommandResult, error) {
				return s.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node2"})
			},
			wantErr: "not the current leader", wantPost: map[string]map[string]string{},
		},
		{
			name: "switchover unknown candidate",
			run: func(s *Service) (*agentv1.ClusterToolCommandResult, error) {
				return s.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node1", Candidate: "pg-x"})
			},
			wantErr: "not a cluster member", wantPost: map[string]map[string]string{},
		},
		{
			name: "switchover rejected by patroni",
			run: func(s *Service) (*agentv1.ClusterToolCommandResult, error) {
				return s.PatroniSwitchover(context.Background(), &agentv1.PatroniSwitchover{Leader: "pg-node1", Candidate: "pg-node3"})
			},
			postCode: http.StatusPreconditionFailed, wantErr: "HTTP 412",
			wantPost: map[string]map[string]string{"/switchover": {"leader": "pg-node1", "candidate": "pg-node3"}},
		},
		{
			name: "failover",
			run: func(s *Service) (*agentv1.ClusterToolCommandResult, error) {
				return s.PatroniFailover(context.Background(), &agentv1.PatroniFailover{Candidate: "pg-node2"})
			},
			wantPost: map[string]map[string]string{"/failover": {"candidate": "pg-node2"}},
		},
		{
			name: "failover to leader",
			run: func(s *Service) (*agentv1.ClusterToolCommandResult, error) {
				return s.PatroniFailover(context.Background(), &agentv1.PatroniFailover{Candidate: "pg-node1"})
			},
			wantErr: "already the leader", wantPost: map[string]map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, fake, _ := newPatroniTest(t)
			fake.postCode = tt.postCode
			res, err := tt.run(s)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil || res.Tool != "patroni" || !strings.Contains(res.Output, "Successfully") {
				t.Fatalf("res %v err %v", res, err)
			}
			got, _ := json.Marshal(fake.posts)
			want, _ := json.Marshal(tt.wantPost)
			if string(got) != string(want) {
				t.Fatalf("posts %s want %s", got, want)
			}
		})
	}
}

func TestPatroniNoRedirectAndLimit(t *testing.T) {
	s, fake, base := newPatroniTest(t)
	code, _, err := s.patroniDo(context.Background(), http.MethodGet, base, "/redirect", nil)
	if err != nil || code != http.StatusFound {
		t.Fatalf("redirect followed? code %d err %v", code, err)
	}
	fake.cluster = []byte(`{"members":[],"x":"` + strings.Repeat("a", 2<<20) + `"}`)
	if _, err := s.PatroniStatus(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v", err)
	}
}
