-- name: CreateServer :one
INSERT INTO servers (id, name, agent_version, inventory)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetServer :one
SELECT * FROM servers WHERE id = $1;

-- name: LockServer :one
-- Locks the server row until the end of the transaction.
SELECT * FROM servers WHERE id = $1 FOR UPDATE;

-- name: ListServers :many
SELECT * FROM servers ORDER BY name;

-- name: ServerNameExists :one
SELECT EXISTS (SELECT 1 FROM servers WHERE name = $1);

-- name: SetServerOnline :execrows
UPDATE servers
SET status = 'online', last_seen_at = now(), agent_version = $2, inventory = $3, capabilities = $4
WHERE id = $1;

-- name: SetServerInventory :exec
UPDATE servers SET inventory = $2 WHERE id = $1;

-- name: TouchServer :exec
UPDATE servers SET last_seen_at = now() WHERE id = $1;

-- name: SetServerOffline :exec
UPDATE servers SET status = 'offline' WHERE id = $1;

-- name: SetAllServersOffline :exec
UPDATE servers SET status = 'offline' WHERE status = 'online';

-- name: DeleteServer :exec
DELETE FROM servers WHERE id = $1;

-- name: ListServerLabels :many
SELECT * FROM server_labels ORDER BY server_id, key;

-- name: ListLabelsForServer :many
SELECT * FROM server_labels WHERE server_id = $1 ORDER BY key;

-- name: DeleteServerLabels :exec
DELETE FROM server_labels WHERE server_id = $1;

-- name: InsertServerLabel :exec
INSERT INTO server_labels (server_id, key, value) VALUES ($1, $2, $3);
