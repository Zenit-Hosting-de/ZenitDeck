package keystore

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	// legacySigningKeyName held the single signing key seed of earlier
	// versions. It is migrated into signingKeysName on first start and
	// removed when a rotated key is activated.
	legacySigningKeyName = "action-signing-key-v1"
	// signingKeysName holds the keyRecord (active and staged key).
	signingKeysName = "action-signing-keys"
)

// Rotation errors.
var (
	ErrAlreadyStaged = errors.New("a next signing key is already staged")
	ErrNotStaged     = errors.New("no next signing key staged (run \"keys rotate --stage\" first)")
	ErrConfirmation  = errors.New("confirmation does not match the staged key id")
	ErrStagedTooNew  = errors.New("the staged key has not been distributed long enough")
)

// keyRecord is the sealed content of signingKeysName.
type keyRecord struct {
	Active   []byte    `json:"active"`
	Next     []byte    `json:"next,omitempty"`
	StagedAt time.Time `json:"staged_at,omitzero"`
}

func (r *keyRecord) clear() {
	clear(r.Active)
	clear(r.Next)
}

type signingKey struct {
	priv ed25519.PrivateKey
	id   string
}

func (k *signingKey) clear() {
	if k != nil {
		clear(k.priv)
	}
}

func newSigningKey(seed []byte) (*signingKey, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid signing key seed")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return &signingKey{priv: priv, id: KeyID(priv.Public().(ed25519.PublicKey))}, nil
}

// KeyID derives the key id of a public key (first 8 bytes of its SHA-256, hex).
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

func (k *signingKey) public() *agentv1.SigningKey {
	return &agentv1.SigningKey{KeyId: k.id, PublicKey: k.priv.Public().(ed25519.PublicKey)}
}

// Signer signs actions sent to agents. It holds the active key and, during a
// rotation (SECURITY.md 4.2), the staged next key. Actions and key sets are
// always signed with the active key; key sets list both keys so that agents
// learn the next key over the channel they already trust.
type Signer struct {
	mu       sync.RWMutex
	active   *signingKey
	next     *signingKey
	stagedAt time.Time
}

// LoadSigner loads the signing keys (creating the first key when missing).
func LoadSigner(ctx context.Context, s *Store) (*Signer, error) {
	rec, err := s.loadKeyRecord(ctx)
	if err != nil {
		return nil, err
	}
	defer rec.clear()
	sg := &Signer{}
	if _, err := sg.set(rec); err != nil {
		return nil, err
	}
	return sg, nil
}

// NewSigner wraps an existing key (no staged key).
func NewSigner(priv ed25519.PrivateKey) *Signer {
	if len(priv) != ed25519.PrivateKeySize {
		return &Signer{}
	}
	cloned := append(ed25519.PrivateKey(nil), priv...)
	return &Signer{active: &signingKey{priv: cloned, id: KeyID(cloned.Public().(ed25519.PublicKey))}}
}

func (s *Signer) set(rec keyRecord) (bool, error) {
	active, err := newSigningKey(rec.Active)
	if err != nil {
		return false, fmt.Errorf("active signing key: %w", err)
	}
	var next *signingKey
	if len(rec.Next) > 0 {
		if next, err = newSigningKey(rec.Next); err != nil {
			active.clear()
			return false, fmt.Errorf("next signing key: %w", err)
		}
		if next.id == active.id {
			active.clear()
			next.clear()
			return false, errors.New("staged signing key must differ from active key")
		}
	}
	s.mu.Lock()
	oldActive, oldNext := s.active, s.next
	var a1, n1, n2 string
	if oldActive != nil {
		a1 = oldActive.id
	}
	if oldNext != nil {
		n1 = oldNext.id
	}
	if next != nil {
		n2 = next.id
	}
	changed := a1 != active.id || n1 != n2
	s.active, s.next, s.stagedAt = active, next, rec.StagedAt
	oldActive.clear()
	oldNext.clear()
	s.mu.Unlock()
	return changed, nil
}

