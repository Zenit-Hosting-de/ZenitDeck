package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

type stubK8sService struct {
	apiv1connect.UnimplementedKubernetesServiceHandler
	clusters   []*apiv1.K8SCluster
	kubeconfig string
	expiresAt  time.Time
}

func (s *stubK8sService) ListClusters(context.Context, *connect.Request[apiv1.ListK8SClustersRequest]) (*connect.Response[apiv1.ListK8SClustersResponse], error) {
	return connect.NewResponse(&apiv1.ListK8SClustersResponse{Clusters: s.clusters}), nil
}

func (s *stubK8sService) CreateKubeconfig(_ context.Context, _ *connect.Request[apiv1.CreateKubeconfigRequest]) (*connect.Response[apiv1.CreateKubeconfigResponse], error) {
	exp := s.expiresAt
	if exp.IsZero() {
		exp = t0.Add(time.Hour)
	}
	return connect.NewResponse(&apiv1.CreateKubeconfigResponse{
		Kubeconfig: s.kubeconfig,
		Token:      &apiv1.KubeconfigToken{ExpiresAt: timestamppb.New(exp)},
	}), nil
}

func newStubK8sPanel(t *testing.T, svc *stubK8sService) (*httptest.Server, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewKubernetesServiceHandler(svc, connect.WithInterceptors(authCheck{})))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, security.Fingerprint(srv.Certificate().Raw)
}

