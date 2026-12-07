-- Job engine (docs/ARCHITECTURE.md section 7) and cached package update state
-- per server (Phase 1 step 4).
--
-- jobs is a Postgres queue: workers claim the oldest due job with
-- UPDATE ... WHERE id = (SELECT ... FOR UPDATE SKIP LOCKED), hold it with a
-- lease (locked_by / locked_until) that they renew while running, and get woken
-- by NOTIFY on channel 'zenitdeck_jobs'. Expired leases (crashed panel) are
-- requeued or failed according to on_lease_expiry. See panel/internal/jobs.

-- +goose Up
CREATE TABLE jobs (
    id                  uuid PRIMARY KEY,
    kind                text        NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_.-]{0,63}$'),
    payload             jsonb       NOT NULL DEFAULT '{}',
    state               text        NOT NULL DEFAULT 'queued'
                        CHECK (state IN ('queued', 'running', 'succeeded', 'failed', 'canceled')),
    run_at              timestamptz NOT NULL DEFAULT now(),
    attempts            integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts        integer     NOT NULL DEFAULT 1 CHECK (max_attempts BETWEEN 1 AND 100),
    -- What happens to a running job whose lease expired (owner crashed).
    on_lease_expiry     text        NOT NULL DEFAULT 'requeue' CHECK (on_lease_expiry IN ('requeue', 'fail')),
    locked_by           text,
    locked_until        timestamptz,
    -- Parent job, e.g. a staged rollout (step 5) owning per-server jobs.
    parent_id           uuid REFERENCES jobs (id) ON DELETE CASCADE,
    -- At most one queued/running job per dedupe key (e.g. "updates.refresh:<server>").
    dedupe_key          text,
    created_by          text        NOT NULL DEFAULT '',
    created_by_user_id  uuid REFERENCES users (id) ON DELETE SET NULL,
    -- Audit target of the job (e.g. 'server', '<uuid>').
    target_kind         text        NOT NULL DEFAULT '',
    target_id           text        NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    started_at          timestamptz,
    finished_at         timestamptz,
    canceled_by         text        NOT NULL DEFAULT '',
    result              jsonb,
    error               text        NOT NULL DEFAULT '',
    -- Last progress line, for job lists without reading job_events.
    last_message        text        NOT NULL DEFAULT '',
    percent             integer     NOT NULL DEFAULT -1 CHECK (percent BETWEEN -1 AND 100)
);
CREATE INDEX jobs_state_run_at_idx ON jobs (state, run_at);
CREATE INDEX jobs_target_idx ON jobs (target_kind, target_id, id DESC);
CREATE INDEX jobs_lease_idx ON jobs (locked_until) WHERE state = 'running';
CREATE INDEX jobs_parent_idx ON jobs (parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX jobs_finished_idx ON jobs (finished_at) WHERE finished_at IS NOT NULL;
CREATE UNIQUE INDEX jobs_dedupe_idx ON jobs (dedupe_key)
    WHERE dedupe_key IS NOT NULL AND state IN ('queued', 'running');

CREATE TABLE job_events (
    job_id   uuid        NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    -- Global identity: monotonically increasing per job, not gapless.
    seq      bigint      GENERATED ALWAYS AS IDENTITY,
    ts       timestamptz NOT NULL DEFAULT now(),
    kind     text        NOT NULL CHECK (kind IN ('progress', 'state', 'log')),
    state    text        NOT NULL DEFAULT '',
    message  text        NOT NULL DEFAULT '',
    percent  integer     NOT NULL DEFAULT -1 CHECK (percent BETWEEN -1 AND 100),
    PRIMARY KEY (job_id, seq)
);

CREATE TABLE server_updates (
    server_id                uuid PRIMARY KEY REFERENCES servers (id) ON DELETE CASCADE,
    manager                  text        NOT NULL DEFAULT '',
    updates                  jsonb       NOT NULL DEFAULT '[]',
    security_count           integer     NOT NULL DEFAULT 0,
    total_count              integer     NOT NULL DEFAULT 0,
    security_info_available  boolean     NOT NULL DEFAULT false,
    reboot_required          boolean     NOT NULL DEFAULT false,
    reboot_reasons           jsonb       NOT NULL DEFAULT '[]',
    refreshed_at             timestamptz,
    refresh_error            text        NOT NULL DEFAULT '',
    last_upgrade             jsonb,
    updated_at               timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE server_updates;
DROP TABLE job_events;
DROP TABLE jobs;
