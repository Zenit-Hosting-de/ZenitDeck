-- name: CreateUser :one
INSERT INTO users (id, username, display_name, password_hash, role)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetUserByUsername :one
SELECT * FROM users WHERE username = $1;

-- name: GetUser :one
SELECT * FROM users WHERE id = $1;

-- name: RecordLoginFailure :one
-- Counts a failed attempt and decides the lockout atomically from the current
-- row, so concurrent failures can never clear a lock another request has set.
-- The lock doubles with every failure past max_failed (capped at 2^10).
-- was_locked reports whether the account was already locked before this
-- failure (the row is locked first, so the transition unlocked -> locked is
-- seen by exactly one request; used for the admin notification).
WITH prev AS (
    SELECT u.id, (u.locked_until IS NOT NULL AND u.locked_until > sqlc.arg(now)::timestamptz) AS was_locked
    FROM users u WHERE u.id = sqlc.arg(id) FOR UPDATE
)
UPDATE users
SET failed_logins = users.failed_logins + 1,
    locked_until = CASE
        WHEN sqlc.arg(max_failed)::integer > 0 AND users.failed_logins + 1 >= sqlc.arg(max_failed)::integer
        THEN GREATEST(
            COALESCE(users.locked_until, sqlc.arg(now)::timestamptz),
            sqlc.arg(now)::timestamptz + make_interval(secs => sqlc.arg(lockout_base_seconds)::float8
                * power(2, LEAST(users.failed_logins + 1 - sqlc.arg(max_failed)::integer, 10))))
        ELSE users.locked_until
    END
FROM prev
WHERE users.id = prev.id
RETURNING users.failed_logins, users.locked_until, prev.was_locked;

-- name: RecordLoginSuccess :exec
UPDATE users SET failed_logins = 0, locked_until = NULL, last_login_at = now() WHERE id = $1;

-- name: UpsertUserTOTP :exec
INSERT INTO user_totp (user_id, secret_enc, confirmed_at)
VALUES ($1, $2, $3)
ON CONFLICT (user_id) DO UPDATE SET secret_enc = EXCLUDED.secret_enc, confirmed_at = EXCLUDED.confirmed_at, last_used_step = 0;

-- name: GetUserTOTP :one
SELECT * FROM user_totp WHERE user_id = $1;

-- name: MarkTOTPStepUsed :execrows
UPDATE user_totp SET last_used_step = $2 WHERE user_id = $1 AND last_used_step < $2;

-- name: CountUsers :one
SELECT count(*) FROM users;