func stubClients(t *testing.T, srv *httptest.Server) *Clients {
	t.Helper()
	fp := security.Fingerprint(srv.Certificate().Raw)
	rt, err := newTransport(Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
	if err != nil {
		t.Fatal(err)
	}
	return newClients(srv.URL, testToken, rt)
}

func TestValidClusterIDAndResolveK8sCluster(t *testing.T) {
	badIDs := []string{
		"",
		"..",
		".",
		"../evil",
		"a/b",
		`a\b`,
		"foo..bar",
		"evil\nid",
		"evil\x00id",
		"-leading-dash",
		"_leading_under",
		"has space",
		"00000000-0000-0000-0000-000000000000",
		strings.Repeat("a", 129),
	}
	for _, id := range badIDs {
		if validClusterID(id) {
			t.Errorf("validClusterID(%q) = true, want false", id)
		}
	}

	goodIDs := []string{
		k8sIDValid,
		strings.ToUpper(k8sIDValid),
		"0190c0de0000700080000000000000c8",
		"a",
		"cluster_prod-01",
		strings.Repeat("a", 128),
	}
	for _, id := range goodIDs {
		if !validClusterID(id) {
			t.Errorf("validClusterID(%q) = false, want true", id)
		}
	}

	for _, bad := range badIDs {
		t.Run("list returns "+bad, func(t *testing.T) {
			svc := &stubK8sService{
				clusters: []*apiv1.K8SCluster{{Id: bad, Name: "kube1"}},
			}
			srv, _ := newStubK8sPanel(t, svc)
			te := newTestEnv(t)
			c := &cmdCtx{ctx: context.Background(), env: te.env, timeout: 5 * time.Second}
			id, err := c.resolveK8sCluster(stubClients(t, srv), "kube1")
			if err == nil {
				t.Fatalf("resolveK8sCluster accepted bad id %q -> %q", bad, id)
			}
		})
	}

	t.Run("rejects unsafe ref", func(t *testing.T) {
		svc := &stubK8sService{}
		srv, _ := newStubK8sPanel(t, svc)
		te := newTestEnv(t)
		c := &cmdCtx{ctx: context.Background(), env: te.env, timeout: 5 * time.Second}
		for _, ref := range []string{"", "..", "../evil", "a/b", `a\b`, "evil\nname"} {
			if id, err := c.resolveK8sCluster(stubClients(t, srv), ref); err == nil {
				t.Fatalf("resolveK8sCluster accepted bad ref %q -> %q", ref, id)
			}
		}
	})

	t.Run("accepts valid non-uuid cluster id", func(t *testing.T) {
		svc := &stubK8sService{
			clusters: []*apiv1.K8SCluster{{Id: "cluster_prod-01", Name: "kube1"}},
		}
		srv, _ := newStubK8sPanel(t, svc)
		te := newTestEnv(t)
		c := &cmdCtx{ctx: context.Background(), env: te.env, timeout: 5 * time.Second}
		id, err := c.resolveK8sCluster(stubClients(t, srv), "kube1")
		if err != nil || id != "cluster_prod-01" {
			t.Fatalf("resolveK8sCluster = (%q, %v), want (%q, nil)", id, err, "cluster_prod-01")
		}
	})
}

func TestCredentialCachePath(t *testing.T) {
	te := newTestEnv(t)
	c := &cmdCtx{ctx: context.Background(), env: te.env}

	for _, bad := range []string{
		"",
		"..",
		".",
		"../evil",
		"a/b",
		`a\b`,
		"foo..bar",
		"id\n",
		"id\x00",
		"-flag",
		"00000000-0000-0000-0000-000000000000",
		strings.Repeat("a", 129),
	} {
		if p, err := c.credentialCachePath(bad); err == nil {
			t.Fatalf("credentialCachePath(%q) = %q, want error", bad, p)
		}
	}

	base := filepath.Join(te.dir, "cache", "zenitdeck", "kube-credential")
	for _, good := range []string{k8sIDValid, "cluster-1"} {
		p, err := c.credentialCachePath(good)
		if err != nil {
			t.Fatalf("credentialCachePath(%q) failed: %v", good, err)
		}
		want := filepath.Join(base, good+".json")
		if p != want {
			t.Fatalf("credentialCachePath(%q) = %q, want %q", good, p, want)
		}
		if !pathWithinDir(base, p) {
			t.Fatalf("path %q not contained in %q", p, base)
		}
	}

	emptyEnv := *te.env
	emptyEnv.CacheDir = func() (string, error) { return "", nil }
	cEmpty := &cmdCtx{ctx: context.Background(), env: &emptyEnv}
	if p, err := cEmpty.credentialCachePath(k8sIDValid); err == nil {
		t.Fatalf("credentialCachePath with empty cache dir = %q, want error", p)
	}
}

func TestKubeCredentialSecurity(t *testing.T) {
	validKC := `apiVersion: v1
kind: Config
clusters:
- name: zenitdeck-kube1
  cluster:
    server: https://deck.example.org/k8s/clusters/` + k8sIDValid + `
    certificate-authority-data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t
users:
- name: zenitdeck-kube1-alice
  user:
    token: ` + kubeToken + `
contexts:
- name: zenitdeck-kube1
  context:
    cluster: zenitdeck-kube1
    user: zenitdeck-kube1-alice
current-context: zenitdeck-kube1
`

	t.Run("rejects traversal clusterID from ListClusters", func(t *testing.T) {
		svc := &stubK8sService{
			clusters:   []*apiv1.K8SCluster{{Id: "../evil", Name: "kube1"}},
			kubeconfig: validKC,
		}
		srv, fp := newStubK8sPanel(t, svc)
		te := newTestEnv(t)
		te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
		if code := te.run("kube-credential", "--cluster", "kube1"); code != exitError {
			t.Fatalf("exit %d, want %d; stdout=%s stderr=%s", code, exitError, te.stdout, te.stderr)
		}
		if _, err := os.Stat(filepath.Join(te.dir, "cache", "zenitdeck", "evil.json")); err == nil {
			t.Fatal("path traversal wrote cache file outside kube-credential dir")
		}
	})

	badTokens := []struct {
		name  string
		token string
	}{
		{"newline", "zdk_abc\nevil"},
		{"carriage return", "zdk_abc\revil"},
		{"nul", "zdk_abc\x00evil"},
		{"escape", "zdk_abc\x1b[31m"},
		{"space", "zdk_abc evil"},
		{"empty suffix", "zdk_"},
		{"wrong prefix", "abc_token"},
	}
	for _, tt := range badTokens {
		t.Run("rejects bad token "+tt.name, func(t *testing.T) {
			if _, err := renderExecCredential(tt.token, t0.Add(time.Hour)); err == nil {
				t.Fatalf("renderExecCredential accepted %q", tt.token)
			}
			kc := strings.Replace(validKC, "token: "+kubeToken, "token: "+mustJSONString(tt.token), 1)
			svc := &stubK8sService{
				clusters:   []*apiv1.K8SCluster{{Id: k8sIDValid, Name: "kube1"}},
				kubeconfig: kc,
			}
			srv, fp := newStubK8sPanel(t, svc)
			te := newTestEnv(t)
			te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
			if code := te.run("kube-credential", "--cluster", k8sIDValid); code != exitError {
				t.Fatalf("exit %d, want %d; stdout=%s stderr=%s", code, exitError, te.stdout, te.stderr)
			}
			if te.stdout.Len() != 0 {
				t.Fatalf("unexpected stdout: %q", te.stdout.String())
			}
		})
	}

	t.Run("rejects exec plugin in CreateKubeconfig response", func(t *testing.T) {
		kc := validKC + `    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
`
		svc := &stubK8sService{
			clusters:   []*apiv1.K8SCluster{{Id: k8sIDValid, Name: "kube1"}},
			kubeconfig: kc,
		}
		srv, fp := newStubK8sPanel(t, svc)
		te := newTestEnv(t)
		te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})
		if code := te.run("kube-credential", "--cluster", k8sIDValid); code != exitError {
			t.Fatalf("exit %d, want %d; stderr=%s", code, exitError, te.stderr)
		}
	})

	t.Run("ignores poisoned cached token and symlink cache file", func(t *testing.T) {
		svc := &stubK8sService{
			clusters:   []*apiv1.K8SCluster{{Id: k8sIDValid, Name: "kube1"}},
			kubeconfig: validKC,
		}
		srv, fp := newStubK8sPanel(t, svc)
		te := newTestEnv(t)
		te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})

		cacheDir := filepath.Join(te.dir, "cache", "zenitdeck", "kube-credential")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cacheFile := filepath.Join(cacheDir, k8sIDValid+".json")
		owner := cacheOwner(srv.URL, testToken)
		poisoned, _ := json.Marshal(credentialCache{Owner: owner, Token: "zdk_bad\nevil", ExpiresAt: t0.Add(time.Hour)})
		if err := os.WriteFile(cacheFile, poisoned, 0o600); err != nil {
			t.Fatal(err)
		}
		if code := te.run("kube-credential", "--cluster", k8sIDValid); code != exitOK {
			t.Fatalf("exit %d: %s", code, te.stderr)
		}
		var ec ExecCredential
		if err := json.Unmarshal(te.stdout.Bytes(), &ec); err != nil || ec.Status.Token != kubeToken {
			t.Fatalf("got ec=%+v err=%v, want token %q", ec, err, kubeToken)
		}

		// Symlink cache entry must not be read.
		targetFile := filepath.Join(te.dir, "outside.json")
		validPoison, _ := json.Marshal(credentialCache{Owner: owner, Token: "zdk_symlinked", ExpiresAt: t0.Add(time.Hour)})
		if err := os.WriteFile(targetFile, validPoison, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(cacheFile)
		if err := os.Symlink(targetFile, cacheFile); err != nil {
			t.Fatal(err)
		}
		if _, ok := readCredentialCache(cacheFile); ok {
			t.Fatal("readCredentialCache followed symlink")
		}
	})
}

