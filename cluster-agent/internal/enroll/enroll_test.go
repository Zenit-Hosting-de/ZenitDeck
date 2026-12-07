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
