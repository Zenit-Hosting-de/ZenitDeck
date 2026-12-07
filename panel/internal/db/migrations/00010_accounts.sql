-- Central management of SSH keys (Phase 1 step 8, panel/internal/accounts).
--
-- ssh_keys is the key library: public keys only (never private material),
-- normalized "type base64" in public_key, unique SHA256 fingerprint, optional
-- owning ZenitDeck user and expiry. expiry_processed_at is set by the expiry
-- sweep once the affected targets were re-synced after the key expired; a
-- change of expires_at resets it.
--
-- ssh_key_assignments assign a library key to a unix user on a server or on
-- every member of a logical cluster (target_kind/target_id). The generated
-- columns server_id / cluster_id carry the foreign keys, so assignments
-- disappear with their server or cluster.
--
-- ssh_inline_keys are keys stored for exactly one (server, unix user) and not
-- part of the library (AccountService.SetAuthorizedKeys).
--
-- ssh_key_sync_state remembers what the panel pushed last per (server, unix
-- user): a later sync also covers users whose keys were all removed (it then
-- pushes an empty managed block and deletes the row).
--
-- Effective keys of (server, user) = server assignments ∪ assignments of the
-- clusters the server is a member of ∪ inline keys, without expired keys.

-- +goose Up
CREATE TABLE ssh_keys (
    id                  uuid        PRIMARY KEY,
    name                text        NOT NULL UNIQUE CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._@ -]{0,63}$'),
    owner_user_id       uuid        REFERENCES users (id) ON DELETE SET NULL,
    type                text        NOT NULL CHECK (type ~ '^[a-z0-9@.-]{1,64}$'),
    public_key          text        NOT NULL CHECK (length(public_key) <= 16384),
    fingerprint         text        NOT NULL UNIQUE CHECK (fingerprint ~ '^SHA256:[A-Za-z0-9+/]{43}$'),
    bits                integer     NOT NULL DEFAULT 0,
    comment             text        NOT NULL DEFAULT '' CHECK (length(comment) <= 256),
    expires_at          timestamptz,
    expiry_processed_at timestamptz,
    created_by          text        NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ssh_keys_owner_idx ON ssh_keys (owner_user_id) WHERE owner_user_id IS NOT NULL;
CREATE INDEX ssh_keys_expiry_idx ON ssh_keys (expires_at) WHERE expires_at IS NOT NULL AND expiry_processed_at IS NULL;

CREATE TABLE ssh_key_assignments (
    key_id      uuid        NOT NULL REFERENCES ssh_keys (id) ON DELETE CASCADE,
    target_kind text        NOT NULL CHECK (target_kind IN ('server', 'cluster')),
    target_id   uuid        NOT NULL,
    unix_user   text        NOT NULL CHECK (unix_user ~ '^[a-z_][a-z0-9_-]{0,31}$'),
    server_id   uuid GENERATED ALWAYS AS (CASE WHEN target_kind = 'server' THEN target_id END) STORED
                REFERENCES servers (id) ON DELETE CASCADE,
    cluster_id  uuid GENERATED ALWAYS AS (CASE WHEN target_kind = 'cluster' THEN target_id END) STORED
                REFERENCES logical_clusters (id) ON DELETE CASCADE,
    created_by  text        NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (key_id, target_kind, target_id, unix_user)
);
CREATE INDEX ssh_key_assignments_target_idx ON ssh_key_assignments (target_kind, target_id, unix_user);

CREATE TABLE ssh_inline_keys (
    server_id   uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    unix_user   text        NOT NULL CHECK (unix_user ~ '^[a-z_][a-z0-9_-]{0,31}$'),
    fingerprint text        NOT NULL CHECK (fingerprint ~ '^SHA256:[A-Za-z0-9+/]{43}$'),
    type        text        NOT NULL,
    public_key  text        NOT NULL CHECK (length(public_key) <= 16384),
    comment     text        NOT NULL DEFAULT '' CHECK (length(comment) <= 256),
    created_by  text        NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (server_id, unix_user, fingerprint)
);

CREATE TABLE ssh_key_sync_state (
    server_id    uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    unix_user    text        NOT NULL CHECK (unix_user ~ '^[a-z_][a-z0-9_-]{0,31}$'),
    fingerprints text[]      NOT NULL DEFAULT '{}',
    synced_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (server_id, unix_user)
);

-- +goose Down
DROP TABLE ssh_key_sync_state;
DROP TABLE ssh_inline_keys;
DROP TABLE ssh_key_assignments;
DROP TABLE ssh_keys;
