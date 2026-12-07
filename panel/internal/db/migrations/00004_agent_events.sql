-- +goose Up
-- Bounded history of agent events (ARCHITECTURE.md 3.3: metrics_dropped,
-- results_dropped, clock_skew, ...). The gateway keeps the newest
-- agent.events_keep rows per server and prunes older ones on insert.
CREATE TABLE agent_events (
    id         bigserial PRIMARY KEY,
    server_id  uuid NOT NULL REFERENCES servers (id) ON DELETE CASCADE,
    time       timestamptz NOT NULL DEFAULT now(),
    kind       text NOT NULL,
    message    text NOT NULL DEFAULT '',
    details    jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX agent_events_server_idx ON agent_events (server_id, id DESC);

-- An enrollment token may re-enroll an existing server (agent enroll --force
-- after a key rotation, an expired or a revoked certificate): the server
-- keeps its id, name, labels and history. No foreign key: a token for a
-- server that was deleted afterwards must fail without being consumed.
ALTER TABLE enroll_tokens ADD COLUMN server_id uuid;

-- +goose Down
ALTER TABLE enroll_tokens DROP COLUMN server_id;
DROP TABLE agent_events;
