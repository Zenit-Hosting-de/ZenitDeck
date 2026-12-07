-- name: InsertAgentCert :exec
INSERT INTO agent_certs (serial, agent_id, agent_kind, not_after) VALUES ($1, $2, $3, $4);

-- name: GetAgentCert :one
SELECT * FROM agent_certs WHERE serial = $1;

-- name: RevokeAgentCerts :execrows
UPDATE agent_certs SET revoked_at = now() WHERE agent_id = $1 AND revoked_at IS NULL;

-- name: CreateEnrollToken :one
INSERT INTO enroll_tokens (id, token_hash, kind, name, labels, expires_at, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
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
