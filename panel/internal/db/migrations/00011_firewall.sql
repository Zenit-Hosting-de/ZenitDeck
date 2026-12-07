-- Firewall management (Phase 1 step 9, docs/ARCHITECTURE.md 3.4,
-- SECURITY.md 4.3/4.6). See panel/internal/firewall.
--
-- firewall_templates are reusable, named rulesets (e.g. "webserver",
-- "k3s node"). ruleset is the normalized JSON form (firewall.Ruleset).
--
-- firewall_applies records every change of a server firewall:
--   planned     -> stored, job "firewall.apply" queued
--   applied     -> active on the server, waiting for the confirmation over a
--                  new agent connection (rollback_deadline = agent rollback)
--   confirmed   -> confirmed, permanent
--   rolled_back -> the agent restored previous_ruleset (missing confirmation
--                  or RollbackFirewall)
--   failed      -> rejected by the agent or outcome unknown
-- At most one apply per server is planned/applied at a time (partial unique
-- index). server_id has a foreign key: the history goes with the server (the
-- audit log keeps the full rulesets of every change).

-- +goose Up
CREATE TABLE firewall_templates (
    id           uuid        PRIMARY KEY,
    name         text        NOT NULL UNIQUE CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._ -]{0,62}$'),
    description  text        NOT NULL DEFAULT '' CHECK (length(description) <= 1000),
    ruleset      jsonb       NOT NULL,
    created_by   text        NOT NULL DEFAULT '',
    updated_by   text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE firewall_applies (
    id                     uuid        PRIMARY KEY,
    server_id              uuid        NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    ruleset                jsonb       NOT NULL,
    ruleset_hash           text        NOT NULL,
    previous_ruleset       jsonb,
    template_name          text        NOT NULL DEFAULT '',
    state                  text        NOT NULL DEFAULT 'planned'
                           CHECK (state IN ('planned', 'applied', 'confirmed', 'rolled_back', 'failed')),
    warnings               jsonb       NOT NULL DEFAULT '[]',
    rollback_after_seconds integer     NOT NULL CHECK (rollback_after_seconds BETWEEN 1 AND 3600),
    rollback_deadline      timestamptz,
    job_id                 uuid,
    reverts_apply_id       uuid,
    error                  text        NOT NULL DEFAULT '',
    created_by             text        NOT NULL DEFAULT '',
    created_by_user_id     uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now(),
    applied_at             timestamptz,
    finished_at            timestamptz
);
CREATE INDEX firewall_applies_server_idx ON firewall_applies (server_id, id DESC);
CREATE UNIQUE INDEX firewall_applies_active_idx ON firewall_applies (server_id)
    WHERE state IN ('planned', 'applied');

-- +goose Down
DROP TABLE firewall_applies;
DROP TABLE firewall_templates;
