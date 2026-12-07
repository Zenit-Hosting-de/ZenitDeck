-- Kubernetes clusters, cluster agents, memberships, RBAC mapping and tokens
-- (migrations/00012_kubernetes.sql).

-- name: CreateK8sCluster :one
INSERT INTO k8s_clusters (id, name, origin, distribution, agent_mode, created_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetK8sCluster :one
SELECT * FROM k8s_clusters WHERE id = $1;

-- name: GetK8sClusterByName :one
SELECT * FROM k8s_clusters WHERE name = $1;

-- name: ListK8sClusters :many
SELECT * FROM k8s_clusters ORDER BY name;

-- name: DeleteK8sCluster :one
DELETE FROM k8s_clusters WHERE id = $1 RETURNING *;

-- name: SetK8sClusterStatus :exec
-- Status change by the tunnel gateway (connect, heartbeat, disconnect).
UPDATE k8s_clusters
SET status = sqlc.arg(status),
    api_health = sqlc.arg(api_health),
    version = CASE WHEN sqlc.arg(version)::text = '' THEN version ELSE sqlc.arg(version)::text END,
    node_count = sqlc.arg(node_count),
    last_seen_at = COALESCE(sqlc.narg(last_seen_at), last_seen_at),
    updated_at = now()
WHERE id = sqlc.arg(id);

-- name: SetK8sClusterOffline :exec
UPDATE k8s_clusters SET status = 'offline', updated_at = now()
WHERE id = $1 AND status <> 'pending';

-- name: SetAllK8sClustersOffline :exec
-- Single panel instance: no agent is connected at startup.
UPDATE k8s_clusters SET status = 'offline', updated_at = now()
WHERE status IN ('online', 'degraded');

-- name: SetK8sClusterRegistered :exec
UPDATE k8s_clusters
SET status = 'offline',
    version = sqlc.arg(version),
    distribution = sqlc.arg(distribution),
    updated_at = now()
WHERE id = sqlc.arg(id);

-- name: CreateClusterAgent :one
INSERT INTO cluster_agents (id, k8s_cluster_id, agent_version, pod_name)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetClusterAgent :one
SELECT * FROM cluster_agents WHERE id = $1;

-- name: ListClusterAgentsForCluster :many
SELECT * FROM cluster_agents WHERE k8s_cluster_id = $1 ORDER BY registered_at DESC;

-- name: RetireClusterAgents :many
-- Marks all agents of a cluster except keep as retired (re-import) and
-- returns their ids so that their certificates can be revoked.
UPDATE cluster_agents SET retired_at = now()
WHERE k8s_cluster_id = sqlc.arg(cluster_id) AND id <> sqlc.arg(keep) AND retired_at IS NULL
RETURNING id;

-- name: TouchClusterAgent :exec
UPDATE cluster_agents
SET last_seen_at = now(),
    agent_version = CASE WHEN sqlc.arg(agent_version)::text = '' THEN agent_version ELSE sqlc.arg(agent_version)::text END
WHERE id = sqlc.arg(id);

-- name: RevokeAgentCertsForCluster :execrows
-- Revokes the certificates of all agents of a cluster (delete, re-import).
UPDATE agent_certs SET revoked_at = now()
WHERE agent_kind = 'cluster' AND revoked_at IS NULL
  AND agent_id IN (SELECT a.id FROM cluster_agents AS a WHERE a.k8s_cluster_id = $1);

-- name: CreateImportToken :one
INSERT INTO import_tokens (id, token_hash, k8s_cluster_id, expires_at, created_by)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetUsableImportToken :one
-- Token lookup for the import YAML; does not consume the token.
SELECT t.id, t.k8s_cluster_id, t.expires_at, c.name AS cluster_name, c.agent_mode
FROM import_tokens AS t
JOIN k8s_clusters AS c ON c.id = t.k8s_cluster_id
WHERE t.token_hash = $1 AND t.used_at IS NULL AND t.expires_at > now();

-- name: ConsumeImportToken :one
UPDATE import_tokens
SET used_at = now()
WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()
RETURNING *;

-- name: DeleteStaleImportTokens :execrows
DELETE FROM import_tokens
WHERE (used_at IS NOT NULL AND used_at < sqlc.arg(before)::timestamptz) OR expires_at < sqlc.arg(before);

-- name: ListOpenImportTokens :many
SELECT id, k8s_cluster_id, expires_at, created_at FROM import_tokens
WHERE k8s_cluster_id = $1 AND used_at IS NULL AND expires_at > now()
ORDER BY created_at DESC;

-- name: CreateKubeconfigToken :one
INSERT INTO kubeconfig_tokens (id, user_id, k8s_cluster_id, token_hash, name, expires_at)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: AuthenticateKubeconfigToken :one
-- Valid token with its (enabled, not locked) user and cluster. Revoked,
-- expired tokens and tokens of disabled or locked users never match
-- (ARCHITECTURE.md 5.3, SECURITY.md: invalid as soon as the user is locked).
SELECT t.id, t.user_id, t.k8s_cluster_id, t.expires_at,
       u.username, u.role, c.name AS cluster_name, c.agent_mode
FROM kubeconfig_tokens AS t
JOIN users AS u ON u.id = t.user_id
JOIN k8s_clusters AS c ON c.id = t.k8s_cluster_id
WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND t.expires_at > now() AND NOT u.disabled
  AND (u.locked_until IS NULL OR u.locked_until <= now());

-- name: TouchKubeconfigToken :exec
UPDATE kubeconfig_tokens SET last_used_at = now()
WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute');

-- name: ListKubeconfigTokens :many
-- Open and recently ended tokens, optionally only of one user and/or cluster.
SELECT t.id, t.user_id, t.k8s_cluster_id, t.name, t.expires_at, t.revoked_at, t.last_used_at, t.created_at,
       u.username, c.name AS cluster_name
FROM kubeconfig_tokens AS t
JOIN users AS u ON u.id = t.user_id
JOIN k8s_clusters AS c ON c.id = t.k8s_cluster_id
WHERE (sqlc.narg(user_id)::uuid IS NULL OR t.user_id = sqlc.narg(user_id)::uuid)
  AND (sqlc.narg(cluster_id)::uuid IS NULL OR t.k8s_cluster_id = sqlc.narg(cluster_id)::uuid)
  AND (sqlc.arg(include_ended)::boolean OR (t.revoked_at IS NULL AND t.expires_at > now()))
ORDER BY t.created_at DESC
LIMIT 500;

-- name: CountOpenKubeconfigTokensForUser :one
SELECT count(*) FROM kubeconfig_tokens
WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > now();

-- name: GetKubeconfigToken :one
SELECT * FROM kubeconfig_tokens WHERE id = $1;

-- name: RevokeKubeconfigToken :one
UPDATE kubeconfig_tokens SET revoked_at = now()
WHERE id = $1 AND revoked_at IS NULL
RETURNING *;

-- name: RevokeKubeconfigTokensForUser :execrows
UPDATE kubeconfig_tokens SET revoked_at = now()
WHERE user_id = $1 AND revoked_at IS NULL;

-- name: DeleteStaleKubeconfigTokens :execrows
DELETE FROM kubeconfig_tokens
WHERE expires_at < sqlc.arg(before)::timestamptz OR (revoked_at IS NOT NULL AND revoked_at < sqlc.arg(before)::timestamptz);

-- name: ListK8sRoleBindings :many
SELECT * FROM k8s_role_bindings WHERE k8s_cluster_id = $1
ORDER BY COALESCE(namespace, ''), subject_kind, subject, k8s_cluster_role;

-- name: GetK8sRoleBinding :one
SELECT * FROM k8s_role_bindings WHERE id = $1;

-- name: CreateK8sRoleBinding :one
INSERT INTO k8s_role_bindings (id, k8s_cluster_id, namespace, subject_kind, subject, k8s_cluster_role, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: DeleteK8sRoleBinding :one
DELETE FROM k8s_role_bindings WHERE id = $1 RETURNING *;

-- name: CountK8sRoleBindings :one
SELECT count(*) FROM k8s_role_bindings WHERE k8s_cluster_id = $1;

-- name: ListK8sMemberships :many
SELECT m.server_id, m.k8s_cluster_id, m.role, m.node_name, m.confirmed_by, m.joined_at, s.name AS server_name
FROM k8s_memberships AS m
JOIN servers AS s ON s.id = m.server_id
WHERE m.k8s_cluster_id = $1
ORDER BY m.node_name;

-- name: GetK8sMembershipByServer :one
SELECT * FROM k8s_memberships WHERE server_id = $1;

-- name: CreateK8sMembership :one
INSERT INTO k8s_memberships (server_id, k8s_cluster_id, role, node_name, confirmed_by)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: DeleteK8sMembership :one
DELETE FROM k8s_memberships WHERE server_id = $1 AND k8s_cluster_id = $2 RETURNING *;

-- name: ListServersForNodeLinking :many
-- Servers without Kubernetes membership with the inventory fields used to
-- match Kubernetes nodes (ARCHITECTURE.md 6.4).
SELECT s.id, s.name, s.inventory
FROM servers AS s
WHERE NOT EXISTS (SELECT 1 FROM k8s_memberships AS m WHERE m.server_id = s.id)
ORDER BY s.name
LIMIT 5000;

-- name: GetUserForKubeconfig :one
SELECT id, username, role, disabled FROM users WHERE id = $1;

-- name: GetUserByUsernameForK8s :one
SELECT id, username, role, disabled FROM users WHERE username = $1;
