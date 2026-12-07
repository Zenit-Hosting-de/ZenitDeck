-- +goose Up
CREATE TABLE users (
    id             uuid PRIMARY KEY,
    username       text NOT NULL UNIQUE,
    display_name   text NOT NULL DEFAULT '',
    password_hash  text NOT NULL,
    role           text NOT NULL CHECK (role IN ('admin', 'operator', 'readonly')),
    disabled       boolean NOT NULL DEFAULT false,
    failed_logins  integer NOT NULL DEFAULT 0,
    locked_until   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    last_login_at  timestamptz
);

CREATE TABLE user_totp (
    user_id       uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    secret_enc    bytea NOT NULL,
    last_used_step bigint NOT NULL DEFAULT 0,
    confirmed_at  timestamptz
);

CREATE TABLE sessions (
    id_hash       bytea PRIMARY KEY,
    user_id       uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at    timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    mfa_at        timestamptz,
    ip            text NOT NULL DEFAULT '',
    user_agent    text NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user_idx ON sessions (user_id);

CREATE TABLE servers (
    id             uuid PRIMARY KEY,
    name           text NOT NULL UNIQUE,
    status         text NOT NULL DEFAULT 'offline' CHECK (status IN ('online', 'offline')),
    agent_version  text NOT NULL DEFAULT '',
    inventory      jsonb NOT NULL DEFAULT '{}',
    capabilities   jsonb NOT NULL DEFAULT '{}',
    last_seen_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE server_labels (
    server_id  uuid NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    key        text NOT NULL,
    value      text NOT NULL,
    PRIMARY KEY (server_id, key)
);
CREATE INDEX server_labels_kv_idx ON server_labels (key, value);

-- Certificates are kept after a server is deleted so that revocation stays effective.
CREATE TABLE agent_certs (
    serial      text PRIMARY KEY,
    agent_id    uuid NOT NULL,
    agent_kind  text NOT NULL CHECK (agent_kind IN ('node', 'cluster')),
    not_after   timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    revoked_at  timestamptz
);
CREATE INDEX agent_certs_agent_idx ON agent_certs (agent_id);

CREATE TABLE enroll_tokens (
    id          uuid PRIMARY KEY,
    token_hash  bytea NOT NULL UNIQUE,
    kind        text NOT NULL CHECK (kind IN ('node', 'cluster')),
    name        text NOT NULL DEFAULT '',
    labels      jsonb NOT NULL DEFAULT '{}',
    expires_at  timestamptz NOT NULL,
    used_at     timestamptz,
    created_by  uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- Encrypted panel key material (CA key, action signing keys).
CREATE TABLE panel_secrets (
    name        text PRIMARY KEY,
    ciphertext  bytea NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE audit_log (
    id             bigserial PRIMARY KEY,
    ts             timestamptz NOT NULL DEFAULT now(),
    actor_user_id  uuid,
    actor          text NOT NULL,
    ip             text NOT NULL DEFAULT '',
    action         text NOT NULL,
    target_kind    text NOT NULL DEFAULT '',
    target_id      text NOT NULL DEFAULT '',
    details        jsonb NOT NULL DEFAULT '{}',
    result         text NOT NULL CHECK (result IN ('ok', 'error', 'denied')),
    error          text NOT NULL DEFAULT '',
    prev_hash      bytea NOT NULL,
    hash           bytea NOT NULL
);
CREATE INDEX audit_log_ts_idx ON audit_log (ts);
CREATE INDEX audit_log_target_idx ON audit_log (target_kind, target_id);

-- +goose StatementBegin
CREATE FUNCTION audit_log_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'audit_log is append-only';
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER audit_log_no_update BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_immutable();

-- +goose Down
DROP TRIGGER audit_log_no_update ON audit_log;
DROP FUNCTION audit_log_immutable();
DROP TABLE audit_log;
DROP TABLE panel_secrets;
DROP TABLE enroll_tokens;
DROP TABLE agent_certs;
DROP TABLE server_labels;
DROP TABLE servers;
DROP TABLE sessions;
DROP TABLE user_totp;
DROP TABLE users;
