-- Workflows / staged rollouts (panel/internal/rollout).
-- See migrations/00007_rollouts.sql.

-- name: CreateWorkflow :one
INSERT INTO workflows (id, kind, name, target, action, plan, strategy, status, cluster_id,
                       include_maintenance, total_batches, created_by, created_by_user_id, confirmed_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9, $10, $11, $12, $13)
RETURNING *;

-- name: CreateWorkflowStep :exec
INSERT INTO workflow_steps (id, workflow_id, idx, batch, target_server_id, server_name, action, status, message)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: GetWorkflow :one
SELECT * FROM workflows WHERE id = $1;

-- name: GetWorkflowForUpdate :one
SELECT * FROM workflows WHERE id = $1 FOR UPDATE;

-- name: GetWorkflowRev :one
SELECT rev, status FROM workflows WHERE id = $1;

-- name: ListWorkflows :many
-- Newest first (ids are UUIDv7), keyset pagination by id.
SELECT * FROM workflows
WHERE (sqlc.narg('cluster_id')::uuid IS NULL OR cluster_id = sqlc.narg('cluster_id'))
  AND (cardinality(@statuses::text[]) = 0 OR status = ANY(@statuses::text[]))
  AND (sqlc.narg('before_id')::uuid IS NULL OR id < sqlc.narg('before_id'))
ORDER BY id DESC
LIMIT @lim;

-- name: ListActiveWorkflows :many
SELECT * FROM workflows WHERE status IN ('pending', 'running') ORDER BY created_at;

-- name: ListWorkflowSteps :many
SELECT * FROM workflow_steps WHERE workflow_id = $1 ORDER BY idx;

-- name: ActiveWorkflowsForServers :many
-- Unfinished workflows that still have open steps on one of the servers.
SELECT DISTINCT w.id, w.name
FROM workflows w
JOIN workflow_steps s ON s.workflow_id = w.id
WHERE w.status IN ('pending', 'running', 'paused', 'paused_on_failure')
  AND s.status IN ('pending', 'running')
  AND s.target_server_id = ANY(@server_ids::uuid[]);

-- name: SetWorkflowStatus :one
-- Generic status transition; only from one of @from_statuses.
UPDATE workflows
SET status = @status::text, error = @error::text, rev = rev + 1, updated_at = now(),
    finished_at = CASE WHEN @status::text IN ('succeeded', 'failed', 'aborted') THEN now() ELSE finished_at END,
    started_at = CASE WHEN @status::text = 'running' AND started_at IS NULL THEN now() ELSE started_at END
WHERE id = @id AND status = ANY(@from_statuses::text[])
RETURNING *;

-- name: SetWorkflowJob :exec
UPDATE workflows SET job_id = $2, rev = rev + 1, updated_at = now() WHERE id = $1;

-- name: SetWorkflowProgress :exec
UPDATE workflows SET current_batch = $2, failures = $3, rev = rev + 1, updated_at = now() WHERE id = $1;

-- name: ResetWorkflowFailures :exec
UPDATE workflows SET failures = 0, rev = rev + 1, updated_at = now() WHERE id = $1;

-- name: BumpWorkflowRev :exec
UPDATE workflows SET rev = rev + 1, updated_at = now() WHERE id = $1;

-- name: StartWorkflowStep :execrows
UPDATE workflow_steps
SET status = 'running', started_at = now(), finished_at = NULL, error = '', message = $2
WHERE id = $1 AND status IN ('pending', 'running');

-- name: SkipWorkflowStep :execrows
UPDATE workflow_steps
SET status = 'skipped', message = $2, finished_at = now()
WHERE id = $1 AND status IN ('pending', 'running');

-- name: SetWorkflowStepChildJob :exec
UPDATE workflow_steps SET child_job_id = $2 WHERE id = $1;

-- name: SetWorkflowStepMessage :exec
UPDATE workflow_steps SET message = $2 WHERE id = $1;

-- name: FinishWorkflowStep :execrows
-- Only a running step can finish (an aborted step stays aborted).
UPDATE workflow_steps
SET status = $2, error = $3, result = $4, message = $5, finished_at = now()
WHERE id = $1 AND status = 'running';

-- name: SetWorkflowStepHealth :exec
UPDATE workflow_steps SET health = $2 WHERE id = $1;

-- name: FailWorkflowStepHealth :execrows
UPDATE workflow_steps SET status = 'failed', error = $2, health = $3 WHERE id = $1 AND status = 'succeeded';

-- name: ResetFailedWorkflowSteps :execrows
-- Resume with retry: failed steps are executed again.
UPDATE workflow_steps
SET status = 'pending', error = '', message = '', result = NULL, health = NULL,
    child_job_id = NULL, started_at = NULL, finished_at = NULL
WHERE workflow_id = $1 AND status = 'failed';

-- name: AbortOpenWorkflowSteps :execrows
UPDATE workflow_steps
SET status = 'aborted', finished_at = now(), message = $2
WHERE workflow_id = $1 AND status IN ('pending', 'running');

-- name: DeleteFinishedWorkflows :execrows
-- Retention (rollout.retention): deletes up to max_rows workflows in a final
-- state (succeeded, failed, aborted) that finished before finished_before;
-- their steps are deleted by the foreign key cascade. Active workflows
-- (pending, running, paused, paused_on_failure) are never touched.
DELETE FROM workflows
WHERE id IN (
    SELECT w.id FROM workflows w
    WHERE w.status IN ('succeeded', 'failed', 'aborted')
      AND w.finished_at IS NOT NULL AND w.finished_at < sqlc.arg(finished_before)::timestamptz
    ORDER BY w.finished_at
    LIMIT sqlc.arg(max_rows)
);

-- name: CountActiveWorkflowsByStatus :many
-- Workflows that are not final, per status (metric zenitdeck_rollouts_active).
SELECT status, count(*)::bigint AS count FROM workflows
WHERE status IN ('pending', 'running', 'paused', 'paused_on_failure')
GROUP BY status;
