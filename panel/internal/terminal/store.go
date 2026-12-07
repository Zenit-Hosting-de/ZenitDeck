package terminal

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// ErrSessionNotFound is returned for unknown terminal sessions.
var ErrSessionNotFound = errors.New("terminal session not found")

// Session is a terminal session record.
type Session struct {
	ID         uuid.UUID
	UserID     uuid.UUID // uuid.Nil when the user was deleted
	Username   string
	ServerID   uuid.UUID
	ServerName string
	LoginUser  string
	ClientIP   string
	Cols, Rows uint32
	StartedAt  time.Time
	EndedAt    *time.Time
	ExitCode   *int32
	EndReason  string

	InputBytes, OutputBytes int64
	RecordingBytes          int64
	RecordingTruncated      bool
}

// SessionEnd is written when a session ends.
type SessionEnd struct {
	ID                      uuid.UUID
	EndedAt                 time.Time
	ExitCode                *int32
	EndReason               string
	InputBytes, OutputBytes int64
	RecordingBytes          int64
	RecordingTruncated      bool
}

// SessionFilter selects sessions for ListSessions. Zero values do not filter.
type SessionFilter struct {
	ServerID uuid.UUID
	UserID   uuid.UUID
	// BeforeID continues a listing (ids are UUIDv7, newest first).
	BeforeID uuid.UUID
	Limit    int
}

// Store persists sessions and recording chunks.
type Store interface {
	ChunkWriter
	ChunkReader
	CreateSession(ctx context.Context, s Session) error
	FinishSession(ctx context.Context, e SessionEnd) error
	GetSession(ctx context.Context, id uuid.UUID) (Session, error)
	ListSessions(ctx context.Context, f SessionFilter) ([]Session, error)
}

// PGStore implements Store with the sqlc queries (queries/terminal.sql).
type PGStore struct{ q *sqlc.Queries }

// NewPGStore returns a Postgres store.
func NewPGStore(db sqlc.DBTX) *PGStore { return &PGStore{q: sqlc.New(db)} }

var _ Store = (*PGStore)(nil)

// CreateSession inserts a running session.
func (p *PGStore) CreateSession(ctx context.Context, s Session) error {
	return p.q.InsertTerminalSession(ctx, sqlc.InsertTerminalSessionParams{
		ID: s.ID, UserID: nullUUID(s.UserID), Username: s.Username, ServerID: s.ServerID, ServerName: s.ServerName,
		LoginUser: s.LoginUser, ClientIp: s.ClientIP, Cols: int32(s.Cols), Rows: int32(s.Rows), StartedAt: s.StartedAt,
	})
}

// FinishSession marks a session as ended (no-op if already ended).
func (p *PGStore) FinishSession(ctx context.Context, e SessionEnd) error {
	var code pgtype.Int4
	if e.ExitCode != nil {
		code = pgtype.Int4{Int32: *e.ExitCode, Valid: true}
	}
	ended := e.EndedAt
	_, err := p.q.FinishTerminalSession(ctx, sqlc.FinishTerminalSessionParams{
		EndedAt: &ended, ExitCode: code, EndReason: e.EndReason, InputBytes: e.InputBytes, OutputBytes: e.OutputBytes,
		RecordingBytes: e.RecordingBytes, RecordingTruncated: e.RecordingTruncated, ID: e.ID,
	})
	return err
}

// GetSession returns one session.
func (p *PGStore) GetSession(ctx context.Context, id uuid.UUID) (Session, error) {
	row, err := p.q.GetTerminalSession(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, err
	}
	return fromRow(row), nil
}

// ListSessions returns sessions newest first.
func (p *PGStore) ListSessions(ctx context.Context, f SessionFilter) ([]Session, error) {
	rows, err := p.q.ListTerminalSessions(ctx, sqlc.ListTerminalSessionsParams{
		ServerID: nullUUID(f.ServerID), UserID: nullUUID(f.UserID), BeforeID: nullUUID(f.BeforeID), MaxRows: int32(f.Limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Session, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	return out, nil
}

// WriteChunk stores a sealed recording chunk.
func (p *PGStore) WriteChunk(ctx context.Context, sessionID uuid.UUID, seq int32, sealed []byte) error {
	return p.q.InsertTerminalRecordingChunk(ctx, sqlc.InsertTerminalRecordingChunkParams{SessionID: sessionID, Seq: seq, Data: sealed})
}

// ReadChunks returns sealed chunks in order.
func (p *PGStore) ReadChunks(ctx context.Context, sessionID uuid.UUID, afterSeq int32, limit int) ([]Chunk, error) {
	rows, err := p.q.ListTerminalRecordingChunks(ctx, sqlc.ListTerminalRecordingChunksParams{SessionID: sessionID, AfterSeq: afterSeq, MaxRows: int32(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Chunk, 0, len(rows))
	for _, r := range rows {
		out = append(out, Chunk{Seq: r.Seq, Data: r.Data})
	}
	return out, nil
}

// CloseStale marks sessions that are still open from a previous panel run
// as ended (call once at startup, before serving).
func (p *PGStore) CloseStale(ctx context.Context, startedBefore time.Time) (int64, error) {
	return p.q.CloseStaleTerminalSessions(ctx, startedBefore)
}

func fromRow(r sqlc.TerminalSession) Session {
	s := Session{
		ID: r.ID, Username: r.Username, ServerID: r.ServerID, ServerName: r.ServerName, LoginUser: r.LoginUser,
		ClientIP: r.ClientIp, Cols: uint32(r.Cols), Rows: uint32(r.Rows), StartedAt: r.StartedAt, EndedAt: r.EndedAt,
		EndReason: r.EndReason, InputBytes: r.InputBytes, OutputBytes: r.OutputBytes, RecordingBytes: r.RecordingBytes,
		RecordingTruncated: r.RecordingTruncated,
	}
	if r.UserID.Valid {
		s.UserID = r.UserID.UUID
	}
	if r.ExitCode.Valid {
		c := r.ExitCode.Int32
		s.ExitCode = &c
	}
	return s
}

func nullUUID(id uuid.UUID) uuid.NullUUID { return uuid.NullUUID{UUID: id, Valid: id != uuid.Nil} }

// DeleteEndedSessions deletes up to limit sessions that ended before
// before, together with their recordings (retention).
func (p *PGStore) DeleteEndedSessions(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 || limit > math.MaxInt32 {
		return 0, fmt.Errorf("delete ended sessions: invalid limit %d", limit)
	}
	return p.q.DeleteEndedTerminalSessions(ctx, sqlc.DeleteEndedTerminalSessionsParams{EndedBefore: before, MaxRows: int32(limit)})
}
