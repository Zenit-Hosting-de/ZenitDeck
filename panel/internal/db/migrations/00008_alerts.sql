-- Alerting (Phase 1 step 6, panel/internal/alerts).
--
-- alert_rules hold the scope and condition as JSON documents (validated by the
-- panel, see alerts.Rule). alert_channels keep non-secret settings in config and
-- the secret part (SMTP password, Discord webhook URL, Telegram bot token)
-- envelope-encrypted in secret_enc with the associated data
-- "alert_channels:secret_enc:<id>".
--
-- alerts are the instances of a rule per server (and e.g. per mountpoint or
-- unit, encoded in the fingerprint). At most one open (pending or firing)
-- alert exists per fingerprint; resolved alerts are kept as history until
-- alerts.resolved_retention.
--
-- The maintenance window of a server (servers.maintenance_until) belongs to
-- another milestone; the evaluator reads it only if the column exists.

-- +goose Up
CREATE TABLE alert_rules (
    id                       uuid        PRIMARY KEY,
    name                     text        NOT NULL UNIQUE,
    description              text        NOT NULL DEFAULT '',
    scope                    jsonb       NOT NULL,
    condition_kind           text        NOT NULL
                             CHECK (condition_kind IN ('metric', 'server_offline', 'unit_failed', 'agent_event')),
    condition                jsonb       NOT NULL,
    severity                 text        NOT NULL CHECK (severity IN ('info', 'warning', 'critical')),
    repeat_interval_seconds  integer     NOT NULL DEFAULT 0 CHECK (repeat_interval_seconds >= 0),
    enabled                  boolean     NOT NULL DEFAULT true,
    send_resolved            boolean     NOT NULL DEFAULT true,
    created_by               text        NOT NULL DEFAULT '',
    created_at               timestamptz NOT NULL DEFAULT now(),
    updated_at               timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE alert_channels (
    id          uuid        PRIMARY KEY,
    name        text        NOT NULL UNIQUE,
    kind        text        NOT NULL CHECK (kind IN ('smtp', 'discord', 'telegram')),
    enabled     boolean     NOT NULL DEFAULT true,
    -- Non-secret settings (host, port, recipients, chat id, ...).
    config      jsonb       NOT NULL DEFAULT '{}',
    -- Sealed secret (crypto.Sealer), AAD "alert_channels:secret_enc:<id>".
    secret_enc  bytea,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE alert_rule_channels (
    rule_id     uuid NOT NULL REFERENCES alert_rules (id) ON DELETE CASCADE,
    channel_id  uuid NOT NULL REFERENCES alert_channels (id) ON DELETE CASCADE,
    PRIMARY KEY (rule_id, channel_id)
);
CREATE INDEX alert_rule_channels_channel_idx ON alert_rule_channels (channel_id);

CREATE TABLE alerts (
    id                       uuid             PRIMARY KEY,
    rule_id                  uuid             NOT NULL REFERENCES alert_rules (id) ON DELETE CASCADE,
    server_id                uuid             NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    fingerprint              text             NOT NULL,
    state                    text             NOT NULL CHECK (state IN ('pending', 'firing', 'resolved')),
    severity                 text             NOT NULL CHECK (severity IN ('info', 'warning', 'critical')),
    started_at               timestamptz      NOT NULL,
    firing_at                timestamptz,
    resolved_at              timestamptz,
    last_notified_at         timestamptz,
    notify_count             integer          NOT NULL DEFAULT 0,
    -- Time of the last observation that held the condition (metric value or event).
    last_seen_at             timestamptz      NOT NULL,
    acknowledged_by          text             NOT NULL DEFAULT '',
    acknowledged_by_user_id  uuid             REFERENCES users (id) ON DELETE SET NULL,
    acknowledged_at          timestamptz,
    acknowledge_comment      text             NOT NULL DEFAULT '',
    suppressed               boolean          NOT NULL DEFAULT false,
    value                    double precision NOT NULL DEFAULT 0,
    details                  jsonb            NOT NULL DEFAULT '{}'
);
-- Deduplication: one open alert per fingerprint.
CREATE UNIQUE INDEX alerts_open_fingerprint_idx ON alerts (fingerprint) WHERE state IN ('pending', 'firing');
CREATE INDEX alerts_started_idx ON alerts (started_at DESC, id DESC);
CREATE INDEX alerts_server_idx ON alerts (server_id, started_at DESC);
CREATE INDEX alerts_rule_idx ON alerts (rule_id, started_at DESC);
CREATE INDEX alerts_resolved_idx ON alerts (resolved_at) WHERE state = 'resolved';

CREATE TABLE alert_silences (
    id                  uuid        PRIMARY KEY,
    rule_id             uuid        REFERENCES alert_rules (id) ON DELETE CASCADE,
    server_id           uuid        REFERENCES servers (id) ON DELETE CASCADE,
    starts_at           timestamptz NOT NULL,
    ends_at             timestamptz NOT NULL,
    comment             text        NOT NULL DEFAULT '',
    created_by          text        NOT NULL DEFAULT '',
    created_by_user_id  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    CHECK (rule_id IS NOT NULL OR server_id IS NOT NULL),
    CHECK (ends_at > starts_at)
);
CREATE INDEX alert_silences_ends_idx ON alert_silences (ends_at);

-- +goose Down
DROP TABLE alert_silences;
DROP TABLE alerts;
DROP TABLE alert_rule_channels;
DROP TABLE alert_channels;
DROP TABLE alert_rules;
