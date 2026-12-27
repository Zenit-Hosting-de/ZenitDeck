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
	"math/big"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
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

// Length limits applied to every entry before it is hashed and stored. The
// strings may come from clients or agents (usernames, hostnames, agent
// errors); they are also made valid UTF-8 without NUL (textutil.Clean), which
// PostgreSQL text and jsonb columns require.
const (
	MaxFieldLen       = 256  // actor, ip, action, target kind and id
	MaxErrorLen       = 1024 // error
	MaxDetailValueLen = 1024 // every string inside details
)

// DetailViaAPIToken is the details key that names the API token (id) of a
// token-authenticated request. Write and WriteTx add it to every entry
// written with a context marked by WithAPIToken (docs/SECURITY.md 4.5).
const DetailViaAPIToken = "via_api_token"

type apiTokenKey struct{}

// WithAPIToken marks ctx as authenticated with the API token tokenID; every
// audit entry written with ctx records it (DetailViaAPIToken).
func WithAPIToken(ctx context.Context, tokenID string) context.Context {
	return context.WithValue(ctx, apiTokenKey{}, tokenID)
}

// withAPIToken returns e with DetailViaAPIToken set from ctx. The caller's
// details map is not modified.
func withAPIToken(ctx context.Context, e Entry) Entry {
	id, ok := ctx.Value(apiTokenKey{}).(string)
	if !ok || id == "" {
		return e
	}
	if _, set := e.Details[DetailViaAPIToken]; set {
		return e
	}
	d := make(map[string]any, len(e.Details)+1)
	for k, v := range e.Details {
		d[k] = v
	}
	d[DetailViaAPIToken] = id
	e.Details = d
	return e
}

// DetailAuditID is the details key that carries the audit id sent to an agent
// in ActionEnvelope.audit_id (see NewActionID).
const DetailAuditID = "audit_id"

// NewActionID returns a fresh audit id for an action sent to an agent. It is
// allocated before the action is signed (ActionEnvelope.audit_id, logged by
// the agent in its local action log) and stored in the details of the audit
// entry written for the action (DetailAuditID), so both logs can be joined
// (SECURITY.md 4.9).
func NewActionID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

// FailureCounter counts failed audit writes (implemented by a Prometheus counter).
type FailureCounter interface {
	Inc()
}

// Logger writes audit entries.
type Logger struct {
	pool     *pgxpool.Pool
	log      *slog.Logger
	failures atomic.Pointer[FailureCounter]
}

// New returns an audit logger.
func New(pool *pgxpool.Pool, log *slog.Logger) *Logger {
	return &Logger{pool: pool, log: log}
}

// CountFailures makes the logger increment c for every failed Write or
// WriteTx (zenitdeck_audit_write_failures_total). Passing nil disables
// counting.
func (l *Logger) CountFailures(c FailureCounter) {
	if c == nil {
		l.failures.Store(nil)
		return
	}
	l.failures.Store(&c)
}

func (l *Logger) failed(e Entry, err error) error {
	if c := l.failures.Load(); c != nil && *c != nil {
		(*c).Inc()
	}
	l.log.Error("audit write failed", "action", e.Action, "err", err)
	return fmt.Errorf("audit: %w", err)
}

var genesis = make([]byte, sha256.Size)

// Write appends an entry in its own transaction. Failures are logged and returned;
// callers performing security relevant actions should treat a failure as fatal for
// the request (or use WriteTx to commit the entry atomically with the change).
func (l *Logger) Write(ctx context.Context, e Entry) error {
	err := pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error { return l.append(ctx, tx, e) })
	if err != nil {
		return l.failed(e, err)
	}
	return nil
}

