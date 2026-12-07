-- Backups (Phase 3 step 3, panel/internal/backups).
--
-- backup_targets: S3 compatible buckets. creds_enc is the JSON object
-- {"access_key_id", "secret_access_key"} sealed with the panel Sealer (AAD
-- "backup_targets:creds_enc:<id>"); access_key_hint is a shortened form of
-- the access key id for display. version is incremented on every update.
--
-- backup_jobs: what to back up where and when. Exactly one of server_id /
-- cluster_id (logical cluster: every member, optionally only members with
-- cluster_role). sources is the JSON list of sources without passwords;
-- db_secrets_enc is the sealed JSON object label -> password (AAD
-- "backup_jobs:db_secrets_enc:<id>"). key_enc is the sealed 32 byte
-- encryption key of the job (AAD "backup_jobs:key_enc:<id>"; never changes:
-- a new key would make existing snapshots unreadable). schedule and
-- restore_test_schedule are five field cron expressions evaluated in
-- timezone ('' = manual only); next_* are maintained by the scheduler.
--
-- backup_repositories: one repository per job and server (repo_id is
-- the UUIDv5 of job and server, used as ActionEnvelope job_id); engine is
-- the engine resolved by the first successful backup (restic or builtin) so
-- later operations use the same one.
--
-- backup_runs: history of backups, restores and restore tests:
--   queued -> running -> succeeded | failed | canceled
-- job_queue_id is the job of the job engine (jobs.id). Runs go with the job
-- (cascade); the audit log keeps the history of manual actions.

-- +goose Up
CREATE TABLE backup_targets (
    id              uuid        PRIMARY KEY,
    name            text        NOT NULL UNIQUE CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$'),
    endpoint        text        NOT NULL CHECK (length(endpoint) BETWEEN 8 AND 512),
    bucket          text        NOT NULL CHECK (bucket ~ '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$'),
    prefix          text        NOT NULL DEFAULT '' CHECK (length(prefix) <= 512),
    region          text        NOT NULL DEFAULT '' CHECK (length(region) <= 32),
    path_style      boolean     NOT NULL DEFAULT false,
    access_key_hint text        NOT NULL DEFAULT '',
    creds_enc       bytea       NOT NULL,
    version         integer     NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_by      text        NOT NULL DEFAULT '',
    updated_by      text        NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE backup_jobs (
    id                    uuid        PRIMARY KEY,
    name                  text        NOT NULL UNIQUE CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$'),
    description           text        NOT NULL DEFAULT '' CHECK (length(description) <= 1000),
    enabled               boolean     NOT NULL DEFAULT true,
    target_id             uuid        NOT NULL REFERENCES backup_targets (id) ON DELETE RESTRICT,
    server_id             uuid        REFERENCES servers (id) ON DELETE CASCADE,
    cluster_id            uuid        REFERENCES logical_clusters (id) ON DELETE CASCADE,
    cluster_role          text        NOT NULL DEFAULT '',
    sources               jsonb       NOT NULL,
    db_secrets_enc        bytea,
    key_enc               bytea       NOT NULL,
    engine                text        NOT NULL DEFAULT 'auto' CHECK (engine IN ('auto', 'restic', 'builtin')),
    schedule              text        NOT NULL DEFAULT '',
    timezone              text        NOT NULL DEFAULT 'UTC',
    retention             jsonb       NOT NULL DEFAULT '{}',
    restore_test_enabled  boolean     NOT NULL DEFAULT false,
    restore_test_schedule text        NOT NULL DEFAULT '',
    next_run_at           timestamptz,
    next_restore_test_at  timestamptz,
    version               integer     NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_by            text        NOT NULL DEFAULT '',
    updated_by            text        NOT NULL DEFAULT '',
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    CHECK ((server_id IS NULL) <> (cluster_id IS NULL))
);
CREATE INDEX backup_jobs_target_idx ON backup_jobs (target_id);
CREATE INDEX backup_jobs_server_idx ON backup_jobs (server_id) WHERE server_id IS NOT NULL;
CREATE INDEX backup_jobs_cluster_idx ON backup_jobs (cluster_id) WHERE cluster_id IS NOT NULL;
CREATE INDEX backup_jobs_next_run_idx ON backup_jobs (next_run_at) WHERE enabled AND next_run_at IS NOT NULL;
CREATE INDEX backup_jobs_next_test_idx ON backup_jobs (next_restore_test_at) WHERE enabled AND restore_test_enabled AND next_restore_test_at IS NOT NULL;

CREATE TABLE backup_repositories (
    job_id           uuid        NOT NULL REFERENCES backup_jobs (id) ON DELETE CASCADE,
    server_id        uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    repo_id          uuid        NOT NULL UNIQUE,
    engine           text        NOT NULL DEFAULT '' CHECK (engine IN ('', 'restic', 'builtin')),
    last_snapshot_id text        NOT NULL DEFAULT '',
    last_snapshot_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (job_id, server_id)
);

CREATE TABLE backup_runs (
    id           uuid        PRIMARY KEY,
    job_id       uuid        NOT NULL REFERENCES backup_jobs (id) ON DELETE CASCADE,
    server_id    uuid        REFERENCES servers (id) ON DELETE SET NULL,
    server_name  text        NOT NULL DEFAULT '',
    kind         text        NOT NULL CHECK (kind IN ('backup', 'restore', 'restore_test')),
    trigger      text        NOT NULL DEFAULT 'manual' CHECK (trigger IN ('manual', 'schedule')),
    status       text        NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'canceled')),
    snapshot_id  text        NOT NULL DEFAULT '',
    engine       text        NOT NULL DEFAULT '',
    files        bigint      NOT NULL DEFAULT 0,
    bytes        bigint      NOT NULL DEFAULT 0,
    stored_bytes bigint      NOT NULL DEFAULT 0,
    warnings     jsonb       NOT NULL DEFAULT '[]',
    checks       jsonb       NOT NULL DEFAULT '[]',
    params       jsonb       NOT NULL DEFAULT '{}',
    error        text        NOT NULL DEFAULT '',
    job_queue_id uuid,
    requested_by text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    started_at   timestamptz,
    finished_at  timestamptz
);
CREATE INDEX backup_runs_job_idx ON backup_runs (job_id, created_at DESC);
CREATE INDEX backup_runs_created_idx ON backup_runs (created_at DESC);
CREATE INDEX backup_runs_active_idx ON backup_runs (job_id, server_id, kind) WHERE status IN ('queued', 'running');

-- +goose Down
DROP TABLE backup_runs;
DROP TABLE backup_repositories;
DROP TABLE backup_jobs;
DROP TABLE backup_targets;
