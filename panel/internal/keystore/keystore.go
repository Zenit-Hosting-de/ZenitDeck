// Package keystore persists encrypted panel key material (CA, signing keys) in Postgres.
package keystore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Store reads and writes sealed secrets.
type Store struct {
	q      *sqlc.Queries
	sealer *crypto.Sealer
}

// New returns a store.
func New(q *sqlc.Queries, sealer *crypto.Sealer) *Store {
	return &Store{q: q, sealer: sealer}
}

// WithTx returns a store whose queries run in tx.
func (s *Store) WithTx(tx pgx.Tx) *Store {
	return &Store{q: s.q.WithTx(tx), sealer: s.sealer}
}

func aad(name string) []byte { return []byte("panel_secrets:" + name) }

// GetOrCreate returns the secret called name, creating it with generate when missing.
// Concurrent callers converge on the value written first.
func (s *Store) GetOrCreate(ctx context.Context, name string, generate func() ([]byte, error)) ([]byte, error) {
	if v, err := s.get(ctx, name); err == nil {
		return v, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	plain, err := generate()
	if err != nil {
		return nil, fmt.Errorf("generate %s: %w", name, err)
	}
	defer clear(plain)
	sealed, err := s.sealer.Seal(plain, aad(name))
	if err != nil {
		return nil, err
	}
	if _, err := s.q.InsertPanelSecret(ctx, sqlc.InsertPanelSecretParams{Name: name, Ciphertext: sealed}); err != nil {
		return nil, fmt.Errorf("store %s: %w", name, err)
	}
	return s.get(ctx, name)
}

func (s *Store) get(ctx context.Context, name string) ([]byte, error) {
	ct, err := s.q.GetPanelSecret(ctx, name)
	if err != nil {
		return nil, err
	}
	pt, err := s.sealer.Open(ct, aad(name))
	if err != nil {
		return nil, fmt.Errorf("decrypt %s (wrong master key?): %w", name, err)
	}
	return pt, nil
}
