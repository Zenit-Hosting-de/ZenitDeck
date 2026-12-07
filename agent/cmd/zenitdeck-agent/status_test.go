package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conn"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/testpki"
)

// enrolledState writes an identity whose certificate is valid from notBefore
// for validity, plus one outbox entry, and returns the state directory.
func enrolledState(t *testing.T, ca *testpki.CA, notBefore time.Time, validity time.Duration) string {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	store, err := identity.NewStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	key, err := store.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := store.SaveCertificate(ca.Issue(t, key.Public(), "agent-1", notBefore, validity)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveIdentity(identity.Identity{AgentID: "agent-1",
		SigningKeys:         []identity.SigningKey{{KeyID: "k1", PublicKey: pub}, {KeyID: "k2", PublicKey: pub}},
		SigningKeysIssuedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(stateDir, conn.OutboxDir)
	if err := os.MkdirAll(filepath.Join(outbox, "quarantine"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outbox, "00000000000000000001-a.pb"), make([]byte, 42), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outbox, "quarantine", "00000000000000000000-b.pb"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

func TestStatus(t *testing.T) {
	ca := testpki.NewCA(t, "ZenitDeck Internal CA")
	now := time.Now()
	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://deck.example.org", AgentEndpoint: "deck.example.org:8443", CAFingerprint: ca.Fingerprint()}
	cfg.Policy.Files = config.FilesPolicy{Enabled: true, AllowedRoots: []string{"/srv"}}
	cfg.Policy.Terminal = false
	cfgPath := filepath.Join(t.TempDir(), "agent.json")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	valid := enrolledState(t, ca, now.Add(-time.Hour), 90*24*time.Hour)
	dueSoon := enrolledState(t, ca, now.Add(-80*24*time.Hour), 90*24*time.Hour)
	expired := enrolledState(t, ca, now.Add(-48*time.Hour), 24*time.Hour)
	missing := filepath.Join(t.TempDir(), "missing")

	tests := []struct {
		name        string
		args        []string
		wantErr     bool
		wantOut     []string
		check       func(t *testing.T, r statusReport)
		wantNoState string
	}{
		{name: "healthy text", args: []string{"--config", cfgPath, "--state-dir", valid},
			wantOut: []string{"agent_id:        agent-1", "endpoint:        deck.example.org:8443", "ca_fingerprint:  " + ca.Fingerprint(),
				"cert_expired:    false", "signing_keys:    k1, k2", "signing_keys_issued_at: 2026-01-02T03:04:05Z",
				"outbox:          1 entries, 42 bytes, 1 quarantined", "(due: false)"}},
		{name: "healthy json", args: []string{"--json", "--config", cfgPath, "--state-dir", valid},
			check: func(t *testing.T, r statusReport) {
				if r.AgentID != "agent-1" || r.Certificate == nil || r.Certificate.Expired || r.Certificate.RenewalDue ||
					r.Certificate.Serial == "" || len(r.Problems) != 0 || r.Outbox != (conn.OutboxStats{Entries: 1, Bytes: 42, Quarantined: 1}) {
					t.Fatalf("report %+v", r)
				}
				// The policy disables the terminal and restricts the file roots.
				if got := strings.Join(r.Capabilities, ","); got != "files,firewall,packages,users,kubernetes,services,system,containers,gameservers,backups" {
					t.Fatalf("capabilities %s", got)
				}
				if len(r.FileRoots) != 1 || r.FileRoots[0] != "/srv" {
					t.Fatalf("file roots %v", r.FileRoots)
				}
			}},
		{name: "renewal due", args: []string{"--json", "--config", cfgPath, "--state-dir", dueSoon},
			check: func(t *testing.T, r statusReport) {
				if r.Certificate == nil || !r.Certificate.RenewalDue || r.Certificate.Expired {
					t.Fatalf("certificate %+v", r.Certificate)
				}
			}},
		{name: "expired certificate fails", args: []string{"--config", cfgPath, "--state-dir", expired}, wantErr: true,
			wantOut: []string{"cert_expired:    true", "problem:         client certificate expired"}},
		{name: "not enrolled fails without creating state", args: []string{"--json", "--config", cfgPath, "--state-dir", missing}, wantErr: true,
			wantNoState: missing,
			check: func(t *testing.T, r statusReport) {
				if r.AgentID != "" || r.Certificate != nil || len(r.Problems) != 2 || !strings.Contains(r.Problems[0], "not enrolled") {
					t.Fatalf("report %+v", r)
				}
			}},
		{name: "missing config shows defaults", args: []string{"--config", filepath.Join(t.TempDir(), "none.json"), "--state-dir", valid},
			wantOut: []string{"endpoint:        -", "agent_id:        agent-1"}},
		{name: "unexpected argument", args: []string{"extra"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := run(t.Context(), append([]string{"status"}, tt.args...), &out, io.Discard)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v\n%s", err, tt.wantErr, out.String())
			}
			if err != nil && len(tt.wantOut)+btoi(tt.check != nil) > 0 && !errors.Is(err, errUnhealthy) {
				t.Fatalf("err = %v, want errUnhealthy", err)
			}
			for _, w := range tt.wantOut {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output does not contain %q:\n%s", w, out.String())
				}
			}
			if tt.check != nil {
				var r statusReport
				if err := json.Unmarshal(out.Bytes(), &r); err != nil {
					t.Fatalf("json: %v\n%s", err, out.String())
				}
				tt.check(t, r)
			}
			if tt.wantNoState != "" {
				if _, err := os.Stat(tt.wantNoState); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("status created the state directory")
				}
			}
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
