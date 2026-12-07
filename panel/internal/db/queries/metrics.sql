-- Metrics ingestion and queries. See migrations/00002_metrics.sql.
-- Batches are inserted with one statement per table using parallel arrays
-- (unnest in the select list zips the arrays). Re-sent samples are ignored.

-- name: InsertServerMetrics :execrows
INSERT INTO server_metrics (
    time, server_id, cpu, cpu_iowait, cpu_steal, load1, load5, load15,
    mem_total, mem_used, mem_available, swap_total, swap_used,
    net_rx, net_tx, disk_read, disk_write, disk_used_percent_max, uptime, processes
)
SELECT unnest(@times::timestamptz[]),
       @server_id::uuid,
       unnest(@cpu::float8[]),
       unnest(@cpu_iowait::float8[]),
       unnest(@cpu_steal::float8[]),
       unnest(@load1::float8[]),
       unnest(@load5::float8[]),
       unnest(@load15::float8[]),
       unnest(@mem_total::bigint[]),
       unnest(@mem_used::bigint[]),
       unnest(@mem_available::bigint[]),
       unnest(@swap_total::bigint[]),
       unnest(@swap_used::bigint[]),
       unnest(@net_rx::float8[]),
       unnest(@net_tx::float8[]),
       unnest(@disk_read::float8[]),
       unnest(@disk_write::float8[]),
       unnest(@disk_used_percent_max::float8[]),
       unnest(@uptime::bigint[]),
       unnest(@processes::integer[])
ON CONFLICT DO NOTHING;

-- name: InsertServerDiskMetrics :execrows
INSERT INTO server_disk_metrics (
    time, server_id, mountpoint, device, fstype, total, used, inodes_total, inodes_used
)
SELECT unnest(@times::timestamptz[]),
       @server_id::uuid,
       unnest(@mountpoints::text[]),
       unnest(@devices::text[]),
       unnest(@fstypes::text[]),
       unnest(@totals::bigint[]),
       unnest(@used::bigint[]),
       unnest(@inodes_total::bigint[]),
       unnest(@inodes_used::bigint[])
ON CONFLICT DO NOTHING;

-- name: InsertServerNetMetrics :execrows
INSERT INTO server_net_metrics (
    time, server_id, interface, rx, tx, rx_errors, tx_errors
)
SELECT unnest(@times::timestamptz[]),
       @server_id::uuid,
       unnest(@interfaces::text[]),
       unnest(@rx::float8[]),
       unnest(@tx::float8[]),
       unnest(@rx_errors::bigint[]),
       unnest(@tx_errors::bigint[])
ON CONFLICT DO NOTHING;

-- name: LatestServerMetrics :many
-- Newest sample per requested (still registered) server that is not older than
-- @since. Metrics of deleted servers stay until retention but are not served.
-- One index lookup per server (LATERAL ... LIMIT 1) instead of DISTINCT ON over
-- the whole window.
SELECT m.*
FROM unnest(@server_ids::uuid[]) AS s(id)
JOIN servers ON servers.id = s.id
CROSS JOIN LATERAL (
    SELECT *
    FROM server_metrics
    WHERE server_metrics.server_id = s.id AND server_metrics.time >= @since
    ORDER BY server_metrics.time DESC
    LIMIT 1
) AS m
ORDER BY m.server_id;

-- name: LatestServerMetricsAll :many
-- Newest sample of every registered server that reported since @since.
SELECT m.*
FROM servers s
CROSS JOIN LATERAL (
    SELECT *
    FROM server_metrics
    WHERE server_metrics.server_id = s.id AND server_metrics.time >= @since
    ORDER BY server_metrics.time DESC
    LIMIT 1
) AS m
ORDER BY m.server_id;

-- name: DiskMetricsAt :many
-- Filesystems of the given (server, time) pairs, i.e. of the latest samples.
SELECT d.*
FROM server_disk_metrics d
WHERE (d.server_id, d.time) IN (
    SELECT unnest(@server_ids::uuid[]), unnest(@times::timestamptz[])
)
ORDER BY d.server_id, d.mountpoint;

-- name: NetMetricsAt :many
-- Interfaces of the given (server, time) pairs, i.e. of the latest samples.
SELECT n.*
FROM server_net_metrics n
WHERE (n.server_id, n.time) IN (
    SELECT unnest(@server_ids::uuid[]), unnest(@times::timestamptz[])
)
ORDER BY n.server_id, n.interface;

