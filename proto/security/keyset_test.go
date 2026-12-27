package security

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestVerifyKeySet(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	newPub, newPriv, _ := ed25519.GenerateKey(rand.Reader)
	trusted := []*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}}
	set := func(agent string, keys ...*agentv1.SigningKey) *agentv1.SigningKeySet {
		return &agentv1.SigningKeySet{AgentId: agent, IssuedAt: timestamppb.Now(), Keys: keys}
	}
	sign := func(t *testing.T, p ed25519.PrivateKey, id string, s *agentv1.SigningKeySet) *agentv1.SignedKeySet {
		t.Helper()
		sk, err := SignKeySet(p, id, s)
		if err != nil {
			t.Fatal(err)
		}
		return sk
	}
	rotated := set("a1", &agentv1.SigningKey{KeyId: "k1", PublicKey: pub}, &agentv1.SigningKey{KeyId: "k2", PublicKey: newPub})

	tests := []struct {
		name     string
		signed   func(t *testing.T) *agentv1.SignedKeySet
		wantErr  error
		wantKeys int
	}{
		{"valid rotation", func(t *testing.T) *agentv1.SignedKeySet { return sign(t, priv, "k1", rotated) }, nil, 2},
		{"signed by untrusted key", func(t *testing.T) *agentv1.SignedKeySet { return sign(t, newPriv, "k2", rotated) }, ErrUnknownKey, 0},
		{"untrusted key claims trusted id", func(t *testing.T) *agentv1.SignedKeySet { return sign(t, newPriv, "k1", rotated) }, ErrBadSignature, 0},
		{"tampered", func(t *testing.T) *agentv1.SignedKeySet {
			sk := sign(t, priv, "k1", rotated)
			sk.Payload[len(sk.Payload)-1] ^= 0xff
			return sk
		}, ErrBadSignature, 0},
		{"other agent", func(t *testing.T) *agentv1.SignedKeySet {
			return sign(t, priv, "k1", set("a2", &agentv1.SigningKey{KeyId: "k1", PublicKey: pub}))
		}, ErrKeySetAgent, 0},
		{"empty set", func(t *testing.T) *agentv1.SignedKeySet { return sign(t, priv, "k1", set("a1")) }, errAny, 0},
		{"invalid key", func(t *testing.T) *agentv1.SignedKeySet {
			return sign(t, priv, "k1", set("a1", &agentv1.SigningKey{KeyId: "k9", PublicKey: []byte{1}}))
		}, errAny, 0},
		{"missing issued_at", func(t *testing.T) *agentv1.SignedKeySet {
			s := set("a1", &agentv1.SigningKey{KeyId: "k1", PublicKey: pub})
			s.IssuedAt = nil
			return sign(t, priv, "k1", s)
		}, errAny, 0},
		{"unprefixed signature", func(t *testing.T) *agentv1.SignedKeySet {
			sk := sign(t, priv, "k1", rotated)
			sk.Signature = ed25519.Sign(priv, sk.Payload)
			return sk
		}, ErrBadSignature, 0},
		{"action domain signature", func(t *testing.T) *agentv1.SignedKeySet {
			sk := sign(t, priv, "k1", rotated)
			sk.Signature = ed25519.Sign(priv, domainSigningInput(actionDomain, sk.Payload))
			return sk
		}, ErrBadSignature, 0},
		{"tunnel domain signature", func(t *testing.T) *agentv1.SignedKeySet {
			sk := sign(t, priv, "k1", rotated)
			sk.Signature = ed25519.Sign(priv, tunnelSigningInput(sk.Payload))
			return sk
		}, ErrBadSignature, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := NewVerifier(trusted)
			if err != nil {
				t.Fatal(err)
			}
			got, err := v.VerifyKeySet(tt.signed(t), "a1")
			switch {
			case tt.wantErr == nil && err != nil:
				t.Fatalf("unexpected error %v", err)
			case errors.Is(tt.wantErr, errAny) && err == nil:
				t.Fatal("expected an error")
			case tt.wantErr != nil && !errors.Is(tt.wantErr, errAny) && !errors.Is(err, tt.wantErr):
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && len(got.GetKeys()) != tt.wantKeys {
				t.Fatalf("keys = %d, want %d", len(got.GetKeys()), tt.wantKeys)
			}
		})
	}

	// Cross-check: a key set signature must not verify as an action.
	v, err := NewVerifier(trusted)
	if err != nil {
		t.Fatal(err)
	}
	sk := sign(t, priv, "k1", rotated)
	if _, err := v.Verify(&agentv1.SignedAction{Payload: sk.Payload, Signature: sk.Signature, KeyId: "k1"}); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("key set signature accepted as action: %v", err)
	}
}

// errAny marks test cases that only require some error.
var errAny = errors.New("any error")
