-- Kubernetes foundation (Phase 2 step 1, docs/ARCHITECTURE.md 4.2, 5 and 6.2):
-- imported (later also provisioned) Kubernetes clusters, their cluster agents,
-- the link between ZenitDeck servers and Kubernetes nodes, the RBAC mapping of
-- ZenitDeck subjects to Kubernetes ClusterRoles, per user kubeconfig tokens
-- for the kubeconfig proxy and the one-time import tokens.
--
-- k8s_clusters.status: pending (imported, agent never registered), online
-- (agent connected, API server reachable), degraded (agent connected, API
-- server not reachable), offline (agent not connected).
-- api_health is the last Health report of the agent (untrusted, size limited).
-- secrets_enc (envelope encrypted, ARCHITECTURE.md 6.2) is reserved for
-- provisioned clusters (join token, snapshot credentials).
--
-- cluster_agents: one row per registration (the certificate CN is the id,
-- agent_certs.agent_kind = 'cluster'). A re-import revokes the certificates
-- of the previous agents of the cluster.
--
-- k8s_role_bindings: subject_kind user (subject = ZenitDeck username,
-- Kubernetes user "zenitdeck:user:<username>") or role (subject = admin |
-- operator | readonly, Kubernetes group "zenitdeck:role:<role>") bound to a
-- Kubernetes ClusterRole, cluster wide (namespace NULL, ClusterRoleBinding)
-- or in one namespace (RoleBinding). The defaults of ARCHITECTURE.md 5.4 apply
-- for roles without a cluster wide row. panel/internal/k8s/rbac reconciles
-- them into objects labelled zenitdeck.io/managed=true.
--
-- kubeconfig_tokens / import_tokens: only the SHA-256 of the token is stored.
-- helm_repositories and etcd_snapshots follow in later migrations.

-- +goose Up
CREATE TABLE k8s_clusters (
    id            uuid        PRIMARY KEY,
    name          text        NOT NULL UNIQUE CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    origin        text        NOT NULL CHECK (origin IN ('provisioned', 'imported')),
    distribution  text        NOT NULL DEFAULT 'other' CHECK (distribution IN ('k3s', 'rke2', 'kubeadm', 'other')),
    version       text        NOT NULL DEFAULT '',
    agent_mode    text        NOT NULL CHECK (agent_mode IN ('full', 'readonly')),
    status        text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'online', 'degraded', 'offline')),
    api_health    jsonb       NOT NULL DEFAULT '{}',
    config        jsonb       NOT NULL DEFAULT '{}',
    secrets_enc   bytea,
    node_count    integer     NOT NULL DEFAULT 0 CHECK (node_count >= 0),
    created_by    uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz
);

CREATE TABLE cluster_agents (
    id              uuid        PRIMARY KEY,
    k8s_cluster_id  uuid        NOT NULL REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    agent_version   text        NOT NULL DEFAULT '',
    pod_name        text        NOT NULL DEFAULT '',
    registered_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at    timestamptz,
    retired_at      timestamptz
);
CREATE INDEX cluster_agents_cluster_idx ON cluster_agents (k8s_cluster_id);

CREATE TABLE k8s_memberships (
    server_id       uuid        PRIMARY KEY REFERENCES servers (id) ON DELETE CASCADE,
    k8s_cluster_id  uuid        NOT NULL REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    role            text        NOT NULL CHECK (role IN ('control-plane', 'worker', 'etcd')),
    node_name       text        NOT NULL CHECK (length(node_name) BETWEEN 1 AND 253),
    confirmed_by    text        NOT NULL DEFAULT '',
    joined_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (k8s_cluster_id, node_name)
);

CREATE TABLE k8s_role_bindings (
    id                uuid        PRIMARY KEY,
    k8s_cluster_id    uuid        NOT NULL REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    namespace         text        CHECK (namespace ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    subject_kind      text        NOT NULL CHECK (subject_kind IN ('user', 'role')),
    subject           text        NOT NULL CHECK (length(subject) BETWEEN 1 AND 64),
    k8s_cluster_role  text        NOT NULL CHECK (k8s_cluster_role ~ '^[a-z0-9]([a-z0-9:._-]{0,251}[a-z0-9])?$'),
    created_by        text        NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    CHECK (subject_kind <> 'role' OR subject IN ('admin', 'operator', 'readonly'))
);
CREATE UNIQUE INDEX k8s_role_bindings_unique_idx
    ON k8s_role_bindings (k8s_cluster_id, COALESCE(namespace, ''), subject_kind, subject, k8s_cluster_role);

CREATE TABLE kubeconfig_tokens (
    id              uuid        PRIMARY KEY,
    user_id         uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    k8s_cluster_id  uuid        NOT NULL REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    token_hash      bytea       NOT NULL UNIQUE,
    name            text        NOT NULL DEFAULT '',
    expires_at      timestamptz NOT NULL,
    revoked_at      timestamptz,
    last_used_at    timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX kubeconfig_tokens_user_idx ON kubeconfig_tokens (user_id);
CREATE INDEX kubeconfig_tokens_cluster_idx ON kubeconfig_tokens (k8s_cluster_id);

CREATE TABLE import_tokens (
    id              uuid        PRIMARY KEY,
    token_hash      bytea       NOT NULL UNIQUE,
    k8s_cluster_id  uuid        NOT NULL REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    expires_at      timestamptz NOT NULL,
    used_at         timestamptz,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX import_tokens_cluster_idx ON import_tokens (k8s_cluster_id);

-- +goose Down
DROP TABLE import_tokens;
DROP TABLE kubeconfig_tokens;
DROP TABLE k8s_role_bindings;
DROP TABLE k8s_memberships;
DROP TABLE cluster_agents;
DROP TABLE k8s_clusters;
