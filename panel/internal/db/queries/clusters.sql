-- Logical clusters, members, config items and drift reports.
-- See migrations/00006_clusters.sql and panel/internal/clusterapi.

-- name: CreateLogicalCluster :one
INSERT INTO logical_clusters (id, name, type, description, config, created_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetLogicalCluster :one
SELECT * FROM logical_clusters WHERE id = $1;

-- name: ListLogicalClusters :many
SELECT c.*,
       (SELECT count(*) FROM logical_cluster_members m WHERE m.cluster_id = c.id)::integer AS member_count
FROM logical_clusters c
ORDER BY c.name;

-- name: UpdateLogicalCluster :one
UPDATE logical_clusters
SET name = $2, description = $3, config = $4, updated_at = now()
WHERE id = $1
RETURNING *;

-- name: DeleteLogicalCluster :execrows
DELETE FROM logical_clusters WHERE id = $1;

-- name: CountLogicalClusters :one
SELECT count(*) FROM logical_clusters;

-- name: ListClusterMembers :many
-- Members with the server fields needed for views, health and planning.
SELECT m.cluster_id, m.server_id, m.roles, m.added_at,
       s.name AS server_name, s.status AS server_status, s.last_seen_at,
       s.maintenance_until, s.maintenance_reason
FROM logical_cluster_members m
JOIN servers s ON s.id = m.server_id
WHERE m.cluster_id = $1
ORDER BY s.name;

-- name: ListClusterMemberIDs :many
-- Server ids of a cluster (ServerService.ListServers filter by cluster).
SELECT server_id FROM logical_cluster_members WHERE cluster_id = $1 ORDER BY server_id;

-- name: CountClusterMembers :one
SELECT count(*) FROM logical_cluster_members WHERE cluster_id = $1;

-- name: UpsertClusterMember :exec
INSERT INTO logical_cluster_members (cluster_id, server_id, roles)
VALUES ($1, $2, $3)
ON CONFLICT (cluster_id, server_id) DO UPDATE SET roles = EXCLUDED.roles;

-- name: DeleteClusterMember :execrows
DELETE FROM logical_cluster_members WHERE cluster_id = $1 AND server_id = $2;

-- name: SetClusterMemberRoles :execrows
UPDATE logical_cluster_members SET roles = $3 WHERE cluster_id = $1 AND server_id = $2;

-- name: ListClustersOfServer :many
SELECT c.id, c.name, m.roles
FROM logical_cluster_members m
JOIN logical_clusters c ON c.id = m.cluster_id
WHERE m.server_id = $1
ORDER BY c.name;

-- name: GetServersByIDs :many
SELECT id, name, status, maintenance_until
FROM servers
WHERE id = ANY(@ids::uuid[])
ORDER BY name;

-- name: ListServersWithLabels :many
-- All servers with their labels as JSON object (target resolution by selector).
SELECT s.id, s.name, s.status, s.maintenance_until,
       COALESCE((SELECT jsonb_object_agg(l.key, l.value) FROM server_labels l WHERE l.server_id = s.id), '{}')::jsonb AS labels
FROM servers s
ORDER BY s.name;

-- name: ClusterFiringAlerts :many
-- Number of firing alerts per member server.
SELECT a.server_id, count(*)::integer AS firing
FROM alerts a
JOIN logical_cluster_members m ON m.server_id = a.server_id AND m.cluster_id = $1
WHERE a.state = 'firing'
GROUP BY a.server_id;

-- ---------------------------------------------------------------- config items

-- name: CreateConfigItem :one
INSERT INTO cluster_config_items (id, cluster_id, name, kind, spec, roles, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: UpdateConfigItem :one
-- Optimistic concurrency: only updates when @expected_version matches.
UPDATE cluster_config_items
SET name = $3, spec = $4, roles = $5, updated_by = $6, version = version + 1, updated_at = now()
WHERE id = $1 AND cluster_id = $2 AND version = @expected_version
RETURNING *;

-- name: GetConfigItem :one
SELECT * FROM cluster_config_items WHERE id = $1;

-- name: ListConfigItems :many
SELECT * FROM cluster_config_items WHERE cluster_id = $1 ORDER BY kind, name;

-- name: ListClustersDueForDriftCheck :many
-- Periodic drift check (drift.check_interval): clusters with configuration
-- items whose newest drift report is older than checked_before (or that
-- have none).
SELECT i.cluster_id
FROM cluster_config_items i
LEFT JOIN drift_reports r ON r.cluster_id = i.cluster_id
GROUP BY i.cluster_id
HAVING max(r.checked_at) IS NULL OR max(r.checked_at) < sqlc.arg(checked_before)::timestamptz
ORDER BY i.cluster_id;

-- name: CountConfigItems :one
SELECT count(*) FROM cluster_config_items WHERE cluster_id = $1;

-- name: DeleteConfigItem :execrows
DELETE FROM cluster_config_items WHERE id = $1 AND cluster_id = $2;

-- ---------------------------------------------------------------- drift

-- name: UpsertDriftReport :exec
INSERT INTO drift_reports (cluster_id, server_id, item_id, item_version, in_sync, observed, diff, error, checked_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())
ON CONFLICT (item_id, server_id) DO UPDATE
SET item_version = EXCLUDED.item_version, in_sync = EXCLUDED.in_sync, observed = EXCLUDED.observed,
    diff = EXCLUDED.diff, error = EXCLUDED.error, checked_at = EXCLUDED.checked_at;

-- name: ListDriftReports :many
SELECT r.*, i.name AS item_name, i.kind AS item_kind, i.version AS current_version, s.name AS server_name
FROM drift_reports r
JOIN cluster_config_items i ON i.id = r.item_id
JOIN servers s ON s.id = r.server_id
WHERE r.cluster_id = $1
ORDER BY s.name, i.kind, i.name;

-- name: DeleteDriftReportsOfNonMembers :execrows
-- Removes reports of servers that left the cluster.
DELETE FROM drift_reports r
WHERE r.cluster_id = $1
  AND NOT EXISTS (SELECT 1 FROM logical_cluster_members m WHERE m.cluster_id = r.cluster_id AND m.server_id = r.server_id);
