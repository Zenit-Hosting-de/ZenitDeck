-- Kubernetes monitoring and node management (panel/internal/k8s/k8smonitor,
-- panel/internal/k8s/nodes, alerts.K8sEvaluator). See
-- migrations/00015_k8s_monitoring.sql.

-- ---------------------------------------------------------------- metrics

-- name: InsertK8sMetrics :execrows
-- One collection of a cluster as parallel arrays (unnest in the select list
-- zips them). A collection written twice is ignored.
INSERT INTO k8s_metrics (
    time, k8s_cluster_id, scope, namespace, name, cpu_cores, memory_bytes,
    cpu_allocatable_cores, memory_allocatable_bytes, nodes_total, nodes_ready,
    pods_running, pods_failing, warning_events_per_minute
)
SELECT @time::timestamptz,
       @k8s_cluster_id::uuid,
       unnest(@scopes::text[]),
       unnest(@namespaces::text[]),
       unnest(@names::text[]),
       unnest(@cpu_cores::float8[]),
       unnest(@memory_bytes::bigint[]),
       unnest(@cpu_allocatable_cores::float8[]),
       unnest(@memory_allocatable_bytes::bigint[]),
       unnest(@nodes_total::integer[]),
       unnest(@nodes_ready::integer[]),
       unnest(@pods_running::integer[]),
       unnest(@pods_failing::integer[]),
       unnest(@warning_events_per_minute::float8[])
ON CONFLICT DO NOTHING;

-- name: TopK8sMetricObjects :many
-- The objects of a scope with samples in [from, to), highest average CPU
-- first (series selection when the caller names no objects).
SELECT namespace, name, avg(cpu_cores)::float8 AS cpu_avg
FROM k8s_metrics
WHERE k8s_cluster_id = @k8s_cluster_id AND scope = @scope
  AND time >= @from_time::timestamptz AND time < @to_time::timestamptz
GROUP BY namespace, name
ORDER BY cpu_avg DESC, namespace, name
LIMIT @max_objects;

-- name: RangeK8sMetrics :many
-- Buckets of step_seconds (aligned to the Unix epoch like time_bucket) per
-- object. objects holds node names or "<namespace>/<pod>"; empty = all.
SELECT date_bin(make_interval(secs => @step_seconds::float8), time,
                timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       namespace,
       name,
       avg(cpu_cores)::float8                 AS cpu_cores,
       avg(memory_bytes)::float8              AS memory_bytes,
       avg(cpu_allocatable_cores)::float8     AS cpu_allocatable_cores,
       avg(memory_allocatable_bytes)::float8  AS memory_allocatable_bytes,
       avg(nodes_ready)::float8               AS nodes_ready,
       avg(pods_running)::float8              AS pods_running,
       avg(pods_failing)::float8              AS pods_failing,
       avg(warning_events_per_minute)::float8 AS warning_events_per_minute
FROM k8s_metrics
WHERE k8s_cluster_id = @k8s_cluster_id AND scope = @scope
  AND time >= @from_time::timestamptz AND time < @to_time::timestamptz
  AND (cardinality(@objects::text[]) = 0
       OR (CASE WHEN namespace = '' THEN name ELSE namespace || '/' || name END) = ANY (@objects::text[]))
GROUP BY 1, 2, 3
ORDER BY 2, 3, 1
LIMIT @max_rows;

-- name: DeleteK8sMetricsBefore :execrows
DELETE FROM k8s_metrics WHERE time < $1;

-- ---------------------------------------------------------------- health

-- name: UpsertK8sClusterHealth :exec
INSERT INTO k8s_cluster_health (k8s_cluster_id, state, checked_at, health)
VALUES (@k8s_cluster_id, @state, @checked_at, @health)
ON CONFLICT (k8s_cluster_id) DO UPDATE
SET state = EXCLUDED.state, checked_at = EXCLUDED.checked_at, health = EXCLUDED.health;

-- name: GetK8sClusterHealth :one
SELECT * FROM k8s_cluster_health WHERE k8s_cluster_id = $1;

-- name: ListK8sClusterHealth :many
SELECT * FROM k8s_cluster_health ORDER BY k8s_cluster_id;

-- name: ListK8sClustersForMonitoring :many
SELECT id, name, status, agent_mode, distribution, version
FROM k8s_clusters
WHERE status <> 'pending'
ORDER BY name;

-- ---------------------------------------------------------------- nodes

-- name: ListK8sNodeServers :many
-- The servers linked to the nodes of a cluster with their status and newest
-- metrics sample (k8s node list).
SELECT m.node_name, m.role, s.id AS server_id, s.name AS server_name, s.status, s.last_seen_at,
       (lm.time IS NOT NULL)::bool                                    AS has_metrics,
       COALESCE(lm.time, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS metrics_time,
       COALESCE(lm.cpu, 0)::float8                                    AS cpu,
       COALESCE(lm.mem_total, 0)::bigint                              AS mem_total,
       COALESCE(lm.mem_used, 0)::bigint                               AS mem_used,
       COALESCE(lm.load1, 0)::float8                                  AS load1,
       COALESCE(lm.disk_used_percent_max, 0)::float8                  AS disk_used_percent_max
FROM k8s_memberships AS m
JOIN servers AS s ON s.id = m.server_id
LEFT JOIN LATERAL (
    SELECT sm.time, sm.cpu, sm.mem_total, sm.mem_used, sm.load1, sm.disk_used_percent_max
    FROM server_metrics AS sm
    WHERE sm.server_id = s.id AND sm.time > now() - interval '15 minutes'
    ORDER BY sm.time DESC
    LIMIT 1
) AS lm ON true
WHERE m.k8s_cluster_id = $1
ORDER BY m.node_name;

-- name: GetK8sClusterMode :one
SELECT id, name, agent_mode, status FROM k8s_clusters WHERE id = $1;

-- ---------------------------------------------------------------- alerts

-- name: ListOpenK8sAlerts :many
SELECT * FROM k8s_alerts WHERE state IN ('pending', 'firing') ORDER BY started_at, id;

-- name: InsertK8sAlert :exec
INSERT INTO k8s_alerts (
    id, rule, kind, k8s_cluster_id, object, fingerprint, state, severity, started_at,
    firing_at, last_seen_at, value, details
) VALUES (
    @id, @rule, @kind, @k8s_cluster_id, @object, @fingerprint, @state, @severity, @started_at,
    @firing_at, @last_seen_at, @value, @details
);

-- name: UpdateK8sAlert :execrows
UPDATE k8s_alerts
SET state = @state, severity = @severity, firing_at = @firing_at, resolved_at = @resolved_at,
    last_seen_at = @last_seen_at, last_notified_at = @last_notified_at, notify_count = @notify_count,
    value = @value, details = @details
WHERE id = @id;

-- name: DeleteK8sAlert :exec
DELETE FROM k8s_alerts WHERE id = $1;

-- name: DeleteResolvedK8sAlertsBefore :execrows
DELETE FROM k8s_alerts WHERE state = 'resolved' AND resolved_at < $1;

-- name: ListK8sAlertsForCluster :many
SELECT * FROM k8s_alerts
WHERE k8s_cluster_id = @k8s_cluster_id AND (state IN ('pending', 'firing') OR resolved_at > @resolved_after::timestamptz)
ORDER BY started_at DESC, id DESC
LIMIT @max_rows;
