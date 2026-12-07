-- Kubernetes provisioning (migrations/00013_k8s_provisioning.sql); writes
-- k8s_clusters / k8s_memberships of migrations/00012_kubernetes.sql for
-- provisioned clusters.

-- name: ProvInsertK8sCluster :one
INSERT INTO k8s_clusters (id, name, origin, distribution, version, agent_mode, status, config, created_by)
VALUES ($1, $2, 'provisioned', $3, $4, $5, 'pending', $6, $7)
RETURNING *;

-- name: ProvSetK8sClusterVersion :exec
UPDATE k8s_clusters SET version = $2, config = $3, updated_at = now() WHERE id = $1;

-- name: ProvInsertProvisioning :one
INSERT INTO k8s_provisioning (cluster_id, distribution, spec, secrets_enc, state, init_server_id, created_by)
VALUES ($1, $2, $3, $4, 'provisioning', $5, $6)
RETURNING *;

-- name: ProvGetProvisioning :one
SELECT p.cluster_id, p.distribution, p.spec, p.secrets_enc, p.state, p.init_server_id, p.error,
       p.snapshots_synced_at, p.created_by, p.created_at, p.updated_at,
       c.name AS cluster_name, c.version, c.agent_mode
FROM k8s_provisioning AS p
JOIN k8s_clusters AS c ON c.id = p.cluster_id
WHERE p.cluster_id = $1;

-- name: ProvListSyncCandidates :many
-- Active provisioned clusters whose snapshots were not synced since $1.
SELECT p.cluster_id
FROM k8s_provisioning AS p
WHERE p.state = 'active' AND (p.snapshots_synced_at IS NULL OR p.snapshots_synced_at < $1)
ORDER BY p.snapshots_synced_at NULLS FIRST
LIMIT $2;

-- name: ProvSetState :exec
UPDATE k8s_provisioning SET state = $2, error = $3, updated_at = now() WHERE cluster_id = $1;

-- name: ProvSetSecrets :exec
UPDATE k8s_provisioning SET secrets_enc = $2, updated_at = now() WHERE cluster_id = $1;

-- name: ProvSetSpec :exec
UPDATE k8s_provisioning SET spec = $2, updated_at = now() WHERE cluster_id = $1;

-- name: ProvSetInitServer :exec
UPDATE k8s_provisioning SET init_server_id = $2, updated_at = now() WHERE cluster_id = $1;

-- name: ProvTouchSnapshotsSynced :exec
UPDATE k8s_provisioning SET snapshots_synced_at = now() WHERE cluster_id = $1;

-- name: ProvListNodes :many
SELECT m.server_id, m.role, m.node_name, m.joined_at, s.name AS server_name, s.status AS server_status,
       s.inventory, s.maintenance_until
FROM k8s_memberships AS m
JOIN servers AS s ON s.id = m.server_id
WHERE m.k8s_cluster_id = $1
ORDER BY m.joined_at, m.node_name;

-- name: ProvAddMembership :execrows
INSERT INTO k8s_memberships (server_id, k8s_cluster_id, role, node_name, confirmed_by)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (server_id) DO NOTHING;

-- name: ProvGetMembership :one
SELECT * FROM k8s_memberships WHERE server_id = $1;

-- name: ProvRemoveMembership :execrows
DELETE FROM k8s_memberships WHERE server_id = $1 AND k8s_cluster_id = $2;

-- name: ProvServerMemberships :many
SELECT server_id, k8s_cluster_id FROM k8s_memberships WHERE server_id = ANY(@server_ids::uuid[]);

-- name: ProvGetServers :many
SELECT id, name, status, inventory, maintenance_until
FROM servers
WHERE id = ANY(@ids::uuid[]);

-- name: ProvClusterNameTaken :one
SELECT EXISTS (SELECT 1 FROM k8s_clusters WHERE name = $1)::boolean AS taken;

