-- Backups (migration 00020_backups.sql, panel/internal/backups).

-- name: CreateBackupTarget :one
INSERT INTO backup_targets (id, name, endpoint, bucket, prefix, region, path_style, access_key_hint, creds_enc, created_by, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)
RETURNING *;

-- name: GetBackupTarget :one
SELECT * FROM backup_targets WHERE id = $1;

-- name: ListBackupTargets :many
SELECT t.*, (SELECT count(*) FROM backup_jobs j WHERE j.target_id = t.id)::int AS job_count
FROM backup_targets t
ORDER BY t.name;

-- name: UpdateBackupTarget :one
-- Optimistic locking: no row when version does not match.
UPDATE backup_targets
SET name = $3, endpoint = $4, bucket = $5, prefix = $6, region = $7, path_style = $8,
    access_key_hint = $9, creds_enc = $10, updated_by = $11,
    version = version + 1, updated_at = now()
WHERE id = $1 AND version = $2
RETURNING *;

-- name: DeleteBackupTarget :execrows
DELETE FROM backup_targets WHERE id = $1;

-- name: CountBackupJobsForTarget :one
SELECT count(*)::int FROM backup_jobs WHERE target_id = $1;

-- name: CreateBackupJob :one
INSERT INTO backup_jobs (id, name, description, enabled, target_id, server_id, cluster_id, cluster_role,
                         sources, db_secrets_enc, key_enc, engine, schedule, timezone, retention,
                         restore_test_enabled, restore_test_schedule, next_run_at, next_restore_test_at,
                         created_by, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $20)
RETURNING *;

-- name: GetBackupJob :one
SELECT * FROM backup_jobs WHERE id = $1;

-- name: GetBackupJobForUpdate :one
SELECT * FROM backup_jobs WHERE id = $1 FOR UPDATE;

-- name: ListBackupJobs :many
SELECT j.*, t.name AS target_name,
       coalesce(s.name, '') AS server_name, coalesce(c.name, '') AS cluster_name
FROM backup_jobs j
JOIN backup_targets t ON t.id = j.target_id
LEFT JOIN servers s ON s.id = j.server_id
LEFT JOIN logical_clusters c ON c.id = j.cluster_id
WHERE (sqlc.narg(server_id)::uuid IS NULL OR j.server_id = sqlc.narg(server_id)::uuid
       OR j.cluster_id IN (SELECT m.cluster_id FROM logical_cluster_members m WHERE m.server_id = sqlc.narg(server_id)::uuid))
  AND (sqlc.narg(cluster_id)::uuid IS NULL OR j.cluster_id = sqlc.narg(cluster_id)::uuid)
ORDER BY j.name;

-- name: UpdateBackupJob :one
UPDATE backup_jobs
SET name = $3, description = $4, enabled = $5, target_id = $6, server_id = $7, cluster_id = $8,
    cluster_role = $9, sources = $10, db_secrets_enc = $11, engine = $12, schedule = $13,
    timezone = $14, retention = $15, restore_test_enabled = $16, restore_test_schedule = $17,
    next_run_at = $18, next_restore_test_at = $19, updated_by = $20,
    version = version + 1, updated_at = now()
WHERE id = $1 AND version = $2
RETURNING *;

-- name: DeleteBackupJob :execrows
DELETE FROM backup_jobs WHERE id = $1;

-- name: ClaimDueBackupJobs :many
-- Jobs whose backup is due; locked until the caller's transaction ends.
SELECT * FROM backup_jobs
WHERE enabled AND next_run_at IS NOT NULL AND next_run_at <= $1
ORDER BY next_run_at
LIMIT $2
FOR UPDATE SKIP LOCKED;

-- name: ClaimDueRestoreTests :many
SELECT * FROM backup_jobs
WHERE enabled AND restore_test_enabled AND next_restore_test_at IS NOT NULL AND next_restore_test_at <= $1
ORDER BY next_restore_test_at
LIMIT $2
FOR UPDATE SKIP LOCKED;

-- name: SetBackupJobNextRun :exec
UPDATE backup_jobs SET next_run_at = $2 WHERE id = $1;

-- name: SetBackupJobNextRestoreTest :exec
UPDATE backup_jobs SET next_restore_test_at = $2 WHERE id = $1;

