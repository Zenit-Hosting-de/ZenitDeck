package security

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestSignVerify(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	env := &agentv1.ActionEnvelope{
		ActionId: "a1",
		AgentId:  "agent-1",
		Nonce:    []byte("0123456789abcdef"),
		Action:   &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: "hi"}},
	}
	signed, err := SignAction(priv, "k1", env)
	if err != nil {
		t.Fatal(err)
	}
	tampered := &agentv1.SignedAction{Payload: append([]byte(nil), signed.Payload...), Signature: signed.Signature, KeyId: "k1"}
	tampered.Payload[len(tampered.Payload)-1] ^= 0xff
	unprefixed := &agentv1.SignedAction{Payload: signed.Payload, Signature: ed25519.Sign(priv, signed.Payload), KeyId: "k1"}
	wrongDomain := &agentv1.SignedAction{Payload: signed.Payload, Signature: ed25519.Sign(priv, domainSigningInput(keySetDomain, signed.Payload)), KeyId: "k1"}

	tests := []struct {
		name    string
		keys    []*agentv1.SigningKey
		action  *agentv1.SignedAction
		wantErr error
	}{
		{"valid", []*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}}, signed, nil},
		{"unknown key", []*agentv1.SigningKey{{KeyId: "k2", PublicKey: pub}}, signed, ErrUnknownKey},
		{"wrong key", []*agentv1.SigningKey{{KeyId: "k1", PublicKey: otherPub}}, signed, ErrBadSignature},
		{"tampered", []*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}}, tampered, ErrBadSignature},
		{"unprefixed signature", []*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}}, unprefixed, ErrBadSignature},
		{"keyset domain signature", []*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}}, wrongDomain, ErrBadSignature},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := NewVerifier(tt.keys)
			if err != nil {
				t.Fatal(err)
			}
			got, err := v.Verify(tt.action)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && got.GetPing().GetPayload() != "hi" {
				t.Fatalf("unexpected payload %v", got)
			}
		})
	}
}

func TestFingerprintMatches(t *testing.T) {
	der := []byte("certificate")
	fp := Fingerprint(der)
	tests := []struct {
		name     string
		expected string
		want     bool
	}{
		{"exact", fp, true},
		{"uppercase", "SHA256:" + fp[len("sha256:"):], true},
		{"missing prefix", fp[len("sha256:"):], false},
		{"different", Fingerprint([]byte("other")), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FingerprintMatches(der, tt.expected); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}
