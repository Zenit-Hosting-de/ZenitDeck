package state

import (
	"context"
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/testpki"
)

const (
	ns   = "zenitdeck-system"
	name = "zenitdeck-cluster-agent"
	cfg  = `{"panel_url":"https://deck.example.org","ca_fingerprint":"sha256:00","enroll_token":"zdt_secret_token_value","cluster_id":"c","mode":"full"}`
)

func newClient() *fake.Clientset {
	return fake.NewClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Data: map[string][]byte{KeyConfig: []byte(cfg)}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "other"}, Data: map[string][]byte{"x": []byte("y")}},
	)
}

func material(t *testing.T) *identity.Material {
	t.Helper()
	ca := testpki.NewCA(t)
	key, _ := identity.NewKey()
	cert := ca.Issue(t, key.Public(), "agent-1", nil, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	return &identity.Material{Key: key, CertPEM: cert, CAPEM: ca.PEM, Identity: identity.Identity{
		AgentID: "agent-1", ClusterID: "c", GatewayEndpoint: "deck.example.org:8443",
		SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: make([]byte, ed25519.PublicKeySize)}},
	}}
}

func TestEnrollmentRoundTrip(t *testing.T) {
	ctx := context.Background()
	client := newClient()
	s := NewStore(client, ns, name)
	if _, err := s.Load(ctx); !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("Load before enrollment: %v", err)
	}
	m := material(t)
	if err := s.SaveEnrollment(ctx, m); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Key.Equal(m.Key) || got.Identity.AgentID != "agent-1" || string(got.CertPEM) != string(m.CertPEM) {
		t.Fatalf("material mismatch: %+v", got.Identity)
	}
	raw, _ := s.ConfigJSON(ctx)
	if strings.Contains(string(raw), "enroll_token") || !strings.Contains(string(raw), "cluster_id") {
		t.Fatalf("config.json after enrollment: %s", raw)
	}

	// Only get/update on exactly the agent's own Secret.
	for _, a := range client.Actions() {
		ra, ok := a.(interface{ GetName() string })
		verb := a.GetVerb()
		if a.GetResource().Resource != "secrets" || a.GetNamespace() != ns || (verb != "get" && verb != "update") {
			t.Fatalf("unexpected API call %s %s", verb, a.GetResource())
		}
		if ok && ra.GetName() != "" && ra.GetName() != name {
			t.Fatalf("access to secret %q", ra.GetName())
		}
		if u, ok := a.(k8stesting.UpdateAction); ok {
			if u.GetObject().(*corev1.Secret).Name != name {
				t.Fatalf("update of another secret")
			}
		}
	}
	other, _ := client.CoreV1().Secrets(ns).Get(ctx, "other", metav1.GetOptions{})
	if string(other.Data["x"]) != "y" || len(other.Data) != 1 {
		t.Fatal("other secret modified")
	}
}

func TestSaveCertificateAndIdentity(t *testing.T) {
	ctx := context.Background()
	s := NewStore(newClient(), ns, name)
	m := material(t)
	if err := s.SaveEnrollment(ctx, m); err != nil {
		t.Fatal(err)
	}
	ca := testpki.NewCA(t)
	newCert := ca.Issue(t, m.Key.Public(), "agent-1", nil, time.Now(), time.Now().Add(2*time.Hour))
	otherKey, _ := identity.NewKey()
	foreign := ca.Issue(t, otherKey.Public(), "agent-1", nil, time.Now(), time.Now().Add(2*time.Hour))

	tests := []struct {
		name    string
		cert    []byte
		wantErr bool
	}{
		{"renewed certificate", newCert, false},
		{"certificate for another key", foreign, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.SaveCertificate(ctx, tt.cert, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
	got, err := s.Load(ctx)
	if err != nil || string(got.CertPEM) != string(newCert) || string(got.CAPEM) != string(m.CAPEM) {
		t.Fatalf("after renewal: %v", err)
	}

	id := got.Identity
	id.SigningKeysIssuedAt = time.Unix(1_800_000_000, 0).UTC()
	if err := s.SaveIdentity(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Load(ctx); !got.Identity.SigningKeysIssuedAt.Equal(id.SigningKeysIssuedAt) {
		t.Fatal("identity not stored")
	}
	if err := s.SaveIdentity(ctx, identity.Identity{}); err == nil {
		t.Fatal("empty identity stored")
	}
}

func TestUpdateRetriesOnConflict(t *testing.T) {
	ctx := context.Background()
	client := newClient()
	conflicts := 2
	client.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			conflicts--
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, name, errors.New("modified"))
		}
		return false, nil, nil
	})
	if err := NewStore(client, ns, name).SaveEnrollment(ctx, material(t)); err != nil {
		t.Fatalf("not retried: %v", err)
	}
	if conflicts != 0 {
		t.Fatal("reactor not hit")
	}
}

func TestLoadRejectsPartialState(t *testing.T) {
	ctx := context.Background()
	client := newClient()
	sec, _ := client.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	sec.Data[KeyIdentity] = []byte(`{"agent_id":"a","cluster_id":"c","gateway_endpoint":"h:1","signing_keys":[{"key_id":"k","public_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}]}`)
	_, _ = client.CoreV1().Secrets(ns).Update(ctx, sec, metav1.UpdateOptions{})
	if _, err := NewStore(client, ns, name).Load(ctx); err == nil || errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("partial state accepted: %v", err)
	}
}