-- name: ProvInsertRun :one
INSERT INTO k8s_provisioning_runs (id, cluster_id, cluster_name, distribution, operation, plan, params, spec, secrets_enc,
                                   destructive, created_by, created_by_user_id, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING *;

-- name: ProvGetRun :one
SELECT * FROM k8s_provisioning_runs WHERE id = $1;

-- name: ProvGetRunForUpdate :one
SELECT * FROM k8s_provisioning_runs WHERE id = $1 FOR UPDATE;

-- name: ProvListRuns :many
SELECT * FROM k8s_provisioning_runs
WHERE (sqlc.narg(cluster_id)::uuid IS NULL OR cluster_id = sqlc.narg(cluster_id))
ORDER BY id DESC
LIMIT @max_rows;

-- name: ProvQueueRun :one
-- Confirms a planned run (still planned and not expired).
UPDATE k8s_provisioning_runs
SET status = 'queued', job_id = $2, confirmed_by = $3
WHERE id = $1 AND status = 'planned' AND expires_at > now()
RETURNING *;

-- name: ProvStartRun :exec
UPDATE k8s_provisioning_runs SET status = 'running', started_at = COALESCE(started_at, now()) WHERE id = $1;

-- name: ProvSetRunProgress :exec
UPDATE k8s_provisioning_runs SET current_batch = $2, failures = $3 WHERE id = $1;

-- name: ProvFinishRun :exec
UPDATE k8s_provisioning_runs
SET status = $2, error = $3, finished_at = now(), secrets_enc = NULL
WHERE id = $1 AND status IN ('queued', 'running');

-- name: ProvClearRunSecrets :exec
UPDATE k8s_provisioning_runs SET secrets_enc = NULL WHERE id = $1;

-- name: ProvExpireRuns :execrows
UPDATE k8s_provisioning_runs
SET status = 'expired', secrets_enc = NULL, finished_at = now()
WHERE status = 'planned' AND expires_at <= now();

-- name: ProvInsertStep :exec
INSERT INTO k8s_provisioning_steps (run_id, idx, batch, kind, name, server_id)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ProvListSteps :many
SELECT * FROM k8s_provisioning_steps WHERE run_id = $1 ORDER BY idx;

-- name: ProvStartStep :exec
UPDATE k8s_provisioning_steps
SET status = 'running', message = '', error = '', started_at = now(), finished_at = NULL
WHERE run_id = $1 AND idx = $2;

-- name: ProvFinishStep :exec
UPDATE k8s_provisioning_steps
SET status = $3, message = $4, error = $5, finished_at = now()
WHERE run_id = $1 AND idx = $2;

-- name: ProvSkipOpenSteps :exec
UPDATE k8s_provisioning_steps
SET status = 'skipped', finished_at = now()
WHERE run_id = $1 AND status IN ('pending', 'running');

-- name: ProvInsertSnapshot :one
INSERT INTO etcd_snapshots (id, k8s_cluster_id, name, location, storage, server_id, size, kind, created_by, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (k8s_cluster_id, location) DO UPDATE SET size = EXCLUDED.size
RETURNING *;

-- name: ProvGetSnapshot :one
SELECT * FROM etcd_snapshots WHERE id = $1;

-- name: ProvListSnapshots :many
SELECT * FROM etcd_snapshots WHERE k8s_cluster_id = $1 ORDER BY created_at DESC, id DESC LIMIT @max_rows;

-- name: ProvDeleteMissingLocalSnapshots :execrows
-- Removes local snapshots of a server that the distribution no longer lists
-- (pruned by its retention or deleted on the node).
DELETE FROM etcd_snapshots
WHERE k8s_cluster_id = $1 AND storage = 'local' AND server_id = $2 AND NOT (location = ANY(@locations::text[]));

-- name: ProvDeleteMissingS3Snapshots :execrows
DELETE FROM etcd_snapshots
WHERE k8s_cluster_id = $1 AND storage = 's3' AND NOT (location = ANY(@locations::text[]));

-- name: ProvFailOrphanedRuns :execrows
-- Runs whose job ended without finishing them (panel crash with lease
-- policy "fail", job canceled before it started).
UPDATE k8s_provisioning_runs AS r
SET status = CASE WHEN j.state = 'canceled' THEN 'canceled' ELSE 'failed' END,
    error = CASE WHEN r.error = '' THEN 'job ' || j.state || ': ' || left(j.error, 500) ELSE r.error END,
    finished_at = now(), secrets_enc = NULL
FROM jobs AS j
WHERE j.id = r.job_id AND r.status IN ('queued', 'running') AND j.state IN ('succeeded', 'failed', 'canceled');
