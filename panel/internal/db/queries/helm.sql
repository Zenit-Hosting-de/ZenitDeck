-- Helm repositories, their cached indexes and the encrypted values of
-- install/upgrade jobs (migrations/00014_helm.sql).

-- name: CreateHelmRepository :one
INSERT INTO helm_repositories (id, name, url, credentials_enc, oci, created_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetHelmRepository :one
SELECT * FROM helm_repositories WHERE id = $1;

-- name: GetHelmRepositoryByName :one
SELECT * FROM helm_repositories WHERE name = $1;

-- name: ListHelmRepositories :many
SELECT r.*,
       COALESCE(i.digest, '')::text            AS index_digest,
       COALESCE(i.chart_count, 0)::integer     AS index_chart_count,
       COALESCE(i.version_count, 0)::integer   AS index_version_count,
       i.fetched_at                            AS index_fetched_at,
       i.last_attempt_at                       AS index_last_attempt_at,
       COALESCE(i.last_error, '')::text        AS index_last_error
FROM helm_repositories r
LEFT JOIN helm_repository_indexes i ON i.repository_id = r.id
ORDER BY r.name;

-- name: UpdateHelmRepository :one
UPDATE helm_repositories
SET name = $2, url = $3, credentials_enc = $4, updated_at = now()
WHERE id = $1
RETURNING *;

-- name: DeleteHelmRepository :one
DELETE FROM helm_repositories WHERE id = $1 RETURNING *;

-- name: GetHelmRepositoryIndex :one
SELECT * FROM helm_repository_indexes WHERE repository_id = $1;

-- name: GetHelmRepositoryIndexDigest :one
SELECT digest FROM helm_repository_indexes WHERE repository_id = $1;

-- name: SaveHelmRepositoryIndex :exec
INSERT INTO helm_repository_indexes (repository_id, content, digest, chart_count, version_count,
                                     fetched_at, last_attempt_at, last_error)
VALUES ($1, $2, $3, $4, $5, now(), now(), '')
ON CONFLICT (repository_id) DO UPDATE
SET content = EXCLUDED.content, digest = EXCLUDED.digest, chart_count = EXCLUDED.chart_count,
    version_count = EXCLUDED.version_count, fetched_at = now(), last_attempt_at = now(), last_error = '';

-- name: SetHelmRepositoryIndexError :exec
INSERT INTO helm_repository_indexes (repository_id, last_attempt_at, last_error)
VALUES ($1, now(), $2)
ON CONFLICT (repository_id) DO UPDATE
SET last_attempt_at = now(), last_error = EXCLUDED.last_error;

-- name: ClearHelmRepositoryIndex :exec
DELETE FROM helm_repository_indexes WHERE repository_id = $1;

-- name: InsertHelmOperationValues :exec
INSERT INTO helm_operation_values (job_id, values_enc) VALUES ($1, $2);

-- name: GetHelmOperationValues :one
SELECT values_enc FROM helm_operation_values WHERE job_id = $1;

-- name: DeleteHelmOperationValues :exec
DELETE FROM helm_operation_values WHERE job_id = $1;

-- name: DeleteOrphanedHelmOperationValues :execrows
-- Values of finished jobs (normally deleted by the job itself).
DELETE FROM helm_operation_values v
USING jobs j
WHERE j.id = v.job_id AND j.state IN ('succeeded', 'failed', 'canceled');
