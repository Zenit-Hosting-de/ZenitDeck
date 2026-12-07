-- SSH key library, assignments, inline keys and sync state.
-- See migrations/00010_accounts.sql and panel/internal/accounts.

-- ---------------------------------------------------------------- library

-- name: CreateSSHKey :one
INSERT INTO ssh_keys (id, name, owner_user_id, type, public_key, fingerprint, bits, comment, expires_at, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: GetSSHKey :one
SELECT * FROM ssh_keys WHERE id = $1;

-- name: GetSSHKeyByFingerprint :one
SELECT * FROM ssh_keys WHERE fingerprint = $1;

-- name: GetSSHKeysByIDs :many
SELECT * FROM ssh_keys WHERE id = ANY(@ids::uuid[]) ORDER BY name;

-- name: ListSSHKeysWithOwner :many
-- Library listing with owner name and number of assignments. Expired keys
-- (expires_at <= @now) are only returned with @include_expired.
SELECT k.*, COALESCE(u.username, '')::text AS owner_username,
       (SELECT count(*) FROM ssh_key_assignments a WHERE a.key_id = k.id)::integer AS assignment_count
FROM ssh_keys k
LEFT JOIN users u ON u.id = k.owner_user_id
WHERE (sqlc.narg('owner_user_id')::uuid IS NULL OR k.owner_user_id = sqlc.narg('owner_user_id')::uuid)
  AND (@include_expired::boolean OR k.expires_at IS NULL OR k.expires_at > @now::timestamptz)
ORDER BY k.name;

-- name: UpdateSSHKey :one
-- expiry_processed_at is reset when the expiry changes.
UPDATE ssh_keys
SET name = $2, owner_user_id = $3, comment = $4, expires_at = $5,
    expiry_processed_at = CASE WHEN expires_at IS NOT DISTINCT FROM $5 THEN expiry_processed_at ELSE NULL END,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: DeleteSSHKey :execrows
DELETE FROM ssh_keys WHERE id = $1;

-- name: SSHKeyOwnerExists :one
SELECT EXISTS (SELECT 1 FROM users WHERE id = $1);

-- ---------------------------------------------------------------- assignments

-- name: CreateSSHKeyAssignment :one
INSERT INTO ssh_key_assignments (key_id, target_kind, target_id, unix_user, created_by)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT DO NOTHING
RETURNING key_id, target_kind, target_id, unix_user, created_by, created_at;

-- name: DeleteSSHKeyAssignment :execrows
DELETE FROM ssh_key_assignments
WHERE key_id = $1 AND target_kind = $2 AND target_id = $3 AND unix_user = $4;

-- name: DeleteServerSSHKeyAssignmentsOfUser :execrows
DELETE FROM ssh_key_assignments
WHERE target_kind = 'server' AND target_id = $1 AND unix_user = $2;

-- name: ListSSHKeyAssignmentsFiltered :many
SELECT a.key_id, a.target_kind, a.target_id, a.unix_user, a.created_by, a.created_at,
       k.name AS key_name, k.fingerprint, k.expires_at,
       COALESCE(s.name, c.name, '')::text AS target_name
FROM ssh_key_assignments a
JOIN ssh_keys k ON k.id = a.key_id
LEFT JOIN servers s ON s.id = a.server_id
LEFT JOIN logical_clusters c ON c.id = a.cluster_id
WHERE (sqlc.narg('key_id')::uuid IS NULL OR a.key_id = sqlc.narg('key_id')::uuid)
  AND (sqlc.narg('target_kind')::text IS NULL OR a.target_kind = sqlc.narg('target_kind')::text)
  AND (sqlc.narg('target_id')::uuid IS NULL OR a.target_id = sqlc.narg('target_id')::uuid)
  AND (sqlc.narg('unix_user')::text IS NULL OR a.unix_user = sqlc.narg('unix_user')::text)
ORDER BY k.name, a.target_kind, target_name, a.unix_user
LIMIT @max_rows;

-- name: ListSSHKeyAssignmentTargets :many
-- Distinct targets of the given keys (sync after a key change or expiry).
SELECT DISTINCT target_kind, target_id, unix_user
FROM ssh_key_assignments
WHERE key_id = ANY(@key_ids::uuid[])
ORDER BY target_kind, target_id, unix_user;

-- name: ListSSHKeyRowsForServer :many
-- All assignments that reach a server (directly or through the clusters it is
-- a member of) with their keys; expired keys are filtered by the caller.
SELECT a.target_kind, a.target_id, a.unix_user,
       k.id AS key_id, k.name AS key_name, k.type, k.public_key, k.fingerprint, k.comment, k.expires_at
FROM ssh_key_assignments a
JOIN ssh_keys k ON k.id = a.key_id
WHERE (a.target_kind = 'server' AND a.target_id = @server_id::uuid)
   OR (a.target_kind = 'cluster' AND a.target_id IN (
        SELECT m.cluster_id FROM logical_cluster_members m WHERE m.server_id = @server_id::uuid))
ORDER BY a.unix_user, k.fingerprint, a.target_kind, a.target_id;

-- name: ListSSHClusterIDsOfServer :many
SELECT cluster_id FROM logical_cluster_members WHERE server_id = $1 ORDER BY cluster_id;

-- name: ListSSHTargetServers :many
-- Servers of a target: the server itself or the members of a cluster.
SELECT s.id, s.name, s.status
FROM servers s
WHERE (@target_kind::text = 'server' AND s.id = @target_id::uuid)
   OR (@target_kind::text = 'cluster' AND s.id IN (
        SELECT m.server_id FROM logical_cluster_members m WHERE m.cluster_id = @target_id::uuid))
ORDER BY s.name;

-- name: SSHTargetExists :one
SELECT CASE @target_kind::text
         WHEN 'server' THEN EXISTS (SELECT 1 FROM servers WHERE id = @target_id::uuid)
         WHEN 'cluster' THEN EXISTS (SELECT 1 FROM logical_clusters WHERE id = @target_id::uuid)
         ELSE false
       END::boolean;

-- ---------------------------------------------------------------- inline keys

-- name: ListSSHInlineKeys :many
SELECT * FROM ssh_inline_keys
WHERE server_id = $1 AND (sqlc.narg('unix_user')::text IS NULL OR unix_user = sqlc.narg('unix_user')::text)
ORDER BY unix_user, fingerprint;

-- name: DeleteSSHInlineKeys :execrows
DELETE FROM ssh_inline_keys WHERE server_id = $1 AND unix_user = $2;

-- name: InsertSSHInlineKey :exec
INSERT INTO ssh_inline_keys (server_id, unix_user, fingerprint, type, public_key, comment, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- ---------------------------------------------------------------- sync state

-- name: ListSSHKeySyncState :many
SELECT * FROM ssh_key_sync_state WHERE server_id = $1 ORDER BY unix_user;

-- name: GetSSHKeySyncState :one
SELECT * FROM ssh_key_sync_state WHERE server_id = $1 AND unix_user = $2;

-- name: UpsertSSHKeySyncState :exec
INSERT INTO ssh_key_sync_state (server_id, unix_user, fingerprints, synced_at)
VALUES ($1, $2, $3, now())
ON CONFLICT (server_id, unix_user) DO UPDATE
SET fingerprints = EXCLUDED.fingerprints, synced_at = EXCLUDED.synced_at;

-- name: DeleteSSHKeySyncState :execrows
DELETE FROM ssh_key_sync_state WHERE server_id = $1 AND unix_user = $2;

-- ---------------------------------------------------------------- expiry

-- name: ClaimExpiredSSHKeys :many
-- Keys that expired and were not processed yet; locked for the sweep (several
-- panel instances may sweep concurrently).
SELECT id, name, fingerprint, expires_at
FROM ssh_keys
WHERE expires_at IS NOT NULL AND expires_at <= @now::timestamptz AND expiry_processed_at IS NULL
ORDER BY expires_at
LIMIT @max_keys
FOR UPDATE SKIP LOCKED;

-- name: MarkSSHKeysExpiryProcessed :execrows
UPDATE ssh_keys SET expiry_processed_at = @now::timestamptz WHERE id = ANY(@ids::uuid[]);
