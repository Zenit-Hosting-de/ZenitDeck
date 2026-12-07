package streams

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

func TestAuthorize(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer := keystore.NewSigner(priv)
	verifier, err := security.NewVerifier(signer.PublicKeys())
	if err != nil {
		t.Fatal(err)
	}
	agent := uuid.New()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	follow := func(e *agentv1.ActionEnvelope) {
		e.Action = &agentv1.ActionEnvelope_JournalFollow{JournalFollow: &agentv1.JournalFollow{Unit: "nginx.service"}}
	}
	tests := []struct {
		name    string
		a       Authorization
		wantErr bool
		wantTTL time.Duration
	}{
		{name: "ok", a: Authorization{AgentID: agent, RequestedBy: "alice", AuditID: "a1", TTL: 30 * time.Second, Set: follow}, wantTTL: 30 * time.Second},
		{name: "ttl capped", a: Authorization{AgentID: agent, TTL: time.Hour, Set: follow}, wantTTL: MaxAuthorizationTTL},
		{name: "ttl default", a: Authorization{AgentID: agent, Set: follow}, wantTTL: MaxAuthorizationTTL},
		{name: "no agent", a: Authorization{Set: follow}, wantErr: true},
		{name: "no setter", a: Authorization{AgentID: agent}, wantErr: true},
		{name: "setter sets nothing", a: Authorization{AgentID: agent, Set: func(*agentv1.ActionEnvelope) {}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sa, id, err := Authorize(signer, tt.a, now)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			env, err := verifier.Verify(sa)
			if err != nil {
				t.Fatal(err)
			}
			if env.GetActionId() != id || env.GetAgentId() != agent.String() || len(env.GetNonce()) != 16 {
				t.Fatalf("envelope %v", env)
			}
			if got := env.GetExpiresAt().AsTime().Sub(env.GetIssuedAt().AsTime()); got != tt.wantTTL {
				t.Fatalf("ttl = %v, want %v", got, tt.wantTTL)
			}
			if env.GetJournalFollow().GetUnit() != "nginx.service" || env.GetRequestedBy() != tt.a.RequestedBy {
				t.Fatalf("envelope %v", env)
			}
		})
	}
}