-- name: ListBackupClusterServers :many
-- Members of a logical cluster (optionally with a role).
SELECT s.id, s.name
FROM logical_cluster_members m
JOIN servers s ON s.id = m.server_id
WHERE m.cluster_id = $1 AND ($2::text = '' OR $2::text = ANY (m.roles))
ORDER BY s.name;

-- name: UpsertBackupRepository :one
INSERT INTO backup_repositories (job_id, server_id, repo_id)
VALUES ($1, $2, $3)
ON CONFLICT (job_id, server_id) DO UPDATE SET updated_at = backup_repositories.updated_at
RETURNING *;

-- name: SetBackupRepositoryEngine :exec
UPDATE backup_repositories SET engine = $3, updated_at = now()
WHERE job_id = $1 AND server_id = $2 AND engine = '';

-- name: SetBackupRepositorySnapshot :exec
UPDATE backup_repositories SET last_snapshot_id = $3, last_snapshot_at = $4, updated_at = now()
WHERE job_id = $1 AND server_id = $2;

-- name: CreateBackupRun :one
INSERT INTO backup_runs (id, job_id, server_id, server_name, kind, trigger, snapshot_id, params, requested_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: GetBackupRun :one
SELECT * FROM backup_runs WHERE id = $1;

-- name: SetBackupRunQueueJob :exec
UPDATE backup_runs SET job_queue_id = $2 WHERE id = $1;

-- name: StartBackupRun :execrows
UPDATE backup_runs SET status = 'running', started_at = now()
WHERE id = $1 AND status IN ('queued', 'running');

-- name: FinishBackupRun :exec
UPDATE backup_runs
SET status = $2, snapshot_id = $3, engine = $4, files = $5, bytes = $6, stored_bytes = $7,
    warnings = $8, checks = $9, error = $10, finished_at = now()
WHERE id = $1;

-- name: ListBackupRuns :many
SELECT r.*, j.name AS job_name
FROM backup_runs r
JOIN backup_jobs j ON j.id = r.job_id
WHERE (sqlc.narg(job_id)::uuid IS NULL OR r.job_id = sqlc.narg(job_id)::uuid)
  AND (sqlc.narg(server_id)::uuid IS NULL OR r.server_id = sqlc.narg(server_id)::uuid)
  AND (sqlc.narg(kind)::text IS NULL OR r.kind = sqlc.narg(kind)::text)
  AND (sqlc.narg(before_id)::uuid IS NULL OR (r.created_at, r.id) < (SELECT b.created_at, b.id FROM backup_runs b WHERE b.id = sqlc.narg(before_id)::uuid))
ORDER BY r.created_at DESC, r.id DESC
LIMIT sqlc.arg(max_rows);

-- name: LatestBackupRuns :many
-- Newest backup and restore test run of every job.
SELECT DISTINCT ON (r.job_id, r.kind) r.*
FROM backup_runs r
WHERE r.kind IN ('backup', 'restore_test')
ORDER BY r.job_id, r.kind, r.created_at DESC;

-- name: CountActiveBackupRuns :one
SELECT count(*)::int FROM backup_runs
WHERE job_id = $1 AND server_id = $2 AND kind = $3 AND status IN ('queued', 'running');

-- name: FailStaleBackupRuns :many
-- Runs whose queue job ended without the handler finishing them (panel
-- crash with lease policy fail). Returns the kinds of the failed runs.
UPDATE backup_runs r
SET status = 'failed', error = 'outcome unknown (the panel stopped while the run was in progress)', finished_at = now()
FROM jobs q
WHERE r.job_queue_id = q.id AND r.status IN ('queued', 'running') AND q.state IN ('failed', 'canceled', 'succeeded')
RETURNING r.kind;

-- name: ListScheduledBackupJobsLastSuccess :many
-- Enabled scheduled jobs with the time of their last successful backup (the
-- creation time when there is none), for zenitdeck_backup_jobs_overdue.
SELECT j.id, j.name, j.schedule, j.timezone,
       COALESCE((SELECT max(r.finished_at) FROM backup_runs r
                 WHERE r.job_id = j.id AND r.kind = 'backup' AND r.status = 'succeeded'), j.created_at)::timestamptz AS last_success_at
FROM backup_jobs j
WHERE j.enabled AND j.schedule <> ''
ORDER BY j.name;
