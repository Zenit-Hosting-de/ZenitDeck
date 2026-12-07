-- Web terminal sessions and their recordings (Phase 1 step 7,
-- docs/ARCHITECTURE.md 3.5, SECURITY.md 4.3). See panel/internal/terminal.
--
-- Sessions keep a snapshot of user and server names so that the record stays
-- meaningful after a user or server was deleted (server_id has no foreign key
-- on purpose; recordings outlive the server).
--
-- A recording is an asciicast v2 file split into chunks. Every chunk is an
-- independent gzip member, sealed with the panel's envelope encryption
-- (crypto.Sealer, associated data "terminal_recording:<session_id>:<seq>").

-- +goose Up
CREATE TABLE terminal_sessions (
    id                  uuid PRIMARY KEY,
    user_id             uuid REFERENCES users (id) ON DELETE SET NULL,
    username            text        NOT NULL,
    server_id           uuid        NOT NULL,
    server_name         text        NOT NULL,
    login_user          text        NOT NULL DEFAULT '',
    client_ip           text        NOT NULL DEFAULT '',
    cols                integer     NOT NULL CHECK (cols BETWEEN 1 AND 1000),
    rows                integer     NOT NULL CHECK (rows BETWEEN 1 AND 1000),
    started_at          timestamptz NOT NULL DEFAULT now(),
    ended_at            timestamptz,
    exit_code           integer,
    end_reason          text        NOT NULL DEFAULT '',
    input_bytes         bigint      NOT NULL DEFAULT 0 CHECK (input_bytes >= 0),
    output_bytes        bigint      NOT NULL DEFAULT 0 CHECK (output_bytes >= 0),
    recording_bytes     bigint      NOT NULL DEFAULT 0 CHECK (recording_bytes >= 0),
    recording_truncated boolean     NOT NULL DEFAULT false
);
CREATE INDEX terminal_sessions_server_idx ON terminal_sessions (server_id, id DESC);
CREATE INDEX terminal_sessions_user_idx ON terminal_sessions (user_id, id DESC);

CREATE TABLE terminal_recording_chunks (
    session_id  uuid        NOT NULL REFERENCES terminal_sessions (id) ON DELETE CASCADE,
    seq         integer     NOT NULL CHECK (seq >= 0),
    data        bytea       NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, seq)
);

-- +goose Down
DROP TABLE terminal_recording_chunks;
DROP TABLE terminal_sessions;