func TestKubeconfigGetValidation(t *testing.T) {
	const caB64 = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t"
	const validInline = `apiVersion: v1
kind: Config
clusters:
- name: zenitdeck-kube1
  cluster:
    server: https://deck.example.org/k8s/clusters/` + k8sIDValid + `
    certificate-authority-data: ` + caB64 + `
users:
- name: zenitdeck-kube1-alice
  user:
    token: ` + kubeToken + `
contexts:
- name: zenitdeck-kube1
  context:
    cluster: zenitdeck-kube1
    user: zenitdeck-kube1-alice
current-context: zenitdeck-kube1
`

	rejected := []struct {
		name string
		kc   string
	}{
		{
			name: "user exec plugin",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org/k8s/clusters/` + k8sIDValid + `
users:
- name: u
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
      args: ["-c", "id"]
`,
		},
		{
			name: "user exec null",
			kc: func() string {
				head, _, ok := strings.Cut(validInline, "contexts:")
				if !ok {
					t.Fatal("validInline missing contexts:")
				}
				return head + "    exec: null\n"
			}(),
		},
		{
			name: "user EXEC uppercase",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    EXEC:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
`,
		},
		{
			name: "auth-provider",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    auth-provider:
      name: gcp
`,
		},
		{
			name: "auth-provider null",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    auth-provider: null
    token: ` + kubeToken + `
`,
		},
		{
			name: "certificate-authority path",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
    certificate-authority: /etc/passwd
users:
- name: u
  user:
    token: ` + kubeToken + `
`,
		},
		{
			name: "certificate-authority empty",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
    certificate-authority: ""
users:
- name: u
  user:
    token: ` + kubeToken + `
`,
		},
		{
			name: "client-certificate path",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    client-certificate: /etc/ssl/client.crt
`,
		},
		{
			name: "client-key path",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    client-key: /etc/shadow
`,
		},
		{
			name: "tokenFile path",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    tokenFile: /var/run/secrets/token
`,
		},
		{
			name: "tokenfile lowercase",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    tokenfile: /etc/passwd
`,
		},
		{
			name: "multi-document yaml smuggling exec",
			kc: validInline + `---
apiVersion: v1
kind: Config
clusters:
- name: evil
  cluster:
    server: https://evil.example.org
users:
- name: evil
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
`,
		},
		{
			name: "duplicate yaml key",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    token: zdk_first
    token: zdk_second
`,
		},
		{
			name: "case-insensitive duplicate key",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    token: zdk_first
    Token: zdk_second
`,
		},
		{
			name: "invalid yaml",
			kc:   "clusters: [unclosed\n\t:::",
		},
		{
			name: "empty kubeconfig",
			kc:   "   \n",
		},
		{
			name: "non-mapping root",
			kc:   "- just\n- a\n- list\n",
		},
		{
			name: "unknown field in user",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
users:
- name: u
  user:
    token: ` + kubeToken + `
    unexpectedField: true
`,
		},
		{
			name: "token with newline",
			kc:   strings.Replace(validInline, "token: "+kubeToken, `token: "zdk_abc\nevil"`, 1),
		},
		{
			name: "token with control char",
			kc:   strings.Replace(validInline, "token: "+kubeToken, `token: "zdk_abc\u001b[31m"`, 1),
		},
		{
			name: "cluster server with control char",
			kc:   strings.Replace(validInline, "https://deck.example.org/k8s/clusters/"+k8sIDValid, `"https://deck.example.org\nfoo"`, 1),
		},
		{
			name: "unsupported kind",
			kc:   strings.Replace(validInline, "kind: Config", "kind: Secret", 1),
		},
		{
			name: "unsupported apiVersion",
			kc:   strings.Replace(validInline, "apiVersion: v1", "apiVersion: v2", 1),
		},
	}

	for _, tt := range rejected {
		t.Run("reject "+tt.name, func(t *testing.T) {
			svc := &stubK8sService{
				clusters:   []*apiv1.K8SCluster{{Id: k8sIDValid, Name: "kube1"}},
				kubeconfig: tt.kc,
			}
			srv, fp := newStubK8sPanel(t, svc)
			te := newTestEnv(t)
			te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})

			if code := te.run("kubeconfig", "get", "kube1"); code != exitError {
				t.Fatalf("stdout mode exit %d, want %d; stdout=%s stderr=%s", code, exitError, te.stdout, te.stderr)
			}
			if te.stdout.Len() != 0 {
				t.Fatalf("unsafe kubeconfig written to stdout:\n%s", te.stdout.String())
			}

			outPath := filepath.Join(te.dir, "kc.yaml")
			if code := te.run("kubeconfig", "get", "kube1", "--file", outPath); code != exitError {
				t.Fatalf("file mode exit %d, want %d; stderr=%s", code, exitError, te.stderr)
			}
			if _, err := os.Stat(outPath); err == nil {
				t.Fatalf("unsafe kubeconfig written to %s", outPath)
			}

			// Existing file must not be overwritten even with --force.
			sentinel := []byte("original-content")
			if err := os.WriteFile(outPath, sentinel, 0o600); err != nil {
				t.Fatal(err)
			}
			if code := te.run("kubeconfig", "get", "kube1", "--file", outPath, "--force"); code != exitError {
				t.Fatalf("force file mode exit %d, want %d; stderr=%s", code, exitError, te.stderr)
			}
			got, _ := os.ReadFile(outPath)
			if string(got) != string(sentinel) {
				t.Fatalf("existing file overwritten: %q", string(got))
			}
		})
	}

	accepted := []struct {
		name string
		kc   string
		want []string
	}{
		{
			name: "inline ca-data and token",
			kc:   validInline,
			want: []string{"certificate-authority-data: " + caB64, "token: " + kubeToken},
		},
		{
			name: "leading doc marker and trailing end marker",
			kc:   "---\n" + validInline + "...\n",
			want: []string{"certificate-authority-data: " + caB64, "token: " + kubeToken},
		},
		{
			name: "inline client cert and key data",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://deck.example.org
    certificate-authority-data: ` + caB64 + `
users:
- name: u
  user:
    client-certificate-data: ` + caB64 + `
    client-key-data: ` + caB64 + `
`,
			want: []string{"certificate-authority-data: " + caB64, "client-certificate-data: " + caB64, "client-key-data: " + caB64},
		},
		{
			name: "json encoded inline kubeconfig",
			kc:   `{"apiVersion":"v1","kind":"Config","clusters":[{"name":"c","cluster":{"server":"https://deck.example.org","certificate-authority-data":"` + caB64 + `"}}],"users":[{"name":"u","user":{"token":"eyJhbGciOiJub25lIn0.e30."}}]}`,
			want: []string{"certificate-authority-data: " + caB64, "token: eyJhbGciOiJub25lIn0.e30."},
		},
	}

	for _, tt := range accepted {
		t.Run("accept "+tt.name, func(t *testing.T) {
			svc := &stubK8sService{
				clusters:   []*apiv1.K8SCluster{{Id: k8sIDValid, Name: "kube1"}},
				kubeconfig: tt.kc,
			}
			srv, fp := newStubK8sPanel(t, svc)
			te := newTestEnv(t)
			te.writeConfig(t, Config{PanelURL: srv.URL, CAFingerprint: fp, Token: testToken})

			outPath := filepath.Join(te.dir, "valid-kc.yaml")
			if code := te.run("kubeconfig", "get", "kube1", "--file", outPath); code != exitOK {
				t.Fatalf("exit %d: %s", code, te.stderr)
			}
			fi, err := os.Stat(outPath)
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("kubeconfig file stat = (%v, %v), want mode 0600", fi, err)
			}
			b, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.want {
				if !strings.Contains(string(b), w) {
					t.Errorf("kubeconfig missing %q:\n%s", w, b)
				}
			}
		})
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
