-- Gameserver instances (migration 00019, panel/internal/gameservers).

-- name: InsertGameserverInstance :one
INSERT INTO gameserver_instances (id, server_id, name, template_id, game_version, settings, secret_keys, ports, state, job_id,
                                  created_by, created_by_user_id)
VALUES (sqlc.arg(id), sqlc.arg(server_id), sqlc.arg(name), sqlc.arg(template_id), sqlc.arg(game_version), sqlc.arg(settings),
        sqlc.arg(secret_keys), sqlc.arg(ports), 'installing', sqlc.narg(job_id), sqlc.arg(created_by), sqlc.narg(created_by_user_id))
RETURNING *;

-- name: GetGameserverInstance :one
SELECT * FROM gameserver_instances WHERE id = $1;

-- name: GetGameserverInstanceForUpdate :one
SELECT * FROM gameserver_instances WHERE id = $1 FOR UPDATE;

-- name: ListGameserverInstances :many
SELECT * FROM gameserver_instances
WHERE (sqlc.narg(server_id)::uuid IS NULL OR server_id = sqlc.narg(server_id))
ORDER BY name, server_id;

-- name: ListGameserverPortsOnServer :many
SELECT id, name, ports FROM gameserver_instances WHERE server_id = $1;

-- name: CountGameserverInstancesOnServer :one
SELECT count(*) FROM gameserver_instances WHERE server_id = $1;

-- name: SetGameserverInstanceState :one
UPDATE gameserver_instances
SET state = sqlc.arg(state), error = sqlc.arg(error), job_id = COALESCE(sqlc.narg(job_id), job_id), updated_at = now()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: SetGameserverInstanceInstalled :one
UPDATE gameserver_instances
SET state = 'installed', error = '', game_version = sqlc.arg(game_version), installed_build = sqlc.arg(installed_build),
    settings = sqlc.arg(settings), secret_keys = sqlc.arg(secret_keys), ports = sqlc.arg(ports),
    status = sqlc.arg(status), status_at = now(),
    update_available = CASE WHEN latest_build <> '' AND sqlc.arg(installed_build)::text <> '' THEN latest_build <> sqlc.arg(installed_build)::text ELSE false END,
    updated_at = now()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: SetGameserverInstanceStatus :one
UPDATE gameserver_instances
SET status = sqlc.arg(status), status_at = now(), players_online = sqlc.narg(players_online), players_max = sqlc.narg(players_max),
    installed_build = CASE WHEN sqlc.arg(installed_build)::text <> '' THEN sqlc.arg(installed_build)::text ELSE installed_build END
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: UpdateGameserverInstanceSettings :one
UPDATE gameserver_instances
SET settings = sqlc.arg(settings), secret_keys = sqlc.arg(secret_keys), ports = sqlc.arg(ports),
    version = version + 1, updated_at = now()
WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version)
RETURNING *;

-- name: SetGameserverBuildCheck :one
UPDATE gameserver_instances
SET installed_build = CASE WHEN sqlc.arg(installed_build)::text <> '' THEN sqlc.arg(installed_build)::text ELSE installed_build END,
    latest_build = sqlc.arg(latest_build), update_available = sqlc.arg(update_available), update_checked_at = now()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: DeleteGameserverInstance :one
DELETE FROM gameserver_instances WHERE id = $1 RETURNING *;

-- name: FailStaleGameserverInstances :many
-- Instances left in a transitional state whose job ended (or was removed)
-- without the handler finishing them: panel restart during the job (lease
-- policy fail) or a canceled job. The state condition keeps a result the
-- handler stored first.
UPDATE gameserver_instances g
SET state = CASE g.state WHEN 'installing' THEN 'install_failed' WHEN 'updating' THEN 'update_failed' ELSE 'uninstall_failed' END,
    error = 'outcome unknown: the job ended before the operation finished (panel restart or canceled job); check the server and retry',
    updated_at = now()
WHERE g.state IN ('installing', 'updating', 'uninstalling')
  AND NOT EXISTS (SELECT 1 FROM jobs q WHERE q.id = g.job_id AND q.state IN ('queued', 'running'))
RETURNING g.id, g.state;
