package keystore

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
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
	if _, err := s.set(rec); err != nil {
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
		{"identical active and staged", keyRecord{Active: a, Next: a}, 0, false, true},
		{"invalid active seed", keyRecord{Active: []byte("short")}, 0, false, true},
		{"invalid staged seed", keyRecord{Active: a, Next: []byte("short")}, 0, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Signer{}
			_, err := s.set(tt.rec)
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

func TestSignerClonesCallerKeyAndZeroizesRetired(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	origPriv := bytes.Clone(priv)
	s := NewSigner(priv)
	oldPrivRef := s.active.priv

	nextSeed := seed(t)
	nextSeedCopy := bytes.Clone(nextSeed)
	changed, err := s.set(keyRecord{Active: nextSeed})
	if err != nil || !changed {
		t.Fatalf("set changed=%v err=%v", changed, err)
	}
	if !bytes.Equal(priv, origPriv) {
		t.Fatal("NewSigner/set mutated caller private key")
	}
	if !bytes.Equal(nextSeed, nextSeedCopy) {
		t.Fatal("set mutated caller seed slice")
	}
	for _, b := range oldPrivRef {
		if b != 0 {
			t.Fatal("retired active private key was not zeroized")
		}
	}
	changed, err = s.set(keyRecord{Active: nextSeed})
	if err != nil || changed {
		t.Fatalf("reloading same active key: changed=%v err=%v", changed, err)
	}
	// Failed set must preserve existing active key.
	activeID, _ := s.KeyIDs()
	if _, err := s.set(keyRecord{Active: nextSeed, Next: []byte("short")}); err == nil {
		t.Fatal("expected invalid staged seed error")
	}
	if gotID, _ := s.KeyIDs(); gotID != activeID {
		t.Fatalf("active key changed on failed set: %q != %q", gotID, activeID)
	}
}

func TestSignerNilAndEmpty(t *testing.T) {
	var nilSigner *Signer
	for _, s := range []*Signer{nilSigner, {}, NewSigner([]byte("bad"))} {
		if a, n := s.KeyIDs(); a != "" || n != "" {
			t.Fatalf("KeyIDs = %q, %q", a, n)
		}
		if s.PublicKeys() != nil {
			t.Fatal("expected nil PublicKeys")
		}
		if _, err := s.Sign(ping(uuid.NewString())); err == nil {
			t.Fatal("expected Sign error")
		}
		if _, err := s.SignKeySet("agent", time.Now()); err == nil {
			t.Fatal("expected SignKeySet error")
		}
		if _, err := s.SignTunnelHeader(&clusteragentv1.TunnelHeader{}); err == nil {
			t.Fatal("expected SignTunnelHeader error")
		}
	}
}

func TestSignerConcurrentSignAndRotate(t *testing.T) {
	seeds := [][]byte{seed(t), seed(t), seed(t)}
	s := signerFor(t, keyRecord{Active: seeds[0]})
	agentID := uuid.NewString()

	var wg sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					if _, err := s.Sign(ping(agentID)); err != nil {
						t.Errorf("Sign: %v", err)
						return
					}
					if _, err := s.SignKeySet(agentID, time.Now()); err != nil {
						t.Errorf("SignKeySet: %v", err)
						return
					}
					if _, err := s.SignTunnelHeader(&clusteragentv1.TunnelHeader{}); err != nil {
						t.Errorf("SignTunnelHeader: %v", err)
						return
					}
					_, _ = s.KeyIDs()
					_ = s.PublicKeys()
				}
			}
		}()
	}
	for i := range 40 {
		rec := keyRecord{Active: seeds[i%len(seeds)]}
		if i%2 == 0 {
			rec.Next = seeds[(i+1)%len(seeds)]
			rec.StagedAt = time.Now()
		}
		if _, err := s.set(rec); err != nil {
			close(done)
			wg.Wait()
			t.Fatalf("set: %v", err)
		}
	}
	close(done)
	wg.Wait()
}

type fakeSecretDB struct {
	mu   sync.Mutex
	rows map[string][]byte
}

func newFakeSecretDB() *fakeSecretDB {
	return &fakeSecretDB{rows: map[string][]byte{}}
}

func (db *fakeSecretDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	switch {
	case bytes.Contains([]byte(sql), []byte("pg_advisory_xact_lock")):
		return pgconn.NewCommandTag("SELECT 1"), nil
	case bytes.Contains([]byte(sql), []byte("ON CONFLICT (name) DO NOTHING")):
		name, ct := args[0].(string), args[1].([]byte)
		if _, exists := db.rows[name]; exists {
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		}
		db.rows[name] = bytes.Clone(ct)
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case bytes.Contains([]byte(sql), []byte("ON CONFLICT (name) DO UPDATE")):
		name, ct := args[0].(string), args[1].([]byte)
		db.rows[name] = bytes.Clone(ct)
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case bytes.Contains([]byte(sql), []byte("DELETE FROM panel_secrets")):
		name := args[0].(string)
		if _, exists := db.rows[name]; exists {
			delete(db.rows, name)
			return pgconn.NewCommandTag("DELETE 1"), nil
		}
		return pgconn.NewCommandTag("DELETE 0"), nil
	default:
		return pgconn.CommandTag{}, errors.New("unexpected SQL: " + sql)
	}
}

