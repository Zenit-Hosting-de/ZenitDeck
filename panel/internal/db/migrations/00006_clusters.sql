-- Logical clusters (Phase 1 step 5, docs/ARCHITECTURE.md 6.1 and 8):
-- servers grouped into clusters independent of Kubernetes (a server can be a
-- member of several clusters, with free-form roles per membership), shared
-- configuration items per cluster with drift detection, and the maintenance
-- window of a server.
--
-- logical_clusters.type names the clustertypes provider ('generic' for now;
-- later 'proxmox', 'ceph', 'ha-…'); config holds the type specific
-- configuration (validated by the provider's JSON schema).
--
-- cluster_config_items are the desired state shared by the members. kind names
-- a drift kind (panel/internal/drift: sysctl, ntp, packages; later ssh_keys,
-- firewall), spec is its validated JSON document, version is incremented on
-- every change. roles restricts the item to members carrying at least one of
-- these roles (empty = all members).
--
-- drift_reports keep the latest observation per (item, server). item_version
-- tells which version of the item was compared; a report of an older version
-- is stale.
--
-- servers.maintenance_until / maintenance_reason: maintenance mode of a server
-- (silences alerts, see panel/internal/alerts; rollouts skip such servers
-- unless explicitly included). panel/internal/maintenance sets and clears it.

-- +goose Up
ALTER TABLE servers
    ADD COLUMN maintenance_until  timestamptz,
    ADD COLUMN maintenance_reason text NOT NULL DEFAULT '',
    ADD COLUMN maintenance_set_by text NOT NULL DEFAULT '';
CREATE INDEX servers_maintenance_idx ON servers (maintenance_until) WHERE maintenance_until IS NOT NULL;

CREATE TABLE logical_clusters (
    id           uuid        PRIMARY KEY,
    name         text        NOT NULL UNIQUE CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$'),
    type         text        NOT NULL DEFAULT 'generic' CHECK (type ~ '^[a-z][a-z0-9-]{0,31}$'),
    description  text        NOT NULL DEFAULT '',
    config       jsonb       NOT NULL DEFAULT '{}',
    created_by   text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE logical_cluster_members (
    cluster_id  uuid        NOT NULL REFERENCES logical_clusters (id) ON DELETE CASCADE,
    server_id   uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    roles       text[]      NOT NULL DEFAULT '{}',
    added_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, server_id)
);
CREATE INDEX logical_cluster_members_server_idx ON logical_cluster_members (server_id);

CREATE TABLE cluster_config_items (
    id          uuid        PRIMARY KEY,
    cluster_id  uuid        NOT NULL REFERENCES logical_clusters (id) ON DELETE CASCADE,
    name        text        NOT NULL CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._ -]{0,62}$'),
    kind        text        NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_]{0,31}$'),
    spec        jsonb       NOT NULL,
    roles       text[]      NOT NULL DEFAULT '{}',
    version     integer     NOT NULL DEFAULT 1 CHECK (version >= 1),
    updated_by  text        NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (cluster_id, name)
);

CREATE TABLE drift_reports (
    cluster_id    uuid        NOT NULL REFERENCES logical_clusters (id) ON DELETE CASCADE,
    server_id     uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    item_id       uuid        NOT NULL REFERENCES cluster_config_items (id) ON DELETE CASCADE,
    item_version  integer     NOT NULL,
    in_sync       boolean     NOT NULL,
    observed      jsonb       NOT NULL DEFAULT '{}',
    diff          jsonb       NOT NULL DEFAULT '[]',
    -- Observation error (agent offline, action failed); in_sync is false then.
    error         text        NOT NULL DEFAULT '',
    checked_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (item_id, server_id)
);
CREATE INDEX drift_reports_cluster_idx ON drift_reports (cluster_id, server_id);
CREATE INDEX drift_reports_server_idx ON drift_reports (server_id);

-- +goose Down
DROP TABLE drift_reports;
DROP TABLE cluster_config_items;
DROP TABLE logical_cluster_members;
DROP TABLE logical_clusters;
DROP INDEX servers_maintenance_idx;
ALTER TABLE servers
    DROP COLUMN maintenance_set_by,
    DROP COLUMN maintenance_reason,
    DROP COLUMN maintenance_until;
