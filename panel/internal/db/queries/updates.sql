-- name: UpsertServerUpdates :exec
-- Stores the result of a successful refresh.
INSERT INTO server_updates (server_id, manager, updates, security_count, total_count, security_info_available,
                            reboot_required, reboot_reasons, refreshed_at, refresh_error, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, '', now())
ON CONFLICT (server_id) DO UPDATE
SET manager = EXCLUDED.manager, updates = EXCLUDED.updates, security_count = EXCLUDED.security_count,
    total_count = EXCLUDED.total_count, security_info_available = EXCLUDED.security_info_available,
    reboot_required = EXCLUDED.reboot_required, reboot_reasons = EXCLUDED.reboot_reasons,
    refreshed_at = EXCLUDED.refreshed_at, refresh_error = '', updated_at = now();

-- name: SetServerRebootStatus :exec
INSERT INTO server_updates (server_id, reboot_required, reboot_reasons, updated_at)
VALUES ($1, $2, $3, now())
ON CONFLICT (server_id) DO UPDATE
SET reboot_required = EXCLUDED.reboot_required, reboot_reasons = EXCLUDED.reboot_reasons, updated_at = now();

-- name: SetServerRefreshError :exec
INSERT INTO server_updates (server_id, refresh_error, updated_at)
VALUES ($1, $2, now())
ON CONFLICT (server_id) DO UPDATE SET refresh_error = EXCLUDED.refresh_error, updated_at = now();

-- name: SetServerLastUpgrade :exec
INSERT INTO server_updates (server_id, last_upgrade, updated_at)
VALUES ($1, $2, now())
ON CONFLICT (server_id) DO UPDATE SET last_upgrade = EXCLUDED.last_upgrade, updated_at = now();

-- name: GetServerUpdates :one
SELECT * FROM server_updates WHERE server_id = $1;

-- name: ListServerUpdates :many
-- All servers with their (possibly missing) update state.
SELECT s.id AS server_id, s.name AS server_name, s.status AS server_status,
       COALESCE(u.manager, '')::text AS manager,
       COALESCE(u.updates, '[]')::jsonb AS updates,
       COALESCE(u.security_count, 0)::integer AS security_count,
       COALESCE(u.total_count, 0)::integer AS total_count,
       COALESCE(u.security_info_available, false)::boolean AS security_info_available,
       COALESCE(u.reboot_required, false)::boolean AS reboot_required,
       COALESCE(u.reboot_reasons, '[]')::jsonb AS reboot_reasons,
       u.refreshed_at,
       COALESCE(u.refresh_error, '')::text AS refresh_error,
       u.last_upgrade
FROM servers s
LEFT JOIN server_updates u ON u.server_id = s.id
ORDER BY s.name;

-- name: ListRefreshCandidates :many
-- Online servers ordered by the time of their last refresh attempt (successful
-- or not; never attempted first).
SELECT s.id, s.name, u.refreshed_at, u.updated_at AS last_attempt_at
FROM servers s
LEFT JOIN server_updates u ON u.server_id = s.id
WHERE s.status = 'online'
ORDER BY u.updated_at NULLS FIRST, s.id;

-- name: CountServersWithSecurityUpdates :one
-- Servers whose last refresh reported pending security updates (metric
-- zenitdeck_servers_security_updates_pending).
SELECT count(*)::bigint FROM server_updates WHERE security_count > 0;
