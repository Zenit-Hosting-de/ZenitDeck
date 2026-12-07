-- Alerting (panel/internal/alerts). See migrations/00008_alerts.sql.

-- ---------------------------------------------------------------- rules

-- name: ListAlertRules :many
SELECT * FROM alert_rules ORDER BY name;

-- name: GetAlertRule :one
SELECT * FROM alert_rules WHERE id = $1;

-- name: CountAlertRules :one
SELECT count(*) FROM alert_rules;

-- name: CreateAlertRule :one
INSERT INTO alert_rules (
    id, name, description, scope, condition_kind, condition, severity,
    repeat_interval_seconds, enabled, send_resolved, created_by
) VALUES (
    @id, @name, @description, @scope, @condition_kind, @condition, @severity,
    @repeat_interval_seconds, @enabled, @send_resolved, @created_by
)
RETURNING *;

-- name: UpdateAlertRule :one
UPDATE alert_rules
SET name = @name, description = @description, scope = @scope, condition_kind = @condition_kind,
    condition = @condition, severity = @severity, repeat_interval_seconds = @repeat_interval_seconds,
    enabled = @enabled, send_resolved = @send_resolved, updated_at = now()
WHERE id = @id
RETURNING *;

-- name: DeleteAlertRule :execrows
DELETE FROM alert_rules WHERE id = $1;

-- name: ListAlertRuleChannels :many
SELECT * FROM alert_rule_channels ORDER BY rule_id, channel_id;

-- name: ListChannelIDsForRule :many
SELECT channel_id FROM alert_rule_channels WHERE rule_id = $1 ORDER BY channel_id;

-- name: DeleteAlertRuleChannels :exec
DELETE FROM alert_rule_channels WHERE rule_id = $1;

-- name: InsertAlertRuleChannels :exec
INSERT INTO alert_rule_channels (rule_id, channel_id)
SELECT @rule_id::uuid, unnest(@channel_ids::uuid[]);

-- ---------------------------------------------------------------- channels

-- name: ListAlertChannels :many
SELECT * FROM alert_channels ORDER BY name;

-- name: GetAlertChannel :one
SELECT * FROM alert_channels WHERE id = $1;

-- name: CountAlertChannels :one
SELECT count(*) FROM alert_channels;

-- name: CountAlertChannelsByIDs :one
SELECT count(*) FROM alert_channels WHERE id = ANY(@ids::uuid[]);

-- name: CreateAlertChannel :one
INSERT INTO alert_channels (id, name, kind, enabled, config, secret_enc)
VALUES (@id, @name, @kind, @enabled, @config, @secret_enc)
RETURNING *;

-- name: UpdateAlertChannel :one
UPDATE alert_channels
SET name = @name, enabled = @enabled, config = @config, secret_enc = @secret_enc, updated_at = now()
WHERE id = @id
RETURNING *;

-- name: DeleteAlertChannel :execrows
DELETE FROM alert_channels WHERE id = $1;

-- ---------------------------------------------------------------- alerts

-- name: ListOpenAlerts :many
SELECT * FROM alerts WHERE state IN ('pending', 'firing') ORDER BY started_at;

-- name: InsertAlert :one
INSERT INTO alerts (
    id, rule_id, server_id, fingerprint, state, severity, started_at, firing_at,
    last_seen_at, suppressed, value, details
) VALUES (
    @id, @rule_id, @server_id, @fingerprint, @state, @severity, @started_at, @firing_at,
    @last_seen_at, @suppressed, @value, @details
)
RETURNING *;

-- name: UpdateAlert :one
-- Writes the evaluator owned fields of an open alert.
UPDATE alerts
SET state = @state, severity = @severity, firing_at = @firing_at, resolved_at = @resolved_at,
    last_notified_at = @last_notified_at, notify_count = @notify_count, last_seen_at = @last_seen_at,
    suppressed = @suppressed, value = @value, details = @details
WHERE id = @id AND state IN ('pending', 'firing')
RETURNING *;

-- name: DeletePendingAlert :execrows
DELETE FROM alerts WHERE id = $1 AND state = 'pending';

-- name: GetAlertView :one
SELECT sqlc.embed(a), r.name AS rule_name, s.name AS server_name
FROM alerts a
JOIN alert_rules r ON r.id = a.rule_id
JOIN servers s ON s.id = a.server_id
WHERE a.id = $1;

