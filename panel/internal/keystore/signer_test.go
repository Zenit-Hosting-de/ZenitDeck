package keystore

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func seed(t *testing.T) []byte {
	t.Helper()
	s, err := newSeed()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func signerFor(t *testing.T, rec keyRecord) *Signer {
	t.Helper()
	s := &Signer{}
	if err := s.set(rec); err != nil {
		t.Fatal(err)
	}
	return s
}

func ping(agentID string) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: uuid.NewString(), AgentId: agentID, Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}}}
}

// TestRotationAsSeenByAgent walks through both rotation phases with the
// verification logic of the agent (security.Verifier): an agent connected
// during both phases ends up trusting only the new key.
func TestRotationAsSeenByAgent(t *testing.T) {
	agentID := uuid.NewString()
	oldSeed, newSeed := seed(t), seed(t)
	initial := signerFor(t, keyRecord{Active: oldSeed})
	staged := signerFor(t, keyRecord{Active: oldSeed, Next: newSeed, StagedAt: time.Now()})
	activated := signerFor(t, keyRecord{Active: newSeed})
	_, untrustedPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	untrusted := NewSigner(untrustedPriv)

	agent, err := security.NewVerifier(initial.PublicKeys())
	if err != nil {
		t.Fatal(err)
	}
	apply := func(s *Signer) error {
		set, err := s.SignKeySet(agentID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		got, err := agent.VerifyKeySet(set, agentID)
		if err != nil {
			return err
		}
		return agent.SetKeys(got.GetKeys())
	}
	verify := func(s *Signer) error {
		sa, err := s.Sign(ping(agentID))
		if err != nil {
			t.Fatal(err)
		}
		_, err = agent.Verify(sa)
		return err
	}

	steps := []struct {
		name    string
		run     func() error
		wantErr bool
	}{
		{"set signed only by an untrusted key is rejected", func() error { return apply(untrusted) }, true},
		{"staged set is accepted (signed with the old key)", func() error { return apply(staged) }, false},
		{"actions are still signed with the old key", func() error { return verify(staged) }, false},
		{"the new key is already trusted", func() error { return verify(activated) }, false},
		{"activated set is accepted (signed with the new key)", func() error { return apply(activated) }, false},
		{"actions signed with the new key are accepted", func() error { return verify(activated) }, false},
		{"actions signed with the old key are rejected", func() error { return verify(initial) }, true},
		{"a set signed with the old key is no longer accepted", func() error { return apply(initial) }, true},
	}
	for _, st := range steps {
		if err := st.run(); (err != nil) != st.wantErr {
			t.Fatalf("%s: err = %v, wantErr %v", st.name, err, st.wantErr)
		}
	}
}

func TestSignerKeys(t *testing.T) {
	a, n := seed(t), seed(t)
	tests := []struct {
		name     string
		rec      keyRecord
		wantKeys int
		wantNext bool
		wantErr  bool
	}{
		{"active only", keyRecord{Active: a}, 1, false, false},
		{"active and staged", keyRecord{Active: a, Next: n}, 2, true, false},
		{"invalid active seed", keyRecord{Active: []byte("short")}, 0, false, true},
		{"invalid staged seed", keyRecord{Active: a, Next: []byte("short")}, 0, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Signer{}
			err := s.set(tt.rec)
			if (err != nil) != tt.wantErr {
				t.Fatalf("set: %v", err)
			}
			if err != nil {
				return
			}
			keys := s.PublicKeys()
			active, next := s.KeyIDs()
			if len(keys) != tt.wantKeys || keys[0].GetKeyId() != active || (next != "") != tt.wantNext {
				t.Fatalf("keys %v active %q next %q", keys, active, next)
			}
			set, err := s.SignKeySet("agent", time.Now())
			if err != nil || set.GetKeyId() != active {
				t.Fatalf("key set signed by %q, want the active key %q (%v)", set.GetKeyId(), active, err)
			}
		})
	}
}
