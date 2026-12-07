-- name: InsertAgentEvent :exec
INSERT INTO agent_events (server_id, time, kind, message, details) VALUES ($1, $2, $3, $4, $5);

-- name: PruneAgentEvents :execrows
-- Keeps the newest sqlc.arg(keep) (>= 1) events of a server.
DELETE FROM agent_events AS d
WHERE d.server_id = sqlc.arg(server_id)::uuid AND d.id < COALESCE((
    SELECT e.id FROM agent_events AS e WHERE e.server_id = sqlc.arg(server_id)::uuid
    ORDER BY e.id DESC OFFSET sqlc.arg(keep)::int - 1 LIMIT 1
), 0);

-- name: ListAgentEvents :many
-- Newest events of a server first.
SELECT * FROM agent_events WHERE server_id = $1 ORDER BY id DESC LIMIT $2;
