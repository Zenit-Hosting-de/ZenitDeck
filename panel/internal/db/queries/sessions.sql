-- name: CreateSession :exec
INSERT INTO sessions (id_hash, user_id, expires_at, ip, user_agent)
VALUES ($1, $2, $3, $4, $5);

-- name: GetSession :one
SELECT s.*, u.username, u.role, u.disabled, u.display_name, u.locked_until
FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.id_hash = $1;

-- name: TouchSession :exec
UPDATE sessions SET last_seen_at = now() WHERE id_hash = $1;

-- name: MarkSessionMFA :exec
UPDATE sessions SET mfa_at = now(), expires_at = $2 WHERE id_hash = $1;

-- name: DeleteSession :exec
DELETE FROM sessions WHERE id_hash = $1;

-- name: DeleteExpiredSessions :execrows
DELETE FROM sessions WHERE expires_at < now();

-- name: RefreshSessionMFA :exec
UPDATE sessions SET mfa_at = now() WHERE id_hash = $1 AND mfa_at IS NOT NULL;

-- name: DeletePendingUserSessions :execrows
DELETE FROM sessions WHERE user_id = $1 AND mfa_at IS NULL;