func (db *fakeSecretDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}

func (db *fakeSecretDB) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	db.mu.Lock()
	defer db.mu.Unlock()
	ct, ok := db.rows[args[0].(string)]
	if !ok {
		return fakeRow{err: pgx.ErrNoRows}
	}
	return fakeRow{val: bytes.Clone(ct)}
}

type fakeRow struct {
	val []byte
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*(dest[0].(*[]byte)) = r.val
	return nil
}

type fakeTx struct {
	pgx.Tx
	db *fakeSecretDB
}

func (tx fakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return tx.db.Exec(ctx, sql, args...)
}

func (tx fakeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return tx.db.Query(ctx, sql, args...)
}

func (tx fakeTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return tx.db.QueryRow(ctx, sql, args...)
}

func newTestStore(t *testing.T) (*Store, fakeTx) {
	t.Helper()
	ks, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.ParseKEK(ks)
	if err != nil {
		t.Fatal(err)
	}
	db := newFakeSecretDB()
	return New(sqlc.New(db), crypto.NewSealer(kek)), fakeTx{db: db}
}

func TestStoreGetOrCreateClearsPlainBuffer(t *testing.T) {
	st, _ := newTestStore(t)
	var generated []byte
	got, err := st.GetOrCreate(context.Background(), "test-secret", func() ([]byte, error) {
		generated = []byte("top-secret-material")
		return generated, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "top-secret-material" {
		t.Fatalf("got %q", got)
	}
	for _, b := range generated {
		if b != 0 {
			t.Fatal("GetOrCreate did not clear generated plaintext buffer")
		}
	}
}

func TestStoreRotationEdgeCases(t *testing.T) {
	ctx := context.Background()
	st, tx := newTestStore(t)

	sg, err := LoadSigner(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	initialID, initialNext := sg.KeyIDs()
	if initialID == "" || initialNext != "" {
		t.Fatalf("initial = %q, %q", initialID, initialNext)
	}

	// Activate before staging fails.
	if _, err := st.ActivateSigningKey(ctx, tx, "anything", time.Now(), time.Minute); !errors.Is(err, ErrNotStaged) {
		t.Fatalf("expected ErrNotStaged, got %v", err)
	}

	// Stage succeeds; second stage fails with ErrAlreadyStaged.
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	rot, err := st.StageSigningKey(ctx, tx, t0)
	if err != nil {
		t.Fatal(err)
	}
	if rot.ActiveKeyID != initialID || rot.NextKeyID == "" || rot.NextKeyID == initialID {
		t.Fatalf("unexpected stage rotation: %+v", rot)
	}
	if _, err := st.StageSigningKey(ctx, tx, t0.Add(time.Minute)); !errors.Is(err, ErrAlreadyStaged) {
		t.Fatalf("expected ErrAlreadyStaged, got %v", err)
	}

	// Reload picks up staged key.
	changed, err := sg.Reload(ctx, st)
	if err != nil || !changed {
		t.Fatalf("Reload: changed=%v err=%v", changed, err)
	}
	if a, n := sg.KeyIDs(); a != initialID || n != rot.NextKeyID {
		t.Fatalf("after Reload: %q, %q", a, n)
	}

	// Wrong confirmation and too-new activation fail.
	if _, err := st.ActivateSigningKey(ctx, tx, "wrong", t0.Add(time.Hour), time.Minute); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("expected ErrConfirmation, got %v", err)
	}
	if _, err := st.ActivateSigningKey(ctx, tx, rot.NextKeyID, t0.Add(30*time.Second), time.Minute); !errors.Is(err, ErrStagedTooNew) {
		t.Fatalf("expected ErrStagedTooNew, got %v", err)
	}

	// Zero staged_at must not bypass minAge.
	rec, err := st.loadKeyRecord(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.StagedAt = time.Time{}
	if err := st.putKeyRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	rec.clear()
	if _, err := st.ActivateSigningKey(ctx, tx, rot.NextKeyID, t0.Add(365*24*time.Hour), time.Minute); !errors.Is(err, ErrStagedTooNew) {
		t.Fatalf("expected missing staged_at to fail with ErrStagedTooNew, got %v", err)
	}

	// Restore valid staged_at and activate.
	rec, err = st.loadKeyRecord(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.StagedAt = t0
	if err := st.putKeyRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	rec.clear()
	act, err := st.ActivateSigningKey(ctx, tx, rot.NextKeyID, t0.Add(2*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if act.ActiveKeyID != rot.NextKeyID || act.PreviousKeyID != initialID {
		t.Fatalf("unexpected activate rotation: %+v", act)
	}
	// Legacy key must be removed.
	if _, err := st.get(ctx, legacySigningKeyName); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("expected legacy key deleted, got %v", err)
	}

	// Corrupt JSON decode fails cleanly.
	corruptCT, err := st.sealer.Seal([]byte("{not-json"), aad(signingKeysName))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.q.UpsertPanelSecret(ctx, sqlc.UpsertPanelSecretParams{Name: signingKeysName, Ciphertext: corruptCT}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.loadKeyRecord(ctx); err == nil {
		t.Fatal("expected corrupt signing key JSON error")
	}
}
