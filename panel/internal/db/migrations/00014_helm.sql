-- Helm (Phase 2 step 3, docs/ARCHITECTURE.md 5, 6.2; SECURITY.md 1, 4.9):
--
-- helm_repositories: chart repositories managed by admins. url is an
-- https:// chart repository (index.yaml) or, with oci = true, an oci://
-- registry path (http:// only when helm.allow_http is set in panel.json).
-- credentials_enc holds the envelope encrypted JSON credentials (username,
-- password); associated data is "helm_repositories.credentials_enc:<id>",
-- so a ciphertext cannot be moved to another repository.
--
-- helm_repository_indexes: the last fetched index of an HTTP repository
-- (gzip compressed JSON of the trimmed chart entries written by
-- panel/internal/k8s/helm), refreshed by the job "helm.index_refresh".
-- last_error keeps the error of the last failed refresh (the previous index
-- stays usable).
--
-- helm_operation_values: the values YAML of an install/upgrade job, envelope
-- encrypted (associated data "helm_operation_values.values_enc:<job id>").
-- Values may contain secrets and therefore never go into jobs.payload or the
-- audit log; the row is deleted when the job finishes (and cascades with the
-- job).

-- +goose Up
CREATE TABLE helm_repositories (
    id               uuid        PRIMARY KEY,
    name             text        NOT NULL UNIQUE CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    url              text        NOT NULL CHECK (length(url) BETWEEN 1 AND 2048),
    credentials_enc  bytea,
    oci              boolean     NOT NULL DEFAULT false,
    created_by       uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE helm_repository_indexes (
    repository_id    uuid        PRIMARY KEY REFERENCES helm_repositories (id) ON DELETE CASCADE,
    content          bytea,
    digest           text        NOT NULL DEFAULT '',
    chart_count      integer     NOT NULL DEFAULT 0 CHECK (chart_count >= 0),
    version_count    integer     NOT NULL DEFAULT 0 CHECK (version_count >= 0),
    fetched_at       timestamptz,
    last_attempt_at  timestamptz,
    last_error       text        NOT NULL DEFAULT ''
);

CREATE TABLE helm_operation_values (
    job_id      uuid        PRIMARY KEY REFERENCES jobs (id) ON DELETE CASCADE,
    values_enc  bytea       NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE helm_operation_values;
DROP TABLE helm_repository_indexes;
DROP TABLE helm_repositories;
