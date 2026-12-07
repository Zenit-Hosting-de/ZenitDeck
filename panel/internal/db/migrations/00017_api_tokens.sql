-- API tokens (Phase 3 step 2, panel/internal/apitokens, SECURITY.md 4.5).
--
-- A token "zdp_<43 characters base64url>" (256 bit) authenticates Connect
-- requests with "Authorization: Bearer". Only the SHA-256 hash of the secret
-- is stored (token_hash); prefix keeps the first characters for display.
-- role is the maximum role of the token; the effective role is the smaller of
-- role and the user's current role. dangerous tokens may call procedures that
-- need a fresh second factor (created with a fresh second factor, shorter
-- maximum lifetime). Tokens are deleted with their user (ON DELETE CASCADE);
-- disabled or locked users are rejected at authentication time.
-- expires_at is mandatory (SECURITY.md 4.5). Revoked and expired tokens are
-- deleted by the panel after api_tokens.retention.

-- +goose Up
CREATE TABLE api_tokens (
    id            uuid PRIMARY KEY,
    user_id       uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name          text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 64),
    token_hash    bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    prefix        text NOT NULL,
    role          text NOT NULL CHECK (role IN ('admin', 'operator', 'readonly')),
    dangerous     boolean NOT NULL DEFAULT false,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    revoked_at    timestamptz,
    revoked_by    text NOT NULL DEFAULT '',
    last_used_at  timestamptz,
    last_used_ip  text NOT NULL DEFAULT ''
);
CREATE INDEX api_tokens_user_idx ON api_tokens (user_id);

-- +goose Down
DROP TABLE api_tokens;
