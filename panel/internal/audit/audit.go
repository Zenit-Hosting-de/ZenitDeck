// Package audit writes the append-only, hash-chained audit log.
package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Result values.
const (
	ResultOK     = "ok"
	ResultError  = "error"
	ResultDenied = "denied"
)

// Entry is a single audit record.
type Entry struct {
	Time        time.Time
	ActorUserID uuid.NullUUID
	Actor       string // username, "system", "agent:<id>" or "anonymous"
	IP          string
	Action      string // e.g. "server.delete"
	TargetKind  string
	TargetID    string
	Details     map[string]any // must not contain secrets
	Result      string
	Error       string
}

// Logger writes audit entries.
type Logger struct {
	pool *pgxpool.Pool
	log  *slog.Logger
}

// New returns an audit logger.
func New(pool *pgxpool.Pool, log *slog.Logger) *Logger {
	return &Logger{pool: pool, log: log}
}

var genesis = make([]byte, sha256.Size)

// Write appends an entry in its own transaction. Failures are logged and returned;
// callers performing security relevant actions should treat a failure as fatal for
// the request (or use WriteTx to commit the entry atomically with the change).
func (l *Logger) Write(ctx context.Context, e Entry) error {
	err := pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error { return l.append(ctx, tx, e) })
	if err != nil {
		l.log.Error("audit write failed", "action", e.Action, "err", err)
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}

// WriteTx appends an entry inside the caller's transaction, so the audited change
// and its audit record are committed (or rolled back) together. The audit chain
// lock is held until tx ends; keep such transactions short.
func (l *Logger) WriteTx(ctx context.Context, tx pgx.Tx, e Entry) error {
	if err := l.append(ctx, tx, e); err != nil {
		l.log.Error("audit write failed", "action", e.Action, "err", err)
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}

func (l *Logger) append(ctx context.Context, tx pgx.Tx, e Entry) error {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	e.Time = e.Time.UTC().Truncate(time.Microsecond) // Postgres precision, keeps the hash reproducible
	if e.Result == "" {
		e.Result = ResultOK
	}
	details, err := json.Marshal(nonNil(e.Details))
	if err != nil {
		return fmt.Errorf("audit details: %w", err)
	}
	q := sqlc.New(tx)
	if err := q.LockAuditChain(ctx); err != nil {
		return err
	}
	prev, err := q.LastAuditHash(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		prev = genesis
	} else if err != nil {
		return err
	}
	hash := Hash(prev, e, details)
	_, err = q.InsertAudit(ctx, sqlc.InsertAuditParams{
		Ts: e.Time, ActorUserID: e.ActorUserID, Actor: e.Actor, Ip: e.IP, Action: e.Action,
		TargetKind: e.TargetKind, TargetID: e.TargetID, Details: details, Result: e.Result,
		Error: e.Error, PrevHash: prev, Hash: hash,
	})
	return err
}

// Hash computes the chain hash of an entry. details must be the exact JSON stored.
func Hash(prev []byte, e Entry, details []byte) []byte {
	h := sha256.New()
	h.Write(prev)
	canon, _ := json.Marshal([]any{
		e.Time.UTC().Format(time.RFC3339Nano), e.ActorUserID.UUID.String(), e.ActorUserID.Valid, e.Actor, e.IP,
		e.Action, e.TargetKind, e.TargetID, json.RawMessage(compact(details)), e.Result, e.Error,
	})
	h.Write(canon)
	return h.Sum(nil)
}

// Verify walks the whole chain and returns the id of the first broken entry, or 0.
func (l *Logger) Verify(ctx context.Context) (int64, error) {
	rows, err := sqlc.New(l.pool).ListAuditChain(ctx)
	if err != nil {
		return 0, err
	}
	prev := genesis
	for _, r := range rows {
		e := Entry{Time: r.Ts, ActorUserID: r.ActorUserID, Actor: r.Actor, IP: r.Ip, Action: r.Action,
			TargetKind: r.TargetKind, TargetID: r.TargetID, Result: r.Result, Error: r.Error}
		if !bytes.Equal(r.PrevHash, prev) || !bytes.Equal(Hash(prev, e, r.Details), r.Hash) {
			return r.ID, nil
		}
		prev = r.Hash
	}
	return 0, nil
}

// compact normalizes JSON so that jsonb re-serialization by Postgres does not break hashes.
func compact(b []byte) []byte {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return b
	}
	out, _ := json.Marshal(v) // encoding/json sorts map keys
	return out
}

func nonNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
