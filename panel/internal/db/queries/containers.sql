-- Compose stacks and deployments (migration 00016, panel/internal/containers).

-- name: InsertComposeStack :one
INSERT INTO compose_stacks (id, name, description, compose_yaml, env_enc, env_keys, target_server_ids, privileged, created_by, updated_by)
VALUES (sqlc.arg(id), sqlc.arg(name), sqlc.arg(description), sqlc.arg(compose_yaml), sqlc.narg(env_enc), sqlc.arg(env_keys),
        sqlc.arg(target_server_ids), sqlc.arg(privileged), sqlc.arg(created_by), sqlc.arg(created_by))
RETURNING *;

-- name: GetComposeStack :one
SELECT * FROM compose_stacks WHERE id = $1;

-- name: GetComposeStackForUpdate :one
SELECT * FROM compose_stacks WHERE id = $1 FOR UPDATE;

-- name: ListComposeStacks :many
SELECT * FROM compose_stacks ORDER BY name;

-- name: CountComposeStacks :one
SELECT count(*) FROM compose_stacks;

-- name: UpdateComposeStack :one
UPDATE compose_stacks
SET description = sqlc.arg(description), compose_yaml = sqlc.arg(compose_yaml), env_enc = sqlc.narg(env_enc),
    env_keys = sqlc.arg(env_keys), target_server_ids = sqlc.arg(target_server_ids), privileged = sqlc.arg(privileged),
    version = version + 1, updated_by = sqlc.arg(updated_by), updated_at = now()
WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version)
RETURNING *;

-- name: DeleteComposeStack :one
DELETE FROM compose_stacks WHERE id = $1 RETURNING *;

-- name: UpsertComposeDeploymentPending :one
INSERT INTO compose_deployments (id, stack_id, server_id, state, stack_version, job_id, error, deployed_by, deployed_by_user_id)
VALUES (sqlc.arg(id), sqlc.arg(stack_id), sqlc.arg(server_id), 'pending', sqlc.arg(stack_version), sqlc.narg(job_id), '',
        sqlc.arg(deployed_by), sqlc.narg(deployed_by_user_id))
ON CONFLICT (stack_id, server_id) DO UPDATE
SET state = 'pending', stack_version = EXCLUDED.stack_version, job_id = EXCLUDED.job_id, error = '',
    deployed_by = EXCLUDED.deployed_by, deployed_by_user_id = EXCLUDED.deployed_by_user_id, updated_at = now()
RETURNING *;

-- name: SetComposeDeploymentState :one
UPDATE compose_deployments
SET state = sqlc.arg(state), error = sqlc.arg(error), updated_at = now(),
    last_deployed_at = CASE WHEN sqlc.arg(state)::text = 'deployed' THEN now() ELSE last_deployed_at END
WHERE stack_id = sqlc.arg(stack_id) AND server_id = sqlc.arg(server_id)
RETURNING *;

-- name: GetComposeDeployment :one
SELECT * FROM compose_deployments WHERE stack_id = $1 AND server_id = $2;

-- name: ListComposeDeployments :many
SELECT d.*, s.name AS stack_name
FROM compose_deployments d JOIN compose_stacks s ON s.id = d.stack_id
WHERE (sqlc.narg(stack_id)::uuid IS NULL OR d.stack_id = sqlc.narg(stack_id))
  AND (sqlc.narg(server_id)::uuid IS NULL OR d.server_id = sqlc.narg(server_id))
ORDER BY s.name, d.server_id;
