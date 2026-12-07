-- Gameservers on standalone servers (Phase 3 step 3, panel/internal/gameservers).
--
-- gameserver_instances is the registry of instances. name is the agent
-- instance id (system user zd-gs-<name>, unit zd-gs-<name>.service, directory
-- <root>/<name>) and unique per server. settings holds the non-secret setting
-- values (JSON object of strings); secret settings (passwords) live only on
-- the agent, secret_keys lists which ones have a value.
--
-- state is the lifecycle of the installation (panel view):
--   installing        -> job "gameservers.install" queued / running
--   installed         -> last install/update succeeded
--   install_failed    -> install failed (delete cleans up on the agent)
--   updating          -> job "gameservers.update" queued / running
--   update_failed     -> last update failed (old files kept)
--   uninstalling      -> job "gameservers.uninstall" queued / running; the
--                        row is deleted when it succeeds
--   uninstall_failed  -> uninstall failed (delete again)
-- status is the last observed run status reported by the agent (status_at).
-- version is incremented on every settings change (optimistic locking).
-- Rows go with the server (cascade); the audit log keeps the history.

-- +goose Up
CREATE TABLE gameserver_instances (
    id                 uuid        PRIMARY KEY,
    server_id          uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    name               text        NOT NULL CHECK (name ~ '^[a-z]([a-z0-9-]{0,24}[a-z0-9])?$' AND name NOT LIKE '%--%'),
    template_id        text        NOT NULL CHECK (template_id ~ '^[a-z][a-z0-9-]{0,62}$'),
    game_version       text        NOT NULL DEFAULT '' CHECK (length(game_version) <= 64),
    settings           jsonb       NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(settings) = 'object'),
    secret_keys        text[]      NOT NULL DEFAULT '{}',
    ports              jsonb       NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(ports) = 'array'),
    state              text        NOT NULL DEFAULT 'installing'
                       CHECK (state IN ('installing', 'installed', 'install_failed', 'updating', 'update_failed',
                                        'uninstalling', 'uninstall_failed')),
    status             text        NOT NULL DEFAULT 'unknown'
                       CHECK (status IN ('unknown', 'running', 'stopped', 'starting', 'stopping', 'failed', 'not_installed')),
    status_at          timestamptz,
    players_online     integer,
    players_max        integer,
    installed_build    text        NOT NULL DEFAULT '' CHECK (length(installed_build) <= 64),
    latest_build       text        NOT NULL DEFAULT '' CHECK (length(latest_build) <= 64),
    update_available   boolean     NOT NULL DEFAULT false,
    update_checked_at  timestamptz,
    job_id             uuid,
    error              text        NOT NULL DEFAULT '' CHECK (length(error) <= 4000),
    version            integer     NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_by         text        NOT NULL DEFAULT '',
    created_by_user_id uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (server_id, name)
);

CREATE INDEX gameserver_instances_template_idx ON gameserver_instances (template_id);

-- +goose Down
DROP TABLE gameserver_instances;
