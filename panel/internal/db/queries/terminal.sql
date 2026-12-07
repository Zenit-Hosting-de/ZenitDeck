-- name: InsertTerminalSession :exec
INSERT INTO terminal_sessions (id, user_id, username, server_id, server_name, login_user, client_ip, cols, rows, started_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: FinishTerminalSession :execrows
UPDATE terminal_sessions
SET ended_at = sqlc.arg(ended_at),
    exit_code = sqlc.narg(exit_code),
    end_reason = sqlc.arg(end_reason),
    input_bytes = sqlc.arg(input_bytes),
    output_bytes = sqlc.arg(output_bytes),
    recording_bytes = sqlc.arg(recording_bytes),
    recording_truncated = sqlc.arg(recording_truncated)
WHERE id = sqlc.arg(id) AND ended_at IS NULL;

-- name: GetTerminalSession :one
SELECT * FROM terminal_sessions WHERE id = $1;

-- name: ListTerminalSessions :many
-- Newest first (ids are UUIDv7); keyset pagination with before_id.
SELECT * FROM terminal_sessions
WHERE (sqlc.narg(server_id)::uuid IS NULL OR server_id = sqlc.narg(server_id))
  AND (sqlc.narg(user_id)::uuid IS NULL OR user_id = sqlc.narg(user_id))
  AND (sqlc.narg(before_id)::uuid IS NULL OR id < sqlc.narg(before_id))
ORDER BY id DESC
LIMIT sqlc.arg(max_rows);

-- name: InsertTerminalRecordingChunk :exec
INSERT INTO terminal_recording_chunks (session_id, seq, data) VALUES ($1, $2, $3);

-- name: ListTerminalRecordingChunks :many
-- Chunks in order, a page at a time (seq > after_seq).
SELECT seq, data FROM terminal_recording_chunks
WHERE session_id = sqlc.arg(session_id) AND seq > sqlc.arg(after_seq)
ORDER BY seq
LIMIT sqlc.arg(max_rows);

-- name: CloseStaleTerminalSessions :execrows
-- Marks sessions left open by a crashed panel instance as ended.
UPDATE terminal_sessions
SET ended_at = now(), end_reason = 'panel_restart'
WHERE ended_at IS NULL AND started_at < sqlc.arg(started_before);

-- name: DeleteEndedTerminalSessions :execrows
-- Retention (terminal.recording_retention): deletes up to max_rows sessions
-- that ended before ended_before; their recording chunks are deleted by the
-- foreign key cascade. Open sessions (ended_at IS NULL) are never touched.
DELETE FROM terminal_sessions
WHERE id IN (
    SELECT s.id FROM terminal_sessions s
    WHERE s.ended_at IS NOT NULL AND s.ended_at < sqlc.arg(ended_before)::timestamptz
    ORDER BY s.ended_at
    LIMIT sqlc.arg(max_rows)
);
