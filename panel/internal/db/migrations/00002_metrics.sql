-- Server metrics (see docs/ARCHITECTURE.md, section 6).
--
-- The plain tables and views below work on any PostgreSQL >= 16. When the
-- TimescaleDB extension is available (installed or installable and preloaded)
-- the DO block at the end turns the raw tables into hypertables, enables
-- compression and replaces the plain *_1m / *_1h views with continuous
-- aggregates of the same shape, so queries do not need to know which variant is
-- active.
--
-- Retention and compression policies depend on the panel configuration and are
-- applied by the panel at startup (metrics.ApplyRetention). Without TimescaleDB
-- the panel deletes expired raw rows itself; the plain views then aggregate the
-- raw data on the fly and therefore only reach back as far as raw retention.
--
-- The continuous aggregates are created WITH NO DATA, which TimescaleDB allows
-- inside a transaction, so this migration runs transactionally (all or nothing)
-- and the conditional TimescaleDB part can live in a single DO block.

-- +goose Up
CREATE TABLE server_metrics (
    time                  timestamptz      NOT NULL,
    server_id             uuid             NOT NULL,
    cpu                   double precision NOT NULL,
    cpu_iowait            double precision NOT NULL,
    cpu_steal             double precision NOT NULL,
    load1                 double precision NOT NULL,
    load5                 double precision NOT NULL,
    load15                double precision NOT NULL,
    mem_total             bigint           NOT NULL,
    mem_used              bigint           NOT NULL,
    mem_available         bigint           NOT NULL,
    swap_total            bigint           NOT NULL,
    swap_used             bigint           NOT NULL,
    -- Sum over all interfaces, bytes per second.
    net_rx                double precision NOT NULL,
    net_tx                double precision NOT NULL,
    -- Bytes per second over all physical disks.
    disk_read             double precision NOT NULL,
    disk_write            double precision NOT NULL,
    -- Highest used percentage of all mounted filesystems.
    disk_used_percent_max double precision NOT NULL,
    uptime                bigint           NOT NULL,
    processes             integer          NOT NULL
);
-- Unique so that samples re-sent after a reconnect are ignored (ON CONFLICT DO NOTHING).
CREATE UNIQUE INDEX server_metrics_server_time_idx ON server_metrics (server_id, time DESC);
-- Used by the retention fallback; TimescaleDB would create the same index itself.
CREATE INDEX server_metrics_time_idx ON server_metrics (time DESC);

CREATE TABLE server_disk_metrics (
    time          timestamptz NOT NULL,
    server_id     uuid        NOT NULL,
    mountpoint    text        NOT NULL,
    device        text        NOT NULL,
    fstype        text        NOT NULL,
    total         bigint      NOT NULL,
    used          bigint      NOT NULL,
    inodes_total  bigint      NOT NULL,
    inodes_used   bigint      NOT NULL
);
CREATE UNIQUE INDEX server_disk_metrics_server_time_idx ON server_disk_metrics (server_id, time DESC, mountpoint);
CREATE INDEX server_disk_metrics_time_idx ON server_disk_metrics (time DESC);

CREATE TABLE server_net_metrics (
    time       timestamptz      NOT NULL,
    server_id  uuid             NOT NULL,
    interface  text             NOT NULL,
    rx         double precision NOT NULL,
    tx         double precision NOT NULL,
    rx_errors  bigint           NOT NULL,
    tx_errors  bigint           NOT NULL
);
CREATE UNIQUE INDEX server_net_metrics_server_time_idx ON server_net_metrics (server_id, time DESC, interface);
CREATE INDEX server_net_metrics_time_idx ON server_net_metrics (time DESC);

