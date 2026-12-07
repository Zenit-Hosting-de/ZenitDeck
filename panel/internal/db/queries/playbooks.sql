-- name: ListPlaybooks :many
SELECT * FROM playbooks ORDER BY name;

-- name: GetPlaybook :one
SELECT * FROM playbooks WHERE id = $1;

-- name: CountPlaybooks :one
SELECT count(*) FROM playbooks;

-- name: CreatePlaybook :one
INSERT INTO playbooks (id, name, title, description, destructive, definition, created_by, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
RETURNING *;

-- name: UpdatePlaybook :one
UPDATE playbooks
SET name = $2, title = $3, description = $4, destructive = $5, definition = $6, updated_by = $7, updated_at = now()
WHERE id = $1
RETURNING *;

-- name: DeletePlaybook :execrows
DELETE FROM playbooks WHERE id = $1;

-- name: CreatePlaybookRun :one
INSERT INTO playbook_runs (id, playbook_id, playbook_name, builtin, destructive, definition, params, target,
                           include_maintenance, plan, server_count, expires_at, created_by, created_by_user_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING *;

-- name: GetPlaybookRun :one
SELECT * FROM playbook_runs WHERE id = $1;

-- name: GetPlaybookRunForUpdate :one
SELECT * FROM playbook_runs WHERE id = $1 FOR UPDATE;

-- name: ListPlaybookRuns :many
-- Runs (newest first), optionally of one playbook. Plans that were never run
-- are left out.
SELECT * FROM playbook_runs
WHERE status <> 'planned' AND status <> 'expired'
  AND (sqlc.narg(playbook_id)::uuid IS NULL OR playbook_id = sqlc.narg(playbook_id)::uuid)
ORDER BY created_at DESC
LIMIT @lim;

-- name: StartPlaybookRun :execrows
-- Marks a plan as running (before its rollout is started, so that the steps
-- exist when the rollout runner begins).
UPDATE playbook_runs
SET status = 'running', started_at = now()
WHERE id = $1 AND status = 'planned' AND expires_at > now();

-- name: SetPlaybookRunRollout :exec
UPDATE playbook_runs SET rollout_id = $2 WHERE id = $1;

-- name: RevertPlaybookRunStart :exec
-- The rollout could not be started: back to planned, steps removed.
UPDATE playbook_runs
SET status = 'planned', started_at = NULL, rollout_id = NULL
WHERE id = $1 AND status = 'running';

-- name: DeletePlaybookRunSteps :exec
DELETE FROM playbook_run_steps WHERE run_id = $1;

-- name: ListRunningPlaybookRuns :many
SELECT * FROM playbook_runs WHERE status = 'running' ORDER BY started_at LIMIT @lim;

-- name: FinishPlaybookRun :execrows
UPDATE playbook_runs
SET status = $2, error = $3, finished_at = now()
WHERE id = $1 AND status = 'running';

-- name: ExpirePlaybookPlans :execrows
UPDATE playbook_runs SET status = 'expired'
WHERE status = 'planned' AND expires_at < now();

-- name: DeleteExpiredPlaybookPlans :execrows
-- Expired plans carry no history; they are removed after a grace period.
DELETE FROM playbook_runs
WHERE status = 'expired' AND expires_at < @before;

-- name: CreatePlaybookRunStep :exec
INSERT INTO playbook_run_steps (run_id, server_id, server_name, idx, step_id, name, kind, action, continue_on_error, status, error)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11);

-- name: ListPlaybookRunSteps :many
SELECT * FROM playbook_run_steps WHERE run_id = $1 ORDER BY server_name, server_id, idx;

-- name: ListPlaybookRunServerSteps :many
SELECT * FROM playbook_run_steps WHERE run_id = $1 AND server_id = $2 ORDER BY idx;

-- name: StartPlaybookRunStep :execrows
UPDATE playbook_run_steps
SET status = 'running', started_at = now(), error = ''
WHERE run_id = $1 AND server_id = $2 AND idx = $3 AND status = 'pending';

-- name: FinishPlaybookRunStep :exec
UPDATE playbook_run_steps
SET status = $4, error = $5, result = $6, finished_at = now(),
    started_at = COALESCE(started_at, now())
WHERE run_id = $1 AND server_id = $2 AND idx = $3;

-- name: ResetFailedPlaybookRunSteps :execrows
-- Retry of a server (rollout resumed with retry_failed): failed and skipped
-- (after a failure) steps become pending again.
UPDATE playbook_run_steps
SET status = 'pending', error = '', result = NULL, started_at = NULL, finished_at = NULL
WHERE run_id = $1 AND server_id = $2 AND status IN ('failed', 'skipped') AND error <> '';
