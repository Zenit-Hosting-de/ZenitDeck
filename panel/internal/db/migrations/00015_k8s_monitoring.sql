-- Kubernetes monitoring (Phase 2 step 4, panel/internal/k8s/k8smonitor,
-- panel/internal/alerts k8s rule sources).
--
-- k8s_metrics holds the usage the panel reads periodically from
-- metrics.k8s.io (metrics-server) through the cluster tunnel, one row per
-- collection and object: scope 'cluster' (sums, node and pod counts, warning
-- event rate), 'node' and 'pod'. Like 00002_metrics.sql it is a plain table on
-- any PostgreSQL >= 16; with TimescaleDB available the DO block turns it into
-- a hypertable with compression. Retention (and the compression policy)
-- depend on the panel configuration (k8s_monitoring.retention,
-- compress_after) and are applied by the panel at startup
-- (k8smonitor.ApplyRetention); without TimescaleDB the panel deletes expired
-- rows itself (k8smonitor.RunCleanup). There is no foreign key to
-- k8s_clusters (hypertable, like server_metrics); rows of deleted clusters
-- expire with the retention.
--
-- k8s_cluster_health is the latest collected health per cluster (JSON
-- document k8smonitor.Health), so that health and problems survive a panel
-- restart.
--
-- k8s_alerts are the instances of the Kubernetes alert rules (configured in
-- alerts.kubernetes_rules, evaluated by alerts.K8sEvaluator): one open
-- (pending or firing) alert per fingerprint (rule + cluster + object).

-- +goose Up
CREATE TABLE k8s_metrics (
    time                       timestamptz      NOT NULL,
    k8s_cluster_id             uuid             NOT NULL,
    scope                      text             NOT NULL CHECK (scope IN ('cluster', 'node', 'pod')),
    -- Pods only.
    namespace                  text             NOT NULL DEFAULT '',
    -- Node or pod name ('' for scope cluster).
    name                       text             NOT NULL DEFAULT '',
    cpu_cores                  double precision NOT NULL DEFAULT 0,
    memory_bytes               bigint           NOT NULL DEFAULT 0,
    -- Nodes and cluster: allocatable resources at collection time.
    cpu_allocatable_cores      double precision NOT NULL DEFAULT 0,
    memory_allocatable_bytes   bigint           NOT NULL DEFAULT 0,
    -- Cluster only.
    nodes_total                integer          NOT NULL DEFAULT 0,
    nodes_ready                integer          NOT NULL DEFAULT 0,
    pods_running               integer          NOT NULL DEFAULT 0,
    pods_failing               integer          NOT NULL DEFAULT 0,
    warning_events_per_minute  double precision NOT NULL DEFAULT 0
);
-- Unique: a collection written twice is ignored (ON CONFLICT DO NOTHING).
CREATE UNIQUE INDEX k8s_metrics_object_time_idx ON k8s_metrics (k8s_cluster_id, scope, namespace, name, time DESC);
CREATE INDEX k8s_metrics_time_idx ON k8s_metrics (time DESC);

CREATE TABLE k8s_cluster_health (
    k8s_cluster_id  uuid        PRIMARY KEY REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    state           text        NOT NULL CHECK (state IN ('unknown', 'healthy', 'warning', 'critical', 'unreachable')),
    checked_at      timestamptz NOT NULL,
    health          jsonb       NOT NULL DEFAULT '{}'
);

CREATE TABLE k8s_alerts (
    id                uuid             PRIMARY KEY,
    -- Name of the rule in alerts.kubernetes_rules.
    rule              text             NOT NULL CHECK (length(rule) BETWEEN 1 AND 100),
    kind              text             NOT NULL CHECK (kind IN ('k8s_node_not_ready', 'k8s_pod_crashloop',
                                       'k8s_cluster_unreachable', 'k8s_pvc_pending', 'k8s_cert_expiry')),
    k8s_cluster_id    uuid             NOT NULL REFERENCES k8s_clusters (id) ON DELETE CASCADE,
    -- Node, "<namespace>/<pod>", "<namespace>/<pvc>", certificate source or ''.
    object            text             NOT NULL DEFAULT '',
    fingerprint       text             NOT NULL,
    state             text             NOT NULL CHECK (state IN ('pending', 'firing', 'resolved')),
    severity          text             NOT NULL CHECK (severity IN ('info', 'warning', 'critical')),
    started_at        timestamptz      NOT NULL,
    firing_at         timestamptz,
    resolved_at       timestamptz,
    last_seen_at      timestamptz      NOT NULL,
    last_notified_at  timestamptz,
    notify_count      integer          NOT NULL DEFAULT 0,
    value             double precision NOT NULL DEFAULT 0,
    details           jsonb            NOT NULL DEFAULT '{}'
);
CREATE UNIQUE INDEX k8s_alerts_open_fingerprint_idx ON k8s_alerts (fingerprint) WHERE state IN ('pending', 'firing');
CREATE INDEX k8s_alerts_cluster_idx ON k8s_alerts (k8s_cluster_id, started_at DESC);
CREATE INDEX k8s_alerts_resolved_idx ON k8s_alerts (resolved_at) WHERE state = 'resolved';

-- +goose StatementBegin
DO $timescale$
DECLARE
    have_ext boolean;
BEGIN
    SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb') INTO have_ext;

    IF NOT have_ext THEN
        IF NOT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'timescaledb') THEN
            RAISE NOTICE 'zenitdeck: TimescaleDB is not available, using a plain table for k8s_metrics';
            RETURN;
        END IF;
        IF position('timescaledb' IN current_setting('shared_preload_libraries', true)) = 0 THEN
            RAISE NOTICE 'zenitdeck: TimescaleDB is installed but not in shared_preload_libraries, using a plain table for k8s_metrics';
            RETURN;
        END IF;
        BEGIN
            CREATE EXTENSION IF NOT EXISTS timescaledb;
        EXCEPTION WHEN OTHERS THEN
            RAISE NOTICE 'zenitdeck: cannot create extension timescaledb (%), using a plain table for k8s_metrics', SQLERRM;
            RETURN;
        END;
    END IF;

    PERFORM create_hypertable('k8s_metrics', by_range('time', INTERVAL '1 day'));
    -- Compression settings; the compression policy itself is configurable and
    -- set by the panel at startup.
    ALTER TABLE k8s_metrics SET (timescaledb.compress,
        timescaledb.compress_segmentby = 'k8s_cluster_id, scope',
        timescaledb.compress_orderby = 'namespace, name, time DESC');
END
$timescale$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE k8s_alerts;
DROP TABLE k8s_cluster_health;
DROP TABLE k8s_metrics CASCADE;
