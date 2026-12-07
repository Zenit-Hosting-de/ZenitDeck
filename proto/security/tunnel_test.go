package security

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

func TestTunnelHeaderSignature(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	v, err := NewVerifier([]*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}})
	if err != nil {
		t.Fatal(err)
	}
	h := &clusteragentv1.TunnelHeader{ClusterId: "c1", ImpersonateUser: "zenitdeck:user:alice"}
	good, err := SignTunnelHeader(priv, "k1", h)
	if err != nil {
		t.Fatal(err)
	}
	forged, _ := SignTunnelHeader(other, "k1", h)
	unknown, _ := SignTunnelHeader(priv, "k2", h)
	tampered := &clusteragentv1.SignedTunnelHeader{Payload: append([]byte(nil), good.Payload...), Signature: good.Signature, KeyId: "k1"}
	tampered.Payload[len(tampered.Payload)-1] ^= 1
	// An action signature over the same bytes must not verify as tunnel header.
	crossAction := &clusteragentv1.SignedTunnelHeader{Payload: good.Payload, Signature: ed25519.Sign(priv, good.Payload), KeyId: "k1"}

	tests := []struct {
		name    string
		in      *clusteragentv1.SignedTunnelHeader
		wantErr error
	}{
		{"valid", good, nil},
		{"forged", forged, ErrBadSignature},
		{"unknown key", unknown, ErrUnknownKey},
		{"tampered", tampered, ErrBadSignature},
		{"action signature", crossAction, ErrBadSignature},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := v.VerifyTunnelHeader(tt.in)
			if tt.wantErr == nil {
				if err != nil || got.GetImpersonateUser() != "zenitdeck:user:alice" {
					t.Fatalf("got %v, %v", got, err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}

	// A tunnel header signature must not verify as an action.
	if _, err := v.Verify(&agentv1.SignedAction{Payload: good.Payload, Signature: good.Signature, KeyId: "k1"}); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tunnel signature accepted as action: %v", err)
	}
}
