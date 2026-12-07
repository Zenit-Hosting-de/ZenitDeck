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
UPDATE users
SET failed_logins = failed_logins + 1,
    locked_until = CASE
        WHEN sqlc.arg(max_failed)::integer > 0 AND failed_logins + 1 >= sqlc.arg(max_failed)::integer
        THEN GREATEST(
            COALESCE(locked_until, sqlc.arg(now)::timestamptz),
            sqlc.arg(now)::timestamptz + make_interval(secs => sqlc.arg(lockout_base_seconds)::float8
                * power(2, LEAST(failed_logins + 1 - sqlc.arg(max_failed)::integer, 10))))
        ELSE locked_until
    END
WHERE id = sqlc.arg(id)
RETURNING failed_logins, locked_until;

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
