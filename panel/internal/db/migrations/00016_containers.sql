-- Containers on standalone servers (Phase 3 step 1, panel/internal/containers).
--
-- compose_stacks is the stack library: a Compose project (name = Compose
-- project name), its compose file, the environment variables and the target
-- servers. env_enc is the JSON object of the environment variables sealed with
-- the panel Sealer (crypto envelope, AAD "compose_stacks:env_enc:<id>");
-- env_keys repeats the variable names (not secret) for display. privileged is
-- the result of the panel's analysis of the compose file (privileged
-- containers, host namespaces, capabilities, devices, sensitive bind mounts);
-- such stacks need an explicit override to be saved or deployed. version is
-- incremented on every update (optimistic locking).
--
-- compose_deployments is the state of a stack per server:
--   pending   -> job "containers.compose_deploy" queued
--   deploying -> job running ("compose up -d")
--   deployed  -> last deploy succeeded (stack_version = deployed version)
--   failed    -> last deploy/stop failed (error)
--   stopping  -> "compose down" running
--   stopped   -> stack removed from the server
-- Rows go with the stack or the server (cascade); the audit log keeps the
-- history.

-- +goose Up
CREATE TABLE compose_stacks (
    id                uuid        PRIMARY KEY,
    name              text        NOT NULL UNIQUE CHECK (name ~ '^[a-z0-9][a-z0-9_-]{0,62}$'),
    description       text        NOT NULL DEFAULT '' CHECK (length(description) <= 1000),
    compose_yaml      text        NOT NULL CHECK (length(compose_yaml) BETWEEN 1 AND 262144),
    env_enc           bytea,
    env_keys          text[]      NOT NULL DEFAULT '{}',
    target_server_ids uuid[]      NOT NULL DEFAULT '{}',
    privileged        boolean     NOT NULL DEFAULT false,
    version           integer     NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_by        text        NOT NULL DEFAULT '',
    updated_by        text        NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE compose_deployments (
    id                  uuid        PRIMARY KEY,
    stack_id            uuid        NOT NULL REFERENCES compose_stacks (id) ON DELETE CASCADE,
    server_id           uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    state               text        NOT NULL DEFAULT 'pending'
                        CHECK (state IN ('pending', 'deploying', 'deployed', 'failed', 'stopping', 'stopped')),
    stack_version       integer     NOT NULL DEFAULT 0,
    job_id              uuid,
    error               text        NOT NULL DEFAULT '',
    last_deployed_at    timestamptz,
    deployed_by         text        NOT NULL DEFAULT '',
    deployed_by_user_id uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (stack_id, server_id)
);

CREATE INDEX compose_deployments_server_idx ON compose_deployments (server_id);

-- +goose Down
DROP TABLE compose_deployments;
DROP TABLE compose_stacks;