// Reload reads the keys from the store and reports whether the key ids
// changed (then connected agents need a new key set).
func (s *Signer) Reload(ctx context.Context, st *Store) (bool, error) {
	rec, err := st.loadKeyRecord(ctx)
	if err != nil {
		return false, err
	}
	defer rec.clear()
	return s.set(rec)
}

// KeyIDs returns the ids of the active and the staged key ("" when none).
func (s *Signer) KeyIDs() (active, next string) {
	if s == nil {
		return "", ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.active != nil {
		active = s.active.id
	}
	if s.next != nil {
		next = s.next.id
	}
	return active, next
}

// PublicKeys returns the keys agents must trust: the active and, during a
// rotation, the staged key.
func (s *Signer) PublicKeys() []*agentv1.SigningKey {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.publicKeysLocked()
}

func (s *Signer) publicKeysLocked() []*agentv1.SigningKey {
	if s.active == nil {
		return nil
	}
	keys := []*agentv1.SigningKey{s.active.public()}
	if s.next != nil {
		keys = append(keys, s.next.public())
	}
	return keys
}

// Sign signs an action envelope with the active key.
func (s *Signer) Sign(env *agentv1.ActionEnvelope) (*agentv1.SignedAction, error) {
	if s == nil {
		return nil, errors.New("signer has no active key")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.active == nil {
		return nil, errors.New("signer has no active key")
	}
	return security.SignAction(s.active.priv, s.active.id, env)
}

// SignKeySet signs the current public keys for one agent with the active key.
// Agents only accept a key set signed by a key they already trust
// (SECURITY.md 4.2), so a party that controls only the TLS channel cannot
// install its own signing key.
func (s *Signer) SignKeySet(agentID string, issuedAt time.Time) (*agentv1.SignedKeySet, error) {
	if s == nil {
		return nil, errors.New("signer has no active key")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.active == nil {
		return nil, errors.New("signer has no active key")
	}
	return security.SignKeySet(s.active.priv, s.active.id, &agentv1.SigningKeySet{
		AgentId:  agentID,
		IssuedAt: timestamppb.New(issuedAt),
		Keys:     s.publicKeysLocked(),
	})
}

// loadKeyRecord reads the signing key record, migrating the single key of
// earlier versions (or creating a first key) when it does not exist yet.
func (s *Store) loadKeyRecord(ctx context.Context) (keyRecord, error) {
	var rec keyRecord
	data, err := s.get(ctx, signingKeysName)
	if errors.Is(err, pgx.ErrNoRows) {
		seed, err := s.GetOrCreate(ctx, legacySigningKeyName, newSeed)
		if err != nil {
			return rec, err
		}
		defer clear(seed)
		data, err = s.GetOrCreate(ctx, signingKeysName, func() ([]byte, error) {
			return json.Marshal(keyRecord{Active: seed})
		})
		if err != nil {
			return rec, err
		}
	} else if err != nil {
		return rec, err
	}
	defer clear(data)
	if err := json.Unmarshal(data, &rec); err != nil {
		rec.clear()
		return keyRecord{}, fmt.Errorf("decode signing keys: %w", err)
	}
	return rec, nil
}

func newSeed() ([]byte, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		clear(seed)
		return nil, err
	}
	return seed, nil
}

// Rotation is the outcome of a rotation step.
type Rotation struct {
	ActiveKeyID string
	NextKeyID   string
	// PreviousKeyID is the key replaced by Activate.
	PreviousKeyID string
	StagedAt      time.Time
}

// lockSigningKeys serializes rotation steps (concurrent CLI invocations).
func lockSigningKeys(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('zenitdeck.action-signing-keys'))")
	return err
}

// StageSigningKey creates the next signing key inside tx. Until it is
// activated, key sets list it next to the active key (signed with the active
// key), so connected agents learn to trust it.
func (s *Store) StageSigningKey(ctx context.Context, tx pgx.Tx, now time.Time) (Rotation, error) {
	if err := lockSigningKeys(ctx, tx); err != nil {
		return Rotation{}, err
	}
	st := s.WithTx(tx)
	rec, err := st.loadKeyRecord(ctx)
	if err != nil {
		return Rotation{}, err
	}
	defer rec.clear()
	active, err := newSigningKey(rec.Active)
	if err != nil {
		return Rotation{}, err
	}
	defer active.clear()
	if len(rec.Next) > 0 {
		next, _ := newSigningKey(rec.Next)
		id := ""
		if next != nil {
			id = next.id
			next.clear()
		}
		return Rotation{}, fmt.Errorf("%w (%s)", ErrAlreadyStaged, id)
	}
	if rec.Next, err = newSeed(); err != nil {
		return Rotation{}, err
	}
	rec.StagedAt = now.UTC()
	next, err := newSigningKey(rec.Next)
	if err != nil {
		return Rotation{}, err
	}
	defer next.clear()
	if next.id == active.id {
		return Rotation{}, errors.New("staged signing key must differ from active key")
	}
	if err := st.putKeyRecord(ctx, rec); err != nil {
		return Rotation{}, err
	}
	return Rotation{ActiveKeyID: active.id, NextKeyID: next.id, StagedAt: rec.StagedAt}, nil
}

// ActivateSigningKey makes the staged key the active one inside tx. confirm
// must equal the staged key id; the key must have been staged at least minAge
// before now (so that the panel distributed it to connected agents). The old
// key is removed: key sets signed with the new key no longer list it.
func (s *Store) ActivateSigningKey(ctx context.Context, tx pgx.Tx, confirm string, now time.Time, minAge time.Duration) (Rotation, error) {
	if err := lockSigningKeys(ctx, tx); err != nil {
		return Rotation{}, err
	}
	st := s.WithTx(tx)
	rec, err := st.loadKeyRecord(ctx)
	if err != nil {
		return Rotation{}, err
	}
	defer rec.clear()
	if len(rec.Next) == 0 {
		return Rotation{}, ErrNotStaged
	}
	old, err := newSigningKey(rec.Active)
	if err != nil {
		return Rotation{}, err
	}
	defer old.clear()
	next, err := newSigningKey(rec.Next)
	if err != nil {
		return Rotation{}, err
	}
	defer next.clear()
	if next.id == old.id {
		return Rotation{}, errors.New("staged signing key must differ from active key")
	}
	if confirm != next.id {
		return Rotation{}, fmt.Errorf("%w (staged key id %s)", ErrConfirmation, next.id)
	}
	if rec.StagedAt.IsZero() {
		return Rotation{}, fmt.Errorf("%w: missing staged_at timestamp", ErrStagedTooNew)
	}
	if age := now.Sub(rec.StagedAt); age < minAge {
		return Rotation{}, fmt.Errorf("%w: staged %s ago, wait until %s", ErrStagedTooNew, age.Round(time.Second), rec.StagedAt.Add(minAge).Format(time.RFC3339))
	}
	if err := st.putKeyRecord(ctx, keyRecord{Active: rec.Next}); err != nil {
		return Rotation{}, err
	}
	// The seed of the first key may still be stored under its old name.
	if _, err := st.q.DeletePanelSecret(ctx, legacySigningKeyName); err != nil {
		return Rotation{}, err
	}
	return Rotation{ActiveKeyID: next.id, PreviousKeyID: old.id, StagedAt: rec.StagedAt}, nil
}

func (s *Store) putKeyRecord(ctx context.Context, rec keyRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	defer clear(data)
	sealed, err := s.sealer.Seal(data, aad(signingKeysName))
	if err != nil {
		return err
	}
	return s.q.UpsertPanelSecret(ctx, sqlc.UpsertPanelSecretParams{Name: signingKeysName, Ciphertext: sealed})
}
