-- Indexes for periodic retention cleanup queries on terminal_sessions,
-- sessions, and api_tokens. All three are plain tables (not hypertables)
-- without indexes on the retention timestamp columns.
--
-- api_tokens.expires_at is NOT NULL (00017_api_tokens.sql), so its index is
-- non-partial like sessions.expires_at; terminal_sessions.ended_at
-- (00009_terminal.sql) and api_tokens.revoked_at (00017_api_tokens.sql) are
-- nullable, so only non-null rows are indexed.

-- +goose Up
CREATE INDEX IF NOT EXISTS idx_terminal_sessions_ended_at ON terminal_sessions (ended_at) WHERE ended_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions (expires_at);
CREATE INDEX IF NOT EXISTS idx_api_tokens_expires_at ON api_tokens (expires_at);
CREATE INDEX IF NOT EXISTS idx_api_tokens_revoked_at ON api_tokens (revoked_at) WHERE revoked_at IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_api_tokens_revoked_at;
DROP INDEX IF EXISTS idx_api_tokens_expires_at;
DROP INDEX IF EXISTS idx_sessions_expires_at;
DROP INDEX IF EXISTS idx_terminal_sessions_ended_at;
