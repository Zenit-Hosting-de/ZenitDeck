-- Workflows / staged rollouts (Phase 1 step 5, docs/ARCHITECTURE.md 6.3 and 7).
--
-- A workflow is a planned, multi step operation over several servers. The
-- plan (one workflow_steps row per target server, grouped into batches) is
-- created together with the workflow; panel/internal/rollout executes it with
-- a job of the job engine ("rollout.run"), batch by batch, with a health check
-- between batches. All state lives in these tables, so a panel restart
-- continues a workflow where it stopped.
--
-- workflows.status:
--   pending            planned, runner job enqueued
--   running            runner executing batches
--   paused             paused by a user (no new batch starts)
--   paused_on_failure  stopped because failures exceeded strategy.max_failures
--   succeeded | failed | aborted  final
--
-- workflow_steps.status: pending, running, succeeded, failed, skipped
-- (maintenance, removed server), aborted.
--
-- rev is incremented on every change of the workflow or one of its steps;
-- watchers use it to detect changes made by other panel instances.

-- +goose Up
CREATE TABLE workflows (
    id                   uuid        PRIMARY KEY,
    kind                 text        NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_.-]{0,63}$'),
    name                 text        NOT NULL DEFAULT '',
    -- What was selected (cluster id + roles, server ids or a label selector).
    target               jsonb       NOT NULL DEFAULT '{}',
    -- The typed action executed per server (rollout.Action).
    action               jsonb       NOT NULL DEFAULT '{}',
    -- Plan summary and warnings (the steps are rows of workflow_steps).
    plan                 jsonb       NOT NULL DEFAULT '{}',
    strategy             jsonb       NOT NULL DEFAULT '{}',
    status               text        NOT NULL DEFAULT 'pending'
                         CHECK (status IN ('pending', 'running', 'paused', 'paused_on_failure',
                                           'succeeded', 'failed', 'aborted')),
    cluster_id           uuid        REFERENCES logical_clusters (id) ON DELETE SET NULL,
    include_maintenance  boolean     NOT NULL DEFAULT false,
    current_batch        integer     NOT NULL DEFAULT 0 CHECK (current_batch >= 0),
    total_batches        integer     NOT NULL DEFAULT 0 CHECK (total_batches >= 0),
    -- Failures counted against strategy.max_failures since start / last resume.
    failures             integer     NOT NULL DEFAULT 0 CHECK (failures >= 0),
    -- Runner job currently responsible for the workflow.
    job_id               uuid        REFERENCES jobs (id) ON DELETE SET NULL,
    created_by           text        NOT NULL DEFAULT '',
    created_by_user_id   uuid        REFERENCES users (id) ON DELETE SET NULL,
    confirmed_by         text        NOT NULL DEFAULT '',
    error                text        NOT NULL DEFAULT '',
    rev                  bigint      NOT NULL DEFAULT 1,
    created_at           timestamptz NOT NULL DEFAULT now(),
    started_at           timestamptz,
    finished_at          timestamptz,
    updated_at           timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX workflows_created_idx ON workflows (created_at DESC, id DESC);
CREATE INDEX workflows_cluster_idx ON workflows (cluster_id, created_at DESC) WHERE cluster_id IS NOT NULL;
CREATE INDEX workflows_active_idx ON workflows (status)
    WHERE status IN ('pending', 'running', 'paused', 'paused_on_failure');

CREATE TABLE workflow_steps (
    id                uuid        PRIMARY KEY,
    workflow_id       uuid        NOT NULL REFERENCES workflows (id) ON DELETE CASCADE,
    idx               integer     NOT NULL CHECK (idx >= 0),
    batch             integer     NOT NULL CHECK (batch >= 0),
    -- NULL after the server was deleted; the step is skipped then.
    target_server_id  uuid        REFERENCES servers (id) ON DELETE SET NULL,
    -- Name snapshot so the history stays readable.
    server_name       text        NOT NULL DEFAULT '',
    action            jsonb       NOT NULL DEFAULT '{}',
    status            text        NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'running', 'succeeded', 'failed', 'skipped', 'aborted')),
    -- Child job of a delegated action (e.g. updates.install); the runner waits
    -- for it, also after a panel restart.
    child_job_id      uuid,
    message           text        NOT NULL DEFAULT '',
    error             text        NOT NULL DEFAULT '',
    result            jsonb,
    -- Health check after the step's batch (rollout.HealthResult).
    health            jsonb,
    started_at        timestamptz,
    finished_at       timestamptz,
    UNIQUE (workflow_id, idx)
);
CREATE INDEX workflow_steps_batch_idx ON workflow_steps (workflow_id, batch, idx);
CREATE INDEX workflow_steps_server_idx ON workflow_steps (target_server_id) WHERE target_server_id IS NOT NULL;

-- +goose Down
DROP TABLE workflow_steps;
DROP TABLE workflows;
