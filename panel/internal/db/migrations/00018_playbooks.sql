-- Playbooks (Phase 3 step 2, docs/ARCHITECTURE.md 2.6). See
-- panel/internal/playbooks.
--
-- playbooks holds the user defined playbooks; built-in playbooks live in the
-- panel binary (embedded JSON) and are never stored here. definition is the
-- validated JSON definition (playbooks.Definition); name is unique among user
-- defined playbooks (the service also rejects names of built-ins).
--
-- playbook_runs records a plan and, once started, its execution:
--   planned   -> PlanPlaybook stored the rendered plan (expires_at)
--   running   -> RunPlaybook started rollout rollout_id
--   succeeded / failed / aborted -> final state of the rollout
--   expired   -> the plan was not run before expires_at
-- definition is a snapshot of the playbook at plan time (the playbook may be
-- changed or deleted later; the run history stays readable). playbook_id has
-- no foreign key for the same reason (and built-ins have no row).
--
-- playbook_run_steps are the per server, per step results of a run
-- (inserted when the run starts; status pending/running/succeeded/failed/
-- skipped/failed_ignored).

-- +goose Up
CREATE TABLE playbooks (
    id           uuid        PRIMARY KEY,
    name         text        NOT NULL UNIQUE CHECK (name ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
    title        text        NOT NULL CHECK (length(title) BETWEEN 1 AND 200),
    description  text        NOT NULL DEFAULT '' CHECK (length(description) <= 2000),
    destructive  boolean     NOT NULL DEFAULT false,
    definition   jsonb       NOT NULL,
    created_by   text        NOT NULL DEFAULT '',
    updated_by   text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE playbook_runs (
    id                  uuid        PRIMARY KEY,
    playbook_id         uuid        NOT NULL,
    playbook_name       text        NOT NULL,
    builtin             boolean     NOT NULL DEFAULT false,
    destructive         boolean     NOT NULL DEFAULT false,
    definition          jsonb       NOT NULL,
    params              jsonb       NOT NULL DEFAULT '{}',
    target              jsonb       NOT NULL,
    include_maintenance boolean     NOT NULL DEFAULT false,
    plan                jsonb       NOT NULL,
    status              text        NOT NULL DEFAULT 'planned'
                        CHECK (status IN ('planned', 'running', 'succeeded', 'failed', 'aborted', 'expired')),
    rollout_id          uuid,
    server_count        integer     NOT NULL DEFAULT 0,
    error               text        NOT NULL DEFAULT '',
    expires_at          timestamptz NOT NULL,
    created_by          text        NOT NULL DEFAULT '',
    created_by_user_id  uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    started_at          timestamptz,
    finished_at         timestamptz
);
CREATE INDEX playbook_runs_playbook_idx ON playbook_runs (playbook_id, created_at DESC);
CREATE INDEX playbook_runs_created_idx ON playbook_runs (created_at DESC);
CREATE UNIQUE INDEX playbook_runs_rollout_idx ON playbook_runs (rollout_id) WHERE rollout_id IS NOT NULL;

CREATE TABLE playbook_run_steps (
    run_id            uuid        NOT NULL REFERENCES playbook_runs (id) ON DELETE CASCADE,
    server_id         uuid        NOT NULL,
    server_name       text        NOT NULL DEFAULT '',
    idx               integer     NOT NULL CHECK (idx >= 0),
    step_id           text        NOT NULL,
    name              text        NOT NULL DEFAULT '',
    kind              text        NOT NULL,
    action            jsonb       NOT NULL,
    continue_on_error boolean     NOT NULL DEFAULT false,
    status            text        NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'running', 'succeeded', 'failed', 'skipped', 'failed_ignored')),
    error             text        NOT NULL DEFAULT '',
    result            jsonb,
    started_at        timestamptz,
    finished_at       timestamptz,
    PRIMARY KEY (run_id, server_id, idx)
);

-- +goose Down
DROP TABLE playbook_run_steps;
DROP TABLE playbook_runs;
DROP TABLE playbooks;
