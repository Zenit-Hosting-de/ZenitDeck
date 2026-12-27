package enroll

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/testpki"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
)

const clusterID = "0190a1b2-0000-7000-8000-0000000000c1"

func signedKeys(t *testing.T, priv ed25519.PrivateKey, keyID, agentID string) *agentv1.SignedKeySet {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	sk, err := security.SignKeySet(priv, keyID, &agentv1.SigningKeySet{
		AgentId: agentID, IssuedAt: timestamppb.Now(), Keys: []*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sk
}

func TestCheckResponse(t *testing.T) {
	ca := testpki.NewCA(t)
	evil := testpki.NewCA(t)
	key, _ := identity.NewKey()
	other, _ := identity.NewKey()
	now := time.Now()
	good := func() *agentv1.RegisterResponse {
		return &agentv1.RegisterResponse{
			AgentId:           "agent-1",
			CertificatePem:    ca.Issue(t, key.Public(), "agent-1", nil, now.Add(-time.Minute), now.Add(time.Hour)),
			CaBundlePem:       ca.PEM,
			GatewayEndpoint:   "deck.example.org:8443",
			SignedSigningKeys: signedKeys(t, ca.Key, ca.Fingerprint(), "agent-1"),
		}
	}
	tests := []struct {
		name    string
		mod     func(r *agentv1.RegisterResponse)
		wantErr string
	}{
		{"valid", func(*agentv1.RegisterResponse) {}, ""},
		{"CA does not match pin", func(r *agentv1.RegisterResponse) { r.CaBundlePem = evil.PEM }, "pinned fingerprint"},
		{"certificate from other CA", func(r *agentv1.RegisterResponse) {
			r.CertificatePem = evil.Issue(t, key.Public(), "agent-1", nil, now.Add(-time.Minute), now.Add(time.Hour))
		}, "not issued by the pinned CA"},
		{"certificate for other key", func(r *agentv1.RegisterResponse) {
			r.CertificatePem = ca.Issue(t, other.Public(), "agent-1", nil, now.Add(-time.Minute), now.Add(time.Hour))
		}, "does not match the agent key"},
		{"subject mismatch", func(r *agentv1.RegisterResponse) {
			r.CertificatePem = ca.Issue(t, key.Public(), "agent-2", nil, now.Add(-time.Minute), now.Add(time.Hour))
		}, "does not match agent id"},
		{"bad endpoint", func(r *agentv1.RegisterResponse) { r.GatewayEndpoint = "deck" }, "gateway endpoint"},
		{"keys not signed by CA", func(r *agentv1.RegisterResponse) {
			r.SignedSigningKeys = signedKeys(t, evil.Key, evil.Fingerprint(), "agent-1")
		}, "not by the pinned CA"},
		{"keys forged with CA key id", func(r *agentv1.RegisterResponse) {
			r.SignedSigningKeys = signedKeys(t, evil.Key, ca.Fingerprint(), "agent-1")
		}, "invalid signature"},
		{"keys for other agent", func(r *agentv1.RegisterResponse) {
			r.SignedSigningKeys = signedKeys(t, ca.Key, ca.Fingerprint(), "agent-2")
		}, "another agent"},
		{"no keys", func(r *agentv1.RegisterResponse) { r.SignedSigningKeys = nil }, "without signed signing keys"},
		{"no agent id", func(r *agentv1.RegisterResponse) { r.AgentId = "" }, "without agent id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := good()
			tt.mod(r)
			m, err := CheckResponse(r, key, ca.Fingerprint(), clusterID)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if m.Identity.ClusterID != clusterID || m.Identity.AgentID != "agent-1" || len(m.Identity.SigningKeys) != 1 {
					t.Fatalf("identity %+v", m.Identity)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

type fakeEnroll struct {
	agentv1connect.UnimplementedEnrollmentServiceHandler
	t   *testing.T
	ca  *testpki.CA
	got *agentv1.RegisterRequest
}

func (f *fakeEnroll) Register(_ context.Context, req *connect.Request[agentv1.RegisterRequest]) (*connect.Response[agentv1.RegisterResponse], error) {
	f.got = req.Msg
	block, _ := pemDecode(req.Msg.GetCsrPem())
	csr, err := x509.ParseCertificateRequest(block)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	now := time.Now()
	return connect.NewResponse(&agentv1.RegisterResponse{
		AgentId:           "agent-9",
		CertificatePem:    f.ca.Issue(f.t, csr.PublicKey, "agent-9", nil, now.Add(-time.Minute), now.Add(time.Hour)),
		CaBundlePem:       f.ca.PEM,
		GatewayEndpoint:   "127.0.0.1:8443",
		SignedSigningKeys: signedKeys(f.t, f.ca.Key, f.ca.Fingerprint(), "agent-9"),
	}), nil
}

func TestEnrollAgainstPinnedPanel(t *testing.T) {
	ca := testpki.NewCA(t)
	srvKey, _ := identity.NewKey()
	srvCertPEM := ca.Issue(t, srvKey.Public(), "panel", []string{"127.0.0.1"}, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	keyPEM, _ := identity.EncodeKey(srvKey)
	tlsCert, err := tls.X509KeyPair(append(srvCertPEM, ca.PEM...), keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	fe := &fakeEnroll{t: t, ca: ca}
	mux := http.NewServeMux()
	mux.Handle(agentv1connect.NewEnrollmentServiceHandler(fe))
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	srv.StartTLS()
	defer srv.Close()

	m, err := Enroll(context.Background(), Options{
		PanelURL: srv.URL, Token: "zdt_0123456789abcdef", CAFingerprint: ca.Fingerprint(), ClusterID: clusterID,
		SystemRoots: x509.NewCertPool(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if fe.got.GetKind() != agentv1.AgentKind_AGENT_KIND_CLUSTER || fe.got.GetToken() != "zdt_0123456789abcdef" {
		t.Fatalf("request %v", fe.got)
	}
	if m.Identity.AgentID != "agent-9" || m.Identity.GatewayEndpoint != "127.0.0.1:8443" {
		t.Fatalf("identity %+v", m.Identity)
	}

	// A different pin aborts before anything is sent.
	other := testpki.NewCA(t)
	fe.got = nil
	if _, err := Enroll(context.Background(), Options{
		PanelURL: srv.URL, Token: "zdt_0123456789abcdef", CAFingerprint: other.Fingerprint(), ClusterID: clusterID,
		SystemRoots: x509.NewCertPool(),
	}); err == nil || fe.got != nil {
		t.Fatalf("enrolled against an unpinned panel: %v", err)
	}
}

func TestHTTPClientCheckRedirect(t *testing.T) {
	ca := testpki.NewCA(t)
	srvKey, _ := identity.NewKey()
	srvCertPEM := ca.Issue(t, srvKey.Public(), "panel", []string{"127.0.0.1"}, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	keyPEM, _ := identity.EncodeKey(srvKey)
	tlsCert, err := tls.X509KeyPair(append(srvCertPEM, ca.PEM...), keyPEM)
	if err != nil {
		t.Fatal(err)
	}

	var gotAuth, gotProxyAuth, gotCookie, gotToken, gotAPIKey, gotSafe string
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotProxyAuth = r.Header.Get("Proxy-Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotToken = r.Header.Get("X-Auth-Token")
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotSafe = r.Header.Get("X-Custom")
		w.WriteHeader(http.StatusOK)
	}))
	target.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	target.StartTLS()
	defer target.Close()

	var redirectSrvURL string
	redirectSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross-origin":
			http.Redirect(w, r, target.URL+"/final", http.StatusFound)
		case "/downgrade":
			http.Redirect(w, r, "http://127.0.0.1/plain", http.StatusFound)
		case "/ftp":
			http.Redirect(w, r, "ftp://127.0.0.1/file", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, redirectSrvURL+"/loop", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	redirectSrv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	redirectSrv.StartTLS()
	defer redirectSrv.Close()
	redirectSrvURL = redirectSrv.URL

	client, err := NewHTTPClient(redirectSrv.URL, ca.Fingerprint(), x509.NewCertPool())
	if err != nil {
		t.Fatal(err)
	}
	if client.CheckRedirect == nil {
		t.Fatal("CheckRedirect must be configured")
	}

	t.Run("cross-origin strips sensitive headers", func(t *testing.T) {
		gotAuth, gotProxyAuth, gotCookie, gotToken, gotAPIKey, gotSafe = "", "", "", "", "", ""
		req, err := http.NewRequest(http.MethodGet, redirectSrv.URL+"/cross-origin", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Proxy-Authorization", "Basic secret")
		req.Header.Set("Cookie", "sid=secret")
		req.Header.Set("X-Auth-Token", "tok-secret")
		req.Header.Set("X-Api-Key", "key-secret")
		req.Header.Set("X-Custom", "keep-me")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if gotAuth != "" || gotProxyAuth != "" || gotCookie != "" || gotToken != "" || gotAPIKey != "" {
			t.Fatalf("sensitive headers leaked: auth=%q proxy=%q cookie=%q token=%q apikey=%q",
				gotAuth, gotProxyAuth, gotCookie, gotToken, gotAPIKey)
		}
		if gotSafe != "keep-me" {
			t.Fatalf("non-sensitive header dropped: got %q", gotSafe)
		}
	})

	t.Run("https to http downgrade blocked", func(t *testing.T) {
		resp, err := client.Get(redirectSrv.URL + "/downgrade")
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected downgrade error")
		}
		if !strings.Contains(err.Error(), "https") {
			t.Fatalf("unexpected err: %v", err)
		}
	})

	t.Run("non-https scheme blocked", func(t *testing.T) {
		resp, err := client.Get(redirectSrv.URL + "/ftp")
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected non-https error")
		}
	})

	t.Run("redirect count capped at 5", func(t *testing.T) {
		resp, err := client.Get(redirectSrv.URL + "/loop")
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected redirect limit error")
		}
		if !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("unexpected err: %v", err)
		}
	})

	t.Run("https client rejects http even with crafted via", func(t *testing.T) {
		origHTTP, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/start", nil)
		nextHTTP, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/next", nil)
		if err := client.CheckRedirect(nextHTTP, []*http.Request{origHTTP}); err == nil {
			t.Fatal("expected https client to reject non-https redirect")
		}
	})

	t.Run("lab http origin allows http redirect but strips cross-origin headers", func(t *testing.T) {
		httpClient, err := NewHTTPClient("http://127.0.0.1:8080", ca.Fingerprint(), x509.NewCertPool())
		if err != nil {
			t.Fatal(err)
		}
		orig, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/start", nil)
		nextSame, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/next", nil)
		nextSame.Header.Set("Authorization", "Bearer keep")
		if err := httpClient.CheckRedirect(nextSame, []*http.Request{orig}); err != nil {
			t.Fatalf("same-origin http redirect rejected: %v", err)
		}
		if nextSame.Header.Get("Authorization") == "" {
			t.Fatal("same-origin Authorization unexpectedly stripped")
		}
		nextSub, _ := http.NewRequest(http.MethodGet, "http://sub.127.0.0.1:8080/next", nil)
		nextSub.Header.Set("Authorization", "Bearer strip")
		nextSub.Header.Set("Proxy-Authorization", "Basic strip")
		nextSub.Header.Set("Cookie", "a=b")
		nextSub.Header.Set("X-Enrollment-Token", "zdt_secret")
		nextSub.Header.Set("X-Zenitdeck-Api-Key", "key_secret")
		if err := httpClient.CheckRedirect(nextSub, []*http.Request{orig}); err != nil {
			t.Fatalf("cross-origin http redirect rejected: %v", err)
		}
		if nextSub.Header.Get("Authorization") != "" ||
			nextSub.Header.Get("Proxy-Authorization") != "" ||
			nextSub.Header.Get("Cookie") != "" ||
			nextSub.Header.Get("X-Enrollment-Token") != "" ||
			nextSub.Header.Get("X-Zenitdeck-Api-Key") != "" {
			t.Fatalf("cross-origin headers leaked: %v", nextSub.Header)
		}
		httpsStep, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1:8443/step", nil)
		backToHTTP, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/back", nil)
		if err := httpClient.CheckRedirect(backToHTTP, []*http.Request{orig, httpsStep}); err == nil {
			t.Fatal("expected https->http downgrade from intermediate https hop to be rejected")
		}
	})
}