-- name: RangeServerMetricsRaw :many
-- Buckets of @step_seconds over raw samples in [@from_time, @to_time).
SELECT date_bin(make_interval(secs => @step_seconds::float8), time, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       avg(cpu)::float8                   AS cpu,
       avg(load1)::float8                 AS load1,
       avg(load5)::float8                 AS load5,
       avg(load15)::float8                AS load15,
       avg(mem_used)::float8              AS mem_used,
       max(mem_total)::float8             AS mem_total,
       avg(swap_used)::float8             AS swap_used,
       max(disk_used_percent_max)::float8 AS disk_used_percent_max,
       avg(net_rx)::float8                AS net_rx,
       avg(net_tx)::float8                AS net_tx,
       avg(disk_read)::float8             AS disk_read,
       avg(disk_write)::float8            AS disk_write,
       max(uptime)::float8                AS uptime
FROM server_metrics
WHERE server_id = @server_id AND time >= @from_time AND time < @to_time
GROUP BY 1
ORDER BY 1;

-- name: RangeServerMetrics1m :many
-- Buckets of @step_seconds (a multiple of 60) over the 1 minute aggregate.
SELECT date_bin(make_interval(secs => @step_seconds::float8), bucket, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       avg(cpu)::float8                   AS cpu,
       avg(load1)::float8                 AS load1,
       avg(load5)::float8                 AS load5,
       avg(load15)::float8                AS load15,
       avg(mem_used)::float8              AS mem_used,
       max(mem_total)::float8             AS mem_total,
       avg(swap_used)::float8             AS swap_used,
       max(disk_used_percent_max)::float8 AS disk_used_percent_max,
       avg(net_rx)::float8                AS net_rx,
       avg(net_tx)::float8                AS net_tx,
       avg(disk_read)::float8             AS disk_read,
       avg(disk_write)::float8            AS disk_write,
       max(uptime)::float8                AS uptime
FROM server_metrics_1m
WHERE server_id = @server_id AND server_metrics_1m.bucket >= @from_time AND server_metrics_1m.bucket < @to_time
GROUP BY 1
ORDER BY 1;

-- name: RangeServerMetrics1h :many
-- Buckets of @step_seconds (a multiple of 3600) over the 1 hour aggregate.
SELECT date_bin(make_interval(secs => @step_seconds::float8), bucket, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       avg(cpu)::float8                   AS cpu,
       avg(load1)::float8                 AS load1,
       avg(load5)::float8                 AS load5,
       avg(load15)::float8                AS load15,
       avg(mem_used)::float8              AS mem_used,
       max(mem_total)::float8             AS mem_total,
       avg(swap_used)::float8             AS swap_used,
       max(disk_used_percent_max)::float8 AS disk_used_percent_max,
       avg(net_rx)::float8                AS net_rx,
       avg(net_tx)::float8                AS net_tx,
       avg(disk_read)::float8             AS disk_read,
       avg(disk_write)::float8            AS disk_write,
       max(uptime)::float8                AS uptime
FROM server_metrics_1h
WHERE server_id = @server_id AND server_metrics_1h.bucket >= @from_time AND server_metrics_1h.bucket < @to_time
GROUP BY 1
ORDER BY 1;

-- name: RangeDiskUsedPercentRaw :many
-- Highest used percentage per mountpoint and bucket over raw samples.
SELECT date_bin(make_interval(secs => @step_seconds::float8), time, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       mountpoint,
       COALESCE(max(used::float8 * 100 / NULLIF(total, 0)), 0)::float8 AS used_percent
FROM server_disk_metrics
WHERE server_id = @server_id AND time >= @from_time AND time < @to_time
GROUP BY 1, 2
ORDER BY 2, 1;

-- name: RangeDiskUsedPercent1h :many
-- Highest used percentage per mountpoint and bucket over the 1 hour aggregate.
SELECT date_bin(make_interval(secs => @step_seconds::float8), bucket, timestamptz '1970-01-01 00:00:00+00')::timestamptz AS bucket,
       mountpoint,
       COALESCE(max(used_percent_max), 0)::float8 AS used_percent
FROM server_disk_metrics_1h
WHERE server_id = @server_id AND server_disk_metrics_1h.bucket >= @from_time AND server_disk_metrics_1h.bucket < @to_time
GROUP BY 1, 2
ORDER BY 2, 1;

-- name: DeleteServerMetricsBefore :execrows
-- Retention fallback without TimescaleDB.
DELETE FROM server_metrics WHERE time < @before;

-- name: DeleteServerDiskMetricsBefore :execrows
DELETE FROM server_disk_metrics WHERE time < @before;

-- name: DeleteServerNetMetricsBefore :execrows
DELETE FROM server_net_metrics WHERE time < @before;
