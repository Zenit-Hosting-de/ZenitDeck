-- Maintenance mode of servers (panel/internal/maintenance).

-- name: SetServerMaintenance :one
UPDATE servers
SET maintenance_until = $2, maintenance_reason = $3, maintenance_set_by = $4
WHERE id = $1
RETURNING id, name, maintenance_until, maintenance_reason, maintenance_set_by;

-- name: ClearServerMaintenance :one
UPDATE servers
SET maintenance_until = NULL, maintenance_reason = '', maintenance_set_by = ''
WHERE id = $1
RETURNING id, name, maintenance_until, maintenance_reason, maintenance_set_by;

-- name: GetServerMaintenance :one
SELECT id, name, maintenance_until, maintenance_reason, maintenance_set_by FROM servers WHERE id = $1;

-- name: ListServersInMaintenance :many
-- Servers whose maintenance window is active at @at.
SELECT id, name, maintenance_until, maintenance_reason, maintenance_set_by
FROM servers
WHERE maintenance_until > @at::timestamptz
ORDER BY name;

-- name: ListExpiredMaintenance :many
-- Windows that ended before @at but were not cleared yet (Exit hooks pending).
SELECT id, name, maintenance_until, maintenance_reason, maintenance_set_by
FROM servers
WHERE maintenance_until IS NOT NULL AND maintenance_until <= @at::timestamptz
ORDER BY maintenance_until;
