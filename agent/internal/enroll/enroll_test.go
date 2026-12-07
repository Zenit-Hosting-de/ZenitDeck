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
