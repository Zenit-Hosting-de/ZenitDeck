-- name: CreateAPIToken :one
INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, role, dangerous, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: GetAPITokenAuth :one
-- Token and current state of its user for authentication.
SELECT t.id, t.user_id, t.token_hash, t.role, t.dangerous, t.expires_at, t.revoked_at,
       t.last_used_at, t.last_used_ip,
       u.username, u.display_name, u.role AS user_role, u.disabled, u.locked_until
FROM api_tokens t JOIN users u ON u.id = t.user_id
WHERE t.token_hash = $1;

-- name: TouchAPIToken :exec
UPDATE api_tokens SET last_used_at = sqlc.arg(used_at), last_used_ip = sqlc.arg(ip)
WHERE id = sqlc.arg(id);

-- name: GetAPIToken :one
SELECT t.*, u.username
FROM api_tokens t JOIN users u ON u.id = t.user_id
WHERE t.id = $1;

-- name: ListAPITokens :many
-- user_id NULL lists every user's tokens; include_ended also returns revoked
-- and expired tokens.
SELECT t.*, u.username
FROM api_tokens t JOIN users u ON u.id = t.user_id
WHERE (sqlc.narg(user_id)::uuid IS NULL OR t.user_id = sqlc.narg(user_id)::uuid)
  AND (sqlc.arg(include_ended)::boolean
       OR (t.revoked_at IS NULL AND t.expires_at > sqlc.arg(now)::timestamptz))
ORDER BY t.created_at DESC, t.id
LIMIT 1000;

-- name: RevokeAPIToken :one
UPDATE api_tokens SET revoked_at = sqlc.arg(now)::timestamptz, revoked_by = sqlc.arg(revoked_by)
WHERE id = sqlc.arg(id) AND revoked_at IS NULL
RETURNING *;

-- name: DeleteEndedAPITokens :execrows
DELETE FROM api_tokens
WHERE (revoked_at IS NOT NULL AND revoked_at < sqlc.arg(before)::timestamptz)
   OR expires_at < sqlc.arg(before)::timestamptz;
