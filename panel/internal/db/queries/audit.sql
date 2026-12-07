-- name: LockAuditChain :exec
SELECT pg_advisory_xact_lock(7243001);

-- name: LastAuditHash :one
SELECT hash FROM audit_log ORDER BY id DESC LIMIT 1;

-- name: InsertAudit :one
INSERT INTO audit_log (ts, actor_user_id, actor, ip, action, target_kind, target_id, details, result, error, prev_hash, hash)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING id;

-- name: ListAuditChain :many
SELECT * FROM audit_log ORDER BY id;