-- Fallback aggregates (plain views). Replaced by continuous aggregates with the
-- same columns when TimescaleDB is available. Buckets are aligned to the Unix epoch
-- like time_bucket().
CREATE VIEW server_metrics_1m AS
SELECT date_bin('1 minute', time, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       server_id,
       avg(cpu)                   AS cpu,
       max(cpu)::double precision AS cpu_max,
       avg(cpu_iowait)            AS cpu_iowait,
       avg(cpu_steal)             AS cpu_steal,
       avg(load1)                 AS load1,
       avg(load5)                 AS load5,
       avg(load15)                AS load15,
       max(mem_total)::bigint AS mem_total,
       avg(mem_used)::bigint      AS mem_used,
       max(mem_used)::bigint AS mem_used_max,
       avg(mem_available)::bigint AS mem_available,
       max(swap_total)::bigint AS swap_total,
       avg(swap_used)::bigint     AS swap_used,
       avg(net_rx)                AS net_rx,
       max(net_rx)::double precision AS net_rx_max,
       avg(net_tx)                AS net_tx,
       max(net_tx)::double precision AS net_tx_max,
       avg(disk_read)             AS disk_read,
       avg(disk_write)            AS disk_write,
       max(disk_used_percent_max)::double precision AS disk_used_percent_max,
       max(uptime)::bigint AS uptime,
       avg(processes)::integer    AS processes,
       count(*)                   AS samples
FROM server_metrics
GROUP BY 1, 2;

CREATE VIEW server_metrics_1h AS
SELECT date_bin('1 hour', time, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       server_id,
       avg(cpu)                   AS cpu,
       max(cpu)::double precision AS cpu_max,
       avg(cpu_iowait)            AS cpu_iowait,
       avg(cpu_steal)             AS cpu_steal,
       avg(load1)                 AS load1,
       avg(load5)                 AS load5,
       avg(load15)                AS load15,
       max(mem_total)::bigint AS mem_total,
       avg(mem_used)::bigint      AS mem_used,
       max(mem_used)::bigint AS mem_used_max,
       avg(mem_available)::bigint AS mem_available,
       max(swap_total)::bigint AS swap_total,
       avg(swap_used)::bigint     AS swap_used,
       avg(net_rx)                AS net_rx,
       max(net_rx)::double precision AS net_rx_max,
       avg(net_tx)                AS net_tx,
       max(net_tx)::double precision AS net_tx_max,
       avg(disk_read)             AS disk_read,
       avg(disk_write)            AS disk_write,
       max(disk_used_percent_max)::double precision AS disk_used_percent_max,
       max(uptime)::bigint AS uptime,
       avg(processes)::integer    AS processes,
       count(*)                   AS samples
FROM server_metrics
GROUP BY 1, 2;

CREATE VIEW server_disk_metrics_1h AS
SELECT date_bin('1 hour', time, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       server_id,
       mountpoint,
       max(total)::bigint AS total,
       max(used)::bigint AS used,
       max(used::double precision * 100 / NULLIF(total, 0))::double precision AS used_percent_max
FROM server_disk_metrics
GROUP BY 1, 2, 3;

-- +goose StatementBegin
DO $timescale$
DECLARE
    have_ext boolean;
BEGIN
    SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb') INTO have_ext;

    IF NOT have_ext THEN
        IF NOT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'timescaledb') THEN
            RAISE NOTICE 'zenitdeck: TimescaleDB is not available, using plain tables for metrics';
            RETURN;
        END IF;
        IF position('timescaledb' IN current_setting('shared_preload_libraries', true)) = 0 THEN
            RAISE NOTICE 'zenitdeck: TimescaleDB is installed but not in shared_preload_libraries, using plain tables for metrics';
            RETURN;
        END IF;
        BEGIN
            CREATE EXTENSION IF NOT EXISTS timescaledb;
        EXCEPTION WHEN OTHERS THEN
            RAISE NOTICE 'zenitdeck: cannot create extension timescaledb (%), using plain tables for metrics', SQLERRM;
            RETURN;
        END;
    END IF;

    PERFORM create_hypertable('server_metrics', by_range('time', INTERVAL '1 day'));
    PERFORM create_hypertable('server_disk_metrics', by_range('time', INTERVAL '1 day'));
    PERFORM create_hypertable('server_net_metrics', by_range('time', INTERVAL '1 day'));

    -- Compression settings; the compression policy itself is configurable and set
    -- by the panel at startup.
    ALTER TABLE server_metrics SET (timescaledb.compress, timescaledb.compress_segmentby = 'server_id', timescaledb.compress_orderby = 'time DESC');
    ALTER TABLE server_disk_metrics SET (timescaledb.compress, timescaledb.compress_segmentby = 'server_id, mountpoint', timescaledb.compress_orderby = 'time DESC');
    ALTER TABLE server_net_metrics SET (timescaledb.compress, timescaledb.compress_segmentby = 'server_id, interface', timescaledb.compress_orderby = 'time DESC');

    DROP VIEW server_metrics_1m;
    DROP VIEW server_metrics_1h;
    DROP VIEW server_disk_metrics_1h;

    -- Real-time aggregation (materialized_only = false) so that the newest buckets
    -- are always included even before the refresh policy ran.
    EXECUTE format($cagg$
        CREATE MATERIALIZED VIEW %I
        WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
        SELECT time_bucket(%L::interval, time) AS bucket,
               server_id,
               avg(cpu)                   AS cpu,
               max(cpu)                   AS cpu_max,
               avg(cpu_iowait)            AS cpu_iowait,
               avg(cpu_steal)             AS cpu_steal,
               avg(load1)                 AS load1,
               avg(load5)                 AS load5,
               avg(load15)                AS load15,
               max(mem_total)             AS mem_total,
               avg(mem_used)::bigint      AS mem_used,
               max(mem_used)              AS mem_used_max,
               avg(mem_available)::bigint AS mem_available,
               max(swap_total)            AS swap_total,
               avg(swap_used)::bigint     AS swap_used,
               avg(net_rx)                AS net_rx,
               max(net_rx)                AS net_rx_max,
               avg(net_tx)                AS net_tx,
               max(net_tx)                AS net_tx_max,
               avg(disk_read)             AS disk_read,
               avg(disk_write)            AS disk_write,
               max(disk_used_percent_max) AS disk_used_percent_max,
               max(uptime)                AS uptime,
               avg(processes)::integer    AS processes,
               count(*)                   AS samples
        FROM server_metrics
        GROUP BY 1, 2
        WITH NO DATA
    $cagg$, 'server_metrics_1m', '1 minute');

    EXECUTE format($cagg$
        CREATE MATERIALIZED VIEW %I
        WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
        SELECT time_bucket(%L::interval, time) AS bucket,
               server_id,
               avg(cpu)                   AS cpu,
               max(cpu)                   AS cpu_max,
               avg(cpu_iowait)            AS cpu_iowait,
               avg(cpu_steal)             AS cpu_steal,
               avg(load1)                 AS load1,
               avg(load5)                 AS load5,
               avg(load15)                AS load15,
               max(mem_total)             AS mem_total,
               avg(mem_used)::bigint      AS mem_used,
               max(mem_used)              AS mem_used_max,
               avg(mem_available)::bigint AS mem_available,
               max(swap_total)            AS swap_total,
               avg(swap_used)::bigint     AS swap_used,
               avg(net_rx)                AS net_rx,
               max(net_rx)                AS net_rx_max,
               avg(net_tx)                AS net_tx,
               max(net_tx)                AS net_tx_max,
               avg(disk_read)             AS disk_read,
               avg(disk_write)            AS disk_write,
               max(disk_used_percent_max) AS disk_used_percent_max,
               max(uptime)                AS uptime,
               avg(processes)::integer    AS processes,
               count(*)                   AS samples
        FROM server_metrics
        GROUP BY 1, 2
        WITH NO DATA
    $cagg$, 'server_metrics_1h', '1 hour');

    EXECUTE $cagg$
        CREATE MATERIALIZED VIEW server_disk_metrics_1h
        WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
        SELECT time_bucket('1 hour'::interval, time) AS bucket,
               server_id,
               mountpoint,
               max(total)                                           AS total,
               max(used)                                            AS used,
               max(used::double precision * 100 / NULLIF(total, 0)) AS used_percent_max
        FROM server_disk_metrics
        GROUP BY 1, 2, 3
        WITH NO DATA
    $cagg$;

    -- Refresh windows cover late samples the agent delivers after a reconnect
    -- (buffer_max_minutes, default 60). They must stay inside raw retention, which
    -- metrics.Config.Validate enforces (retention_raw >= 2 days).
    PERFORM add_continuous_aggregate_policy('server_metrics_1m',
        start_offset => INTERVAL '3 hours', end_offset => INTERVAL '1 minute', schedule_interval => INTERVAL '1 minute');
    PERFORM add_continuous_aggregate_policy('server_metrics_1h',
        start_offset => INTERVAL '1 day', end_offset => INTERVAL '1 hour', schedule_interval => INTERVAL '30 minutes');
    PERFORM add_continuous_aggregate_policy('server_disk_metrics_1h',
        start_offset => INTERVAL '1 day', end_offset => INTERVAL '1 hour', schedule_interval => INTERVAL '30 minutes');
END
$timescale$;
-- +goose StatementEnd

-- +goose Down
-- Works for both variants: continuous aggregates are dropped with their
-- hypertable, plain views with CASCADE. The extension itself is left installed.
DROP TABLE server_net_metrics CASCADE;
DROP TABLE server_disk_metrics CASCADE;
DROP TABLE server_metrics CASCADE;
