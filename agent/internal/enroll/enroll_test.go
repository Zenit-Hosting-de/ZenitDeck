package enroll

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/testpki"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
)

// fakePanel implements the enrollment service with a test CA.
type fakePanel struct {
	t        *testing.T
	agentCA  *testpki.CA // issues client certificates
	bundle   []byte      // CA bundle returned to the agent
	pub      ed25519.PublicKey
	endpoint string
	gotReq   *agentv1.RegisterRequest
}

func (f *fakePanel) Register(_ context.Context, req *connect.Request[agentv1.RegisterRequest]) (*connect.Response[agentv1.RegisterResponse], error) {
	f.gotReq = req.Msg
	if req.Msg.GetToken() != "zdt_good" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired token"))
	}
	if req.Msg.GetKind() != agentv1.AgentKind_AGENT_KIND_NODE {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("kind"))
	}
	const id = "0193a1b2-0000-7000-8000-000000000001"
	return connect.NewResponse(&agentv1.RegisterResponse{
		AgentId:           id,
		CertificatePem:    f.agentCA.SignCSR(f.t, req.Msg.GetCsrPem(), id, time.Now().Add(-time.Minute), 90*24*time.Hour),
		CaBundlePem:       f.bundle,
		GatewayEndpoint:   f.endpoint,
		SignedSigningKeys: f.agentCA.SignKeySet(f.t, id, &agentv1.SigningKey{KeyId: "k1", PublicKey: f.pub}),
	}), nil
}

