package pki

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/google/uuid"
)

func newCA(t *testing.T) *CA {
	t.Helper()
	data, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := Load(data)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func csrFor(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func TestSignAgentCSR(t *testing.T) {
	ca := newCA(t)
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := uuid.New()

	tests := []struct {
		name    string
		csr     []byte
		kind    string
		wantErr bool
	}{
		{"ed25519 node", csrFor(t, edKey), KindNode, false},
		{"ed25519 cluster", csrFor(t, edKey), KindCluster, false},
		{"ecdsa rejected", csrFor(t, ecKey), KindNode, true},
		{"bad kind", csrFor(t, edKey), "admin", true},
		{"garbage", []byte("nope"), KindNode, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issued, err := ca.SignAgentCSR(tt.csr, id, tt.kind, time.Hour)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			block, _ := pem.Decode(issued.PEM)
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cert.Verify(x509.VerifyOptions{Roots: ca.Pool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
				t.Fatalf("verify: %v", err)
			}
			gotID, gotKind, err := AgentIdentity(cert)
			if err != nil || gotID != id || gotKind != tt.kind {
				t.Fatalf("identity = %v %v %v", gotID, gotKind, err)
			}
			if issued.Serial != SerialString(cert.SerialNumber) {
				t.Fatal("serial mismatch")
			}
		})
	}
}

func TestIssueServerCert(t *testing.T) {
	ca := newCA(t)
	cert, err := ca.IssueServerCert([]string{"deck.example.org", "10.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"deck.example.org", "10.0.0.1"} {
		if _, err := cert.Leaf.Verify(x509.VerifyOptions{Roots: ca.Pool(), DNSName: host}); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
	}
}
