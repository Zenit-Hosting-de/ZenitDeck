-- Kubernetes provisioning (Phase 2 step 2, docs/ARCHITECTURE.md 4.3, 6.2, 6.4,
-- 8 and 8.1, SECURITY.md 4.6/4.7). See panel/internal/provisioning and
-- panel/internal/clustertypes/kubedist.
--
-- k8s_provisioning: one row per k3s/RKE2 cluster created by ZenitDeck
-- (k8s_clusters.origin = 'provisioned', migration 00012). spec is the
-- normalized type configuration (kubedist.ClusterConfig, version = current
-- version). secrets_enc holds the join token and the S3 credentials of the
-- etcd snapshots, envelope encrypted (panel/internal/crypto) with the
-- associated data "k8s_provisioning:<cluster_id>"; k8s_clusters.secrets_enc
-- is not used for provisioned clusters. init_server_id is the server the
-- other control-plane servers joined (restores run there).
--
-- k8s_provisioning_runs: planned and executed operations (create, join,
-- remove, upgrade, backup, restore):
--   planned  -> created by Plan*, expires at expires_at (sweeper: expired)
--   queued   -> confirmed, job "k8s.provision" enqueued
--   running  -> executing (current_batch)
--   succeeded | failed | canceled
-- cluster_id has no foreign key: a create run exists before its cluster
-- (the k8s_clusters row is inserted when the run is confirmed). spec and
-- secrets_enc (AAD "k8s_provisioning_runs:<id>") carry the create input until
-- then. At most one queued/running run per cluster.
--
-- k8s_provisioning_steps: the steps of a run (plan order) with their state.
--
-- etcd_snapshots (ARCHITECTURE.md 6.2): manual (CreateSnapshot), pre_upgrade
-- (safety snapshot of an upgrade) and scheduled snapshots (taken by the
-- distribution itself, synced by the job "k8s.etcd_snapshot_sweep"). location
-- is local://<server-id>/<file> or s3://<endpoint>/<bucket>[/<folder>]/<object>.

-- +goose Up
CREATE TABLE k8s_provisioning (
    cluster_id           uuid        PRIMARY KEY REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    distribution         text        NOT NULL CHECK (distribution IN ('k3s', 'rke2')),
    spec                 jsonb       NOT NULL,
    secrets_enc          bytea,
    state                text        NOT NULL DEFAULT 'provisioning'
                         CHECK (state IN ('provisioning', 'active', 'changing', 'upgrading', 'restoring', 'failed')),
    init_server_id       uuid        REFERENCES servers (id) ON DELETE SET NULL,
    error                text        NOT NULL DEFAULT '',
    snapshots_synced_at  timestamptz,
    created_by           text        NOT NULL DEFAULT '',
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE k8s_provisioning_runs (
    id                  uuid        PRIMARY KEY,
    cluster_id          uuid        NOT NULL,
    cluster_name        text        NOT NULL,
    distribution        text        NOT NULL CHECK (distribution IN ('k3s', 'rke2')),
    operation           text        NOT NULL CHECK (operation IN ('create', 'join', 'remove', 'upgrade', 'backup', 'restore')),
    status              text        NOT NULL DEFAULT 'planned'
                        CHECK (status IN ('planned', 'queued', 'running', 'succeeded', 'failed', 'canceled', 'expired')),
    plan                jsonb       NOT NULL,
    params              jsonb       NOT NULL DEFAULT '{}',
    spec                jsonb,
    secrets_enc         bytea,
    destructive         boolean     NOT NULL DEFAULT false,
    current_batch       integer     NOT NULL DEFAULT 0,
    failures            integer     NOT NULL DEFAULT 0,
    error               text        NOT NULL DEFAULT '',
    job_id              uuid,
    created_by          text        NOT NULL DEFAULT '',
    created_by_user_id  uuid        REFERENCES users (id) ON DELETE SET NULL,
    confirmed_by        text        NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    expires_at          timestamptz NOT NULL,
    started_at          timestamptz,
    finished_at         timestamptz
);
CREATE INDEX k8s_provisioning_runs_cluster_idx ON k8s_provisioning_runs (cluster_id, id DESC);
CREATE INDEX k8s_provisioning_runs_planned_idx ON k8s_provisioning_runs (expires_at) WHERE status = 'planned';
CREATE UNIQUE INDEX k8s_provisioning_runs_active_idx ON k8s_provisioning_runs (cluster_id)
    WHERE status IN ('queued', 'running');

CREATE TABLE k8s_provisioning_steps (
    run_id       uuid        NOT NULL REFERENCES k8s_provisioning_runs (id) ON DELETE CASCADE,
    idx          integer     NOT NULL,
    batch        integer     NOT NULL,
    kind         text        NOT NULL,
    name         text        NOT NULL,
    server_id    uuid,
    status       text        NOT NULL DEFAULT 'pending'
                 CHECK (status IN ('pending', 'running', 'succeeded', 'failed', 'skipped')),
    message      text        NOT NULL DEFAULT '',
    error        text        NOT NULL DEFAULT '',
    started_at   timestamptz,
    finished_at  timestamptz,
    PRIMARY KEY (run_id, idx)
);

CREATE TABLE etcd_snapshots (
    id              uuid        PRIMARY KEY,
    k8s_cluster_id  uuid        NOT NULL REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    name            text        NOT NULL CHECK (length(name) BETWEEN 1 AND 255),
    location        text        NOT NULL CHECK (length(location) BETWEEN 1 AND 1024),
    storage         text        NOT NULL CHECK (storage IN ('local', 's3')),
    server_id       uuid        REFERENCES servers (id) ON DELETE SET NULL,
    size            bigint      NOT NULL DEFAULT 0 CHECK (size >= 0),
    kind            text        NOT NULL CHECK (kind IN ('manual', 'scheduled', 'pre_upgrade')),
    created_by      text        NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (k8s_cluster_id, location)
);
CREATE INDEX etcd_snapshots_cluster_idx ON etcd_snapshots (k8s_cluster_id, created_at DESC);

-- +goose Down
DROP TABLE etcd_snapshots;
DROP TABLE k8s_provisioning_steps;
DROP TABLE k8s_provisioning_runs;
DROP TABLE k8s_provisioning;