// WriteTx appends an entry inside the caller's transaction, so the audited change
// and its audit record are committed (or rolled back) together. The audit chain
// lock is held until tx ends; keep such transactions short.
func (l *Logger) WriteTx(ctx context.Context, tx pgx.Tx, e Entry) error {
	if err := l.append(ctx, tx, e); err != nil {
		return l.failed(e, err)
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
	e = sanitize(withAPIToken(ctx, e))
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

const (
	verifyBatchSize     = 1000
	listAuditChainFirst = `SELECT id, ts, actor_user_id, actor, ip, action, target_kind, target_id, details, result, error, prev_hash, hash FROM audit_log ORDER BY id ASC LIMIT $1`
	listAuditChainBatch = `SELECT id, ts, actor_user_id, actor, ip, action, target_kind, target_id, details, result, error, prev_hash, hash FROM audit_log WHERE id > $1 ORDER BY id ASC LIMIT $2`
)

type auditBatchFetcher func(ctx context.Context, hasCursor bool, afterID int64, limit int) ([]sqlc.AuditLog, error)

// Verify walks the whole chain in bounded keyset batches and returns the id of
// the first broken entry, or 0.
func (l *Logger) Verify(ctx context.Context) (int64, error) {
	return verifyChain(ctx, verifyBatchSize, l.fetchAuditChainBatch)
}

func (l *Logger) fetchAuditChainBatch(ctx context.Context, hasCursor bool, afterID int64, limit int) ([]sqlc.AuditLog, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if !hasCursor {
		rows, err = l.pool.Query(ctx, listAuditChainFirst, limit)
	} else {
		rows, err = l.pool.Query(ctx, listAuditChainBatch, afterID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []sqlc.AuditLog
	for rows.Next() {
		var r sqlc.AuditLog
		if err := rows.Scan(
			&r.ID,
			&r.Ts,
			&r.ActorUserID,
			&r.Actor,
			&r.Ip,
			&r.Action,
			&r.TargetKind,
			&r.TargetID,
			&r.Details,
			&r.Result,
			&r.Error,
			&r.PrevHash,
			&r.Hash,
		); err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func verifyChain(ctx context.Context, batchSize int, fetch auditBatchFetcher) (int64, error) {
	if batchSize <= 0 {
		batchSize = verifyBatchSize
	}
	prev := genesis
	var afterID int64
	hasCursor := false
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		batch, err := fetch(ctx, hasCursor, afterID, batchSize)
		if err != nil {
			return 0, err
		}
		if len(batch) == 0 {
			return 0, nil
		}
		for _, r := range batch {
			if r.ID <= 0 {
				return 0, fmt.Errorf("audit: non-positive log id %d", r.ID)
			}
			e := Entry{
				Time: r.Ts, ActorUserID: r.ActorUserID, Actor: r.Actor, IP: r.Ip, Action: r.Action,
				TargetKind: r.TargetKind, TargetID: r.TargetID, Result: r.Result, Error: r.Error,
			}
			if !bytes.Equal(r.PrevHash, prev) || !bytes.Equal(Hash(prev, e, r.Details), r.Hash) {
				return r.ID, nil
			}
			prev = r.Hash
			afterID = r.ID
			hasCursor = true
		}
		if len(batch) < batchSize {
			return 0, nil
		}
	}
}

// sanitize makes every string of e storable (valid UTF-8, no NUL) and bounds
// its length. It runs before the hash is computed, so the stored values are
// exactly the hashed ones.
func sanitize(e Entry) Entry {
	e.Actor = textutil.Clean(e.Actor, MaxFieldLen)
	e.IP = textutil.Clean(e.IP, MaxFieldLen)
	e.Action = textutil.Clean(e.Action, MaxFieldLen)
	e.TargetKind = textutil.Clean(e.TargetKind, MaxFieldLen)
	e.TargetID = textutil.Clean(e.TargetID, MaxFieldLen)
	e.Error = textutil.Clean(e.Error, MaxErrorLen)
	e.Details = textutil.CleanMap(e.Details, MaxDetailValueLen)
	return e
}

// compact normalizes JSON so that the re-serialization of jsonb by PostgreSQL
// (key order, whitespace, escaping of <>&, number formatting) does not change
// the hash: objects are re-encoded with sorted keys and numbers in a
// canonical form (canonicalNumbers).
func compact(b []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return b
	}
	out, err := json.Marshal(canonicalNumbers(v)) // encoding/json sorts map keys
	if err != nil {
		return b
	}
	return out
}

// canonicalNumbers replaces every json.Number in v. A number that a float64
// represents exactly becomes that float64 (encoded like encoding/json always
// did, so hashes of existing entries stay valid). Any other number, e.g. an
// integer above 2^53, keeps its exact value in a canonical decimal form
// instead of being rounded, so that changing it is detected.
func canonicalNumbers(v any) any {
	switch t := v.(type) {
	case json.Number:
		return canonicalNumber(t)
	case map[string]any:
		for k, e := range t {
			t[k] = canonicalNumbers(e)
		}
	case []any:
		for i, e := range t {
			t[i] = canonicalNumbers(e)
		}
	}
	return v
}

// maxExactNumberLen bounds the numbers converted exactly (larger ones are
// kept verbatim; they cannot be produced by the panel).
const maxExactNumberLen = 64

func canonicalNumber(n json.Number) any {
	s := string(n)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || len(s) > maxExactNumberLen {
		return n
	}
	exact, ok := new(big.Rat).SetString(s)
	if !ok {
		return n
	}
	if asFloat := new(big.Rat).SetFloat64(f); asFloat != nil && asFloat.Cmp(exact) == 0 {
		return f
	}
	if exact.IsInt() {
		return json.Number(exact.Num().String())
	}
	return json.Number(exactDecimal(exact))
}

// exactDecimal formats a rational number with a terminating decimal expansion
// (every number parsed from JSON has one) without trailing zeros.
func exactDecimal(r *big.Rat) string {
	d := new(big.Int).Set(r.Denom())
	two, five := big.NewInt(2), big.NewInt(5)
	digits := 0
	for {
		q, m := new(big.Int).QuoRem(d, two, new(big.Int))
		if m.Sign() != 0 {
			break
		}
		d = q
		digits++
	}
	fives := 0
	for {
		q, m := new(big.Int).QuoRem(d, five, new(big.Int))
		if m.Sign() != 0 {
			break
		}
		d = q
		fives++
	}
	digits = max(digits, fives)
	out := r.FloatString(digits)
	for len(out) > 1 && out[len(out)-1] == '0' {
		out = out[:len(out)-1]
	}
	return out
}

func nonNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
