-- name: InsertAgentCert :exec
INSERT INTO agent_certs (serial, agent_id, agent_kind, not_after) VALUES ($1, $2, $3, $4);

-- name: GetAgentCert :one
SELECT * FROM agent_certs WHERE serial = $1;

-- name: RevokeAgentCerts :execrows
UPDATE agent_certs SET revoked_at = now() WHERE agent_id = $1 AND revoked_at IS NULL;

-- name: CreateEnrollToken :one
INSERT INTO enroll_tokens (id, token_hash, kind, name, labels, expires_at, created_by, server_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: ConsumeEnrollToken :one
UPDATE enroll_tokens
SET used_at = now()
WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()
RETURNING *;

-- name: GetPanelSecret :one
SELECT ciphertext FROM panel_secrets WHERE name = $1;

-- name: InsertPanelSecret :execrows
INSERT INTO panel_secrets (name, ciphertext) VALUES ($1, $2) ON CONFLICT (name) DO NOTHING;

-- name: LatestAgentCertIssuedAt :one
-- Time the newest certificate of an agent was issued (registration or renewal).
SELECT created_at FROM agent_certs WHERE agent_id = $1 ORDER BY created_at DESC LIMIT 1;

-- name: UpsertPanelSecret :exec
INSERT INTO panel_secrets (name, ciphertext) VALUES ($1, $2)
ON CONFLICT (name) DO UPDATE SET ciphertext = EXCLUDED.ciphertext;

-- name: DeletePanelSecret :execrows
DELETE FROM panel_secrets WHERE name = $1;

-- name: RevokePredecessorCerts :many
-- Retires the certificates of an agent that were issued before the given
-- (connecting) certificate: once a renewed certificate is in use, a copy of
-- an older one must not stay valid until its own expiry (SECURITY.md 4.1).
UPDATE agent_certs AS c SET revoked_at = now()
WHERE c.agent_id = sqlc.arg(agent_id) AND c.serial <> sqlc.arg(serial) AND c.revoked_at IS NULL
  AND c.created_at < (SELECT n.created_at FROM agent_certs AS n WHERE n.serial = sqlc.arg(serial))
RETURNING c.serial;

-- name: ListOpenEnrollTokens :many
-- Enrollment tokens that can still be used, newest first (never the hash).
SELECT t.id, t.kind, t.name, t.labels, t.expires_at, t.created_at, COALESCE(u.username, '')::text AS created_by,
       t.server_id, COALESCE(s.name, '')::text AS server_name
FROM enroll_tokens AS t
LEFT JOIN users AS u ON u.id = t.created_by
LEFT JOIN servers AS s ON s.id = t.server_id
WHERE t.used_at IS NULL AND t.expires_at > now()
ORDER BY t.created_at DESC, t.id;

-- name: DeleteUnusedEnrollToken :one
-- Revokes an enrollment token that was not used yet.
DELETE FROM enroll_tokens WHERE id = $1 AND used_at IS NULL
RETURNING id, name, expires_at;

-- name: DeleteStaleEnrollTokens :execrows
-- Removes tokens that expired or were used before the cutoff.
DELETE FROM enroll_tokens WHERE expires_at < sqlc.arg(cutoff) OR used_at < sqlc.arg(cutoff);

-- name: ActiveAgentCert :one
-- Newest unrevoked certificate of an agent.
SELECT * FROM agent_certs WHERE agent_id = $1 AND revoked_at IS NULL
ORDER BY created_at DESC, serial DESC LIMIT 1;

-- name: ListActiveAgentCerts :many
-- Newest unrevoked certificate of every agent.
SELECT DISTINCT ON (agent_id) * FROM agent_certs WHERE revoked_at IS NULL
ORDER BY agent_id, created_at DESC, serial DESC;
