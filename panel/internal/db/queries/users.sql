-- name: CreateUser :one
INSERT INTO users (id, username, display_name, password_hash, role)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetUserByUsername :one
SELECT * FROM users WHERE username = $1;

-- name: GetUser :one
SELECT * FROM users WHERE id = $1;

-- name: RecordLoginFailure :one
UPDATE users
SET failed_logins = failed_logins + 1,
    locked_until = sqlc.narg(locked_until)
WHERE id = $1
RETURNING failed_logins;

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