func startPanel(t *testing.T, f *fakePanel, cert tls.Certificate) string {
	t.Helper()
	path, h := agentv1connect.NewEnrollmentServiceHandler(f)
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestEnrollTLSPinning(t *testing.T) {
	internal := testpki.NewCA(t, "ZenitDeck Internal CA")
	public := testpki.NewCA(t, "Public Root")
	evil := testpki.NewCA(t, "Evil CA")
	pub, _, _ := ed25519.GenerateKey(rand.Reader)

	// MITM attempt: leaf from the evil CA, but the real internal CA
	// certificate appended to the chain.
	mitm := evil.ServerCert(t)
	mitm.Certificate = [][]byte{mitm.Certificate[0], internal.Cert.Raw}

	tests := []struct {
		name        string
		serverCert  tls.Certificate
		bundle      []byte
		pin         string
		systemRoots *x509.CertPool
		token       string
		endpoint    string
		wantErr     string
	}{
		{name: "pinned internal CA", serverCert: internal.ServerCert(t), bundle: internal.PEM(), pin: internal.Fingerprint()},
		{name: "pin uppercase", serverCert: internal.ServerCert(t), bundle: internal.PEM(), pin: strings.ToUpper(internal.Fingerprint())},
		{name: "fingerprint mismatch", serverCert: internal.ServerCert(t), bundle: internal.PEM(), pin: evil.Fingerprint(), wantErr: "neither publicly trusted"},
		{name: "publicly trusted server cert", serverCert: public.ServerCert(t), bundle: internal.PEM(), pin: internal.Fingerprint(), systemRoots: public.Pool()},
		{name: "chain contains pinned CA but leaf not signed by it", serverCert: mitm, bundle: internal.PEM(), pin: internal.Fingerprint(), wantErr: "does not verify against the pinned CA"},
		{name: "returned bundle lacks pinned CA", serverCert: public.ServerCert(t), bundle: evil.PEM(), pin: internal.Fingerprint(), systemRoots: public.Pool(), wantErr: "aborting enrollment"},
		{name: "token rejected", serverCert: internal.ServerCert(t), bundle: internal.PEM(), pin: internal.Fingerprint(), token: "zdt_bad", wantErr: "unauthenticated"},
		{name: "invalid gateway endpoint", serverCert: internal.ServerCert(t), bundle: internal.PEM(), pin: internal.Fingerprint(), endpoint: "no-port", wantErr: "gateway endpoint"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := tt.endpoint
			if endpoint == "" {
				endpoint = "127.0.0.1:8443"
			}
			f := &fakePanel{t: t, agentCA: internal, bundle: tt.bundle, pub: pub, endpoint: endpoint}
			url := startPanel(t, f, tt.serverCert)
			store, err := identity.NewStore(filepath.Join(t.TempDir(), "state"))
			if err != nil {
				t.Fatal(err)
			}
			token := tt.token
			if token == "" {
				token = "zdt_good"
			}
			systemRoots := tt.systemRoots
			if systemRoots == nil {
				systemRoots = x509.NewCertPool() // empty: nothing is publicly trusted
			}
			res, err := Enroll(context.Background(), Options{
				PanelURL: url, Token: token, CAFingerprint: tt.pin, Store: store,
				Inventory: &agentv1.Inventory{Hostname: "srv1"}, SystemRoots: systemRoots, Timeout: 10 * time.Second,
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tt.wantErr)) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				if store.Enrolled() {
					t.Fatal("failed enrollment must not leave an identity behind")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.GatewayEndpoint != "127.0.0.1:8443" || res.AgentID == "" {
				t.Fatalf("result %+v", res)
			}
			if f.gotReq.GetInventory().GetHostname() != "srv1" || !strings.Contains(string(f.gotReq.GetCsrPem()), "CERTIFICATE REQUEST") {
				t.Fatalf("request %+v", f.gotReq)
			}
			id, err := store.LoadIdentity()
			if err != nil || id.AgentID != res.AgentID || len(id.SigningKeys) != 1 {
				t.Fatalf("identity %+v err %v", id, err)
			}
			if _, err := store.TLSCertificate(); err != nil {
				t.Fatal(err)
			}
			if _, err := store.PinnedPool(tt.pin); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckResponse(t *testing.T) {
	ca := testpki.NewCA(t, "ca")
	other := testpki.NewCA(t, "other")
	key, _ := identity.NewKey()
	otherKey, _ := identity.NewKey()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	const id = "agent-1"
	good := func() *agentv1.RegisterResponse {
		return &agentv1.RegisterResponse{
			AgentId:           id,
			CertificatePem:    ca.Issue(t, key.Public(), id, time.Now().Add(-time.Minute), time.Hour),
			CaBundlePem:       ca.PEM(),
			GatewayEndpoint:   "deck:8443",
			SignedSigningKeys: ca.SignKeySet(t, id, &agentv1.SigningKey{KeyId: "k1", PublicKey: pub}),
		}
	}
	tests := []struct {
		name    string
		mod     func(r *agentv1.RegisterResponse)
		wantErr string
	}{
		{name: "valid"},
		{name: "missing agent id", mod: func(r *agentv1.RegisterResponse) { r.AgentId = "" }, wantErr: "agent id"},
		{name: "cert for other key", mod: func(r *agentv1.RegisterResponse) {
			r.CertificatePem = ca.Issue(t, otherKey.Public(), id, time.Now(), time.Hour)
		}, wantErr: "does not match the agent key"},
		{name: "cert from other CA", mod: func(r *agentv1.RegisterResponse) {
			r.CertificatePem = other.Issue(t, key.Public(), id, time.Now(), time.Hour)
		}, wantErr: "not issued by the pinned CA"},
		{name: "cert for other agent", mod: func(r *agentv1.RegisterResponse) {
			r.CertificatePem = ca.Issue(t, key.Public(), "agent-2", time.Now(), time.Hour)
		}, wantErr: "does not match agent id"},
		{name: "bundle without pinned CA", mod: func(r *agentv1.RegisterResponse) { r.CaBundlePem = other.PEM() }, wantErr: "aborting"},
		{name: "bundle with pinned CA among others", mod: func(r *agentv1.RegisterResponse) {
			r.CaBundlePem = append(other.PEM(), ca.PEM()...)
		}},
		{name: "no signing keys", mod: func(r *agentv1.RegisterResponse) { r.SignedSigningKeys = nil }, wantErr: "signing keys"},
		{name: "bad signing key", mod: func(r *agentv1.RegisterResponse) {
			r.SignedSigningKeys = ca.SignKeySet(t, id, &agentv1.SigningKey{KeyId: "k1", PublicKey: []byte{1, 2}})
		}, wantErr: "signing keys"},
		{name: "empty key set", mod: func(r *agentv1.RegisterResponse) { r.SignedSigningKeys = ca.SignKeySet(t, id) }, wantErr: "signing keys"},
		// A MITM with a publicly trusted certificate passes through the real
		// certificate and bundle but replaces the signing keys.
		{name: "key set signed by another CA", mod: func(r *agentv1.RegisterResponse) {
			r.SignedSigningKeys = other.SignKeySet(t, id, &agentv1.SigningKey{KeyId: "k1", PublicKey: pub})
		}, wantErr: "not by the pinned CA"},
		{name: "key set signed by another key under the CA key id", mod: func(r *agentv1.RegisterResponse) {
			sk := other.SignKeySet(t, id, &agentv1.SigningKey{KeyId: "k1", PublicKey: pub})
			sk.KeyId = ca.Fingerprint()
			r.SignedSigningKeys = sk
		}, wantErr: "signature"},
		{name: "keys replaced in signed payload", mod: func(r *agentv1.RegisterResponse) {
			evil := other.SignKeySet(t, id, &agentv1.SigningKey{KeyId: "k1", PublicKey: pub})
			r.SignedSigningKeys.Payload = evil.GetPayload()
		}, wantErr: "signature"},
		{name: "key set for another agent", mod: func(r *agentv1.RegisterResponse) {
			r.SignedSigningKeys = ca.SignKeySet(t, "agent-2", &agentv1.SigningKey{KeyId: "k1", PublicKey: pub})
		}, wantErr: "another agent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := good()
			if tt.mod != nil {
				tt.mod(r)
			}
			_, err := CheckResponse(r, key, ca.Fingerprint())
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestEnrollOptionValidation(t *testing.T) {
	store, _ := identity.NewStore(t.TempDir())
	fp := testpki.NewCA(t, "ca").Fingerprint()
	tests := []struct {
		name string
		opts Options
	}{
		{"http url", Options{PanelURL: "http://deck", Token: "t", CAFingerprint: fp, Store: store}},
		{"bad fingerprint", Options{PanelURL: "https://deck", Token: "t", CAFingerprint: "abc", Store: store}},
		{"empty token", Options{PanelURL: "https://deck", Token: " ", CAFingerprint: fp, Store: store}},
		{"no store", Options{PanelURL: "https://deck", Token: "t", CAFingerprint: fp}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Enroll(context.Background(), tt.opts); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestHTTPClientCheckRedirect(t *testing.T) {
	ca := testpki.NewCA(t, "ca")
	srvCert := ca.ServerCert(t)

	var gotAuth, gotCookie, gotToken, gotAPIKey, gotSafe string
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotToken = r.Header.Get("X-Auth-Token")
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotSafe = r.Header.Get("X-Custom")
		w.WriteHeader(http.StatusOK)
	}))
	target.TLS = &tls.Config{Certificates: []tls.Certificate{srvCert}}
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
	redirectSrv.TLS = &tls.Config{Certificates: []tls.Certificate{srvCert}}
	redirectSrv.StartTLS()
	defer redirectSrv.Close()
	redirectSrvURL = redirectSrv.URL

	client, err := NewHTTPClient(redirectSrv.URL, ca.Fingerprint(), ca.Pool())
	if err != nil {
		t.Fatal(err)
	}
	if client.CheckRedirect == nil {
		t.Fatal("CheckRedirect must be configured")
	}

	t.Run("cross-origin strips sensitive headers", func(t *testing.T) {
		gotAuth, gotCookie, gotToken, gotAPIKey, gotSafe = "", "", "", "", ""
		req, err := http.NewRequest(http.MethodGet, redirectSrv.URL+"/cross-origin", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Cookie", "sid=secret")
		req.Header.Set("X-Auth-Token", "tok-secret")
		req.Header.Set("X-Api-Key", "key-secret")
		req.Header.Set("X-Custom", "keep-me")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if gotAuth != "" || gotCookie != "" || gotToken != "" || gotAPIKey != "" {
			t.Fatalf("sensitive headers leaked: auth=%q cookie=%q token=%q apikey=%q", gotAuth, gotCookie, gotToken, gotAPIKey)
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

	t.Run("lab http origin allows http redirect but strips cross-origin headers", func(t *testing.T) {
		httpClient, err := NewHTTPClient("http://127.0.0.1:8080", ca.Fingerprint(), ca.Pool())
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
		nextSub.Header.Set("Cookie", "a=b")
		nextSub.Header.Set("X-Enrollment-Token", "zdt_secret")
		if err := httpClient.CheckRedirect(nextSub, []*http.Request{orig}); err != nil {
			t.Fatalf("cross-origin http redirect rejected: %v", err)
		}
		if nextSub.Header.Get("Authorization") != "" || nextSub.Header.Get("Cookie") != "" || nextSub.Header.Get("X-Enrollment-Token") != "" {
			t.Fatalf("cross-origin headers leaked: %v", nextSub.Header)
		}
		httpsStep, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1:8443/step", nil)
		backToHTTP, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/back", nil)
		if err := httpClient.CheckRedirect(backToHTTP, []*http.Request{orig, httpsStep}); err == nil {
			t.Fatal("expected https->http downgrade from intermediate https hop to be rejected")
		}
	})

	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status)+" cross-origin POST blocked", func(t *testing.T) {
			hitTarget := false
			postTarget := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hitTarget = true
				w.WriteHeader(http.StatusOK)
			}))
			postTarget.TLS = &tls.Config{Certificates: []tls.Certificate{srvCert}}
			postTarget.StartTLS()
			defer postTarget.Close()

			postRedir := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, postTarget.URL+"/steal", status)
			}))
			postRedir.TLS = &tls.Config{Certificates: []tls.Certificate{srvCert}}
			postRedir.StartTLS()
			defer postRedir.Close()

			pc, err := NewHTTPClient(postRedir.URL, ca.Fingerprint(), ca.Pool())
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, postRedir.URL+"/register", strings.NewReader(`{"token":"zdt_secret"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := pc.Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("expected cross-origin %d POST redirect to be rejected", status)
			}
			if !strings.Contains(err.Error(), "non-idempotent") {
				t.Fatalf("unexpected error: %v", err)
			}
			if hitTarget {
				t.Fatalf("cross-origin target was contacted on %d POST redirect", status)
			}
		})
	}
}
