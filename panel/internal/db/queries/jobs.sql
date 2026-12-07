-- name: InsertJob :one
-- Returns no row when a queued/running job with the same dedupe_key exists.
INSERT INTO jobs (id, kind, payload, run_at, max_attempts, on_lease_expiry, parent_id, dedupe_key,
                  created_by, created_by_user_id, target_kind, target_id)
VALUES ($1, $2, $3, COALESCE(sqlc.narg(run_at)::timestamptz, now()), $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (dedupe_key) WHERE dedupe_key IS NOT NULL AND state IN ('queued', 'running') DO NOTHING
RETURNING *;

-- name: GetActiveJobByDedupeKey :one
SELECT * FROM jobs WHERE dedupe_key = $1 AND state IN ('queued', 'running');

-- name: GetJob :one
SELECT * FROM jobs WHERE id = $1;

-- name: ClaimJob :one
-- Claims the oldest due queued job of one of the given kinds.
UPDATE jobs
SET state = 'running',
    attempts = attempts + 1,
    locked_by = sqlc.arg(locked_by)::text,
    locked_until = now() + sqlc.arg(lease_seconds)::float8 * interval '1 second',
    started_at = COALESCE(started_at, now()),
    error = ''
WHERE id = (
    SELECT j.id FROM jobs j
    WHERE j.state = 'queued' AND j.run_at <= now() AND j.kind = ANY (sqlc.arg(kinds)::text[])
    ORDER BY j.run_at, j.id
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: RenewJobLease :execrows
UPDATE jobs
SET locked_until = now() + sqlc.arg(lease_seconds)::float8 * interval '1 second'
WHERE id = sqlc.arg(id) AND state = 'running' AND locked_by = sqlc.arg(locked_by)::text;

-- name: SucceedJob :execrows
UPDATE jobs
SET state = 'succeeded', finished_at = now(), result = sqlc.arg(result), locked_by = NULL, locked_until = NULL,
    percent = 100
WHERE id = sqlc.arg(id) AND state = 'running' AND locked_by = sqlc.arg(locked_by)::text;

-- name: FailJob :execrows
UPDATE jobs
SET state = 'failed', finished_at = now(), error = sqlc.arg(error), result = sqlc.arg(result),
    locked_by = NULL, locked_until = NULL
WHERE id = sqlc.arg(id) AND state = 'running' AND locked_by = sqlc.arg(locked_by)::text;

-- name: RetryJob :execrows
-- Puts a running job back into the queue with a delay (retryable error).
UPDATE jobs
SET state = 'queued', error = sqlc.arg(error), locked_by = NULL, locked_until = NULL,
    run_at = now() + sqlc.arg(delay_seconds)::float8 * interval '1 second'
WHERE id = sqlc.arg(id) AND state = 'running' AND locked_by = sqlc.arg(locked_by)::text;

-- name: ReleaseJob :execrows
-- Gives a running job back on shutdown without counting the attempt.
UPDATE jobs
SET state = 'queued', attempts = GREATEST(attempts - 1, 0), locked_by = NULL, locked_until = NULL, run_at = now()
WHERE id = sqlc.arg(id) AND state = 'running' AND locked_by = sqlc.arg(locked_by)::text;

-- name: CancelJob :one
-- Returns no row when the job does not exist or is already final.
UPDATE jobs
SET state = 'canceled', finished_at = now(), canceled_by = sqlc.arg(canceled_by), locked_until = NULL,
    error = 'canceled'
WHERE id = sqlc.arg(id) AND state IN ('queued', 'running')
RETURNING *;

-- name: RequeueExpiredJobs :many
-- Requeues running jobs whose lease expired, if their policy and attempts allow.
UPDATE jobs
SET state = 'queued', locked_by = NULL, locked_until = NULL, run_at = now(),
    error = 'lease expired (panel instance stopped while running)'
WHERE state = 'running' AND locked_until < now() AND on_lease_expiry = 'requeue' AND attempts < max_attempts
RETURNING id, kind;

-- name: FailExpiredJobs :many
UPDATE jobs
SET state = 'failed', finished_at = now(), locked_by = NULL, locked_until = NULL,
    error = 'lease expired (panel instance stopped while running); outcome unknown'
WHERE state = 'running' AND locked_until < now()
RETURNING id, kind;

-- name: SetJobProgress :exec
UPDATE jobs SET last_message = $2, percent = $3 WHERE id = $1;

-- name: NextQueuedWait :one
-- Seconds (database clock) until the earliest queued job of the given kinds is
-- due; no row when nothing is queued.
SELECT EXTRACT(EPOCH FROM (run_at - now()))::float8 AS wait_seconds FROM jobs
WHERE state = 'queued' AND kind = ANY (sqlc.arg(kinds)::text[])
ORDER BY run_at
LIMIT 1;

-- name: ListJobs :many
-- Newest first; keyset paging over the (time ordered, UUIDv7) id.
SELECT * FROM jobs
WHERE (sqlc.narg(target_kind)::text IS NULL OR target_kind = sqlc.narg(target_kind)::text)
  AND (sqlc.narg(target_id)::text IS NULL OR target_id = sqlc.narg(target_id)::text)
  AND (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind)::text)
  AND (sqlc.narg(parent_id)::uuid IS NULL OR parent_id = sqlc.narg(parent_id)::uuid)
  AND (cardinality(sqlc.arg(states)::text[]) = 0 OR state = ANY (sqlc.arg(states)::text[]))
  AND (sqlc.narg(before_id)::uuid IS NULL OR id < sqlc.narg(before_id)::uuid)
ORDER BY id DESC
LIMIT sqlc.arg(row_limit);

-- name: InsertJobEvent :one
INSERT INTO job_events (job_id, kind, state, message, percent)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListJobEvents :many
SELECT * FROM job_events
WHERE job_id = $1 AND seq > sqlc.arg(after_seq)::bigint
ORDER BY seq
LIMIT sqlc.arg(row_limit);

-- name: CountJobEvents :one
SELECT count(*) FROM job_events WHERE job_id = $1;

-- name: DeleteFinishedJobs :execrows
DELETE FROM jobs
WHERE state IN ('succeeded', 'failed', 'canceled') AND finished_at < sqlc.arg(before)::timestamptz
  AND parent_id IS NULL;

-- name: CountQueuedJobsByKind :many
-- Queued jobs per kind (metric zenitdeck_jobs_queued).
SELECT kind, count(*)::bigint AS queued FROM jobs WHERE state = 'queued' GROUP BY kind;

-- name: CancelQueuedJobsForTarget :many
-- Cancels the queued (also scheduled) jobs of a target, e.g. when a server is
-- deleted. Running jobs are left alone: they fail through the normal
-- disconnect path.
UPDATE jobs
SET state = 'canceled', finished_at = now(), canceled_by = sqlc.arg(canceled_by)::text,
    error = sqlc.arg(error)::text, locked_by = NULL, locked_until = NULL
WHERE target_kind = sqlc.arg(target_kind)::text AND target_id = sqlc.arg(target_id)::text AND state = 'queued'
RETURNING id, kind;