-- name: ListAlertsView :many
-- Newest first; keyset pagination on (started_at, id).
SELECT sqlc.embed(a), r.name AS rule_name, s.name AS server_name
FROM alerts a
JOIN alert_rules r ON r.id = a.rule_id
JOIN servers s ON s.id = a.server_id
WHERE (cardinality(@states::text[]) = 0 OR a.state = ANY(@states::text[]))
  AND (sqlc.narg('server_id')::uuid IS NULL OR a.server_id = sqlc.narg('server_id')::uuid)
  AND (sqlc.narg('rule_id')::uuid IS NULL OR a.rule_id = sqlc.narg('rule_id')::uuid)
  AND (sqlc.narg('before_started')::timestamptz IS NULL
       OR (a.started_at, a.id) < (sqlc.narg('before_started')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY a.started_at DESC, a.id DESC
LIMIT @max_rows;

-- name: AcknowledgeAlert :execrows
UPDATE alerts
SET acknowledged_by = @acknowledged_by, acknowledged_by_user_id = @acknowledged_by_user_id,
    acknowledged_at = @acknowledged_at, acknowledge_comment = @acknowledge_comment
WHERE id = @id AND state IN ('pending', 'firing') AND acknowledged_at IS NULL;

-- name: DeleteResolvedAlertsBefore :execrows
DELETE FROM alerts WHERE state = 'resolved' AND resolved_at < @before;

-- ---------------------------------------------------------------- silences

-- name: CreateAlertSilence :one
INSERT INTO alert_silences (id, rule_id, server_id, starts_at, ends_at, comment, created_by, created_by_user_id)
VALUES (@id, @rule_id, @server_id, @starts_at, @ends_at, @comment, @created_by, @created_by_user_id)
RETURNING *;

-- name: ListActiveAlertSilences :many
SELECT * FROM alert_silences WHERE starts_at <= @now AND ends_at > @now ORDER BY ends_at;

-- name: ListAlertSilences :many
SELECT * FROM alert_silences
WHERE @include_expired::boolean OR ends_at > @now
ORDER BY ends_at DESC
LIMIT @max_rows;

-- name: DeleteAlertSilence :execrows
DELETE FROM alert_silences WHERE id = $1;

-- name: DeleteAlertSilencesEndedBefore :execrows
DELETE FROM alert_silences WHERE ends_at < @before;

-- ---------------------------------------------------------------- evaluation inputs

-- name: ListAlertServers :many
-- Servers with what the evaluator needs. cpu_count comes from the stored
-- inventory (protojson field cpuCount), 0 when unknown.
SELECT id, name, status, last_seen_at, created_at,
       COALESCE(CASE WHEN jsonb_typeof(inventory -> 'cpuCount') = 'number'
                     THEN (inventory ->> 'cpuCount')::integer END, 0)::integer AS cpu_count
FROM servers
ORDER BY name;

-- name: ListAlertClusterMembers :many
-- Logical cluster memberships for rules scoped to a cluster.
SELECT cluster_id, server_id, roles FROM logical_cluster_members ORDER BY cluster_id, server_id;

-- name: AlertLatestMetrics :many
-- Newest 1 minute aggregate per server not older than @since.
SELECT DISTINCT ON (server_id)
       server_id,
       bucket::timestamptz            AS bucket,
       COALESCE(cpu, 0)::float8       AS cpu,
       COALESCE(load1, 0)::float8     AS load1,
       COALESCE(mem_total, 0)::float8 AS mem_total,
       COALESCE(mem_used, 0)::float8  AS mem_used,
       COALESCE(swap_total, 0)::float8 AS swap_total,
       COALESCE(swap_used, 0)::float8 AS swap_used,
       COALESCE(net_rx, 0)::float8    AS net_rx,
       COALESCE(net_tx, 0)::float8    AS net_tx
FROM server_metrics_1m
WHERE bucket >= @since
ORDER BY server_id, bucket DESC;

-- name: AlertLatestDiskUsage :many
-- Newest used percentage per filesystem not older than @since.
SELECT DISTINCT ON (server_id, mountpoint)
       server_id,
       mountpoint,
       time,
       COALESCE(used::float8 * 100 / NULLIF(total, 0), 0)::float8 AS used_percent
FROM server_disk_metrics
WHERE time >= @since
ORDER BY server_id, mountpoint, time DESC;
