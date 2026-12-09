package dbconn_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/dbconn"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smonitor"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/server"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/setup"
)

const (
	timescaleImage = "timescale/timescaledb:2.17.2-pg16"
	postgresImage  = "postgres:16-alpine"
)

// startCluster starts TimescaleDB and creates the roles the way
// install-panel.sh --with-local-db does: zd_owner owns the database (and
// migrates), zd_app is the runtime role. It returns the URL of both and the
// superuser's URL of the panel database.
func startCluster(t *testing.T, image string) (ownerURL, appURL, suURL string) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	pg, err := postgres.Run(ctx, image,
		postgres.WithDatabase("postgres"),
		postgres.WithUsername("superuser"),
		postgres.WithPassword("superuser"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, pg)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	su := connect(t, dsn)
	exec(t, su, "CREATE ROLE zd_owner LOGIN PASSWORD 'owner-pw'")
	exec(t, su, "CREATE ROLE zd_app LOGIN PASSWORD 'app-pw'")
	exec(t, su, "CREATE DATABASE zd OWNER zd_owner")
	exec(t, su, "REVOKE ALL ON DATABASE zd FROM PUBLIC")
	exec(t, su, "GRANT CONNECT ON DATABASE zd TO zd_app")
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/zd"
	suZD := connect(t, u.String())
	// As the installer: the extension is created by the superuser before
	// the first migration.
	if image == timescaleImage {
		exec(t, suZD, "CREATE EXTENSION IF NOT EXISTS timescaledb")
	}
	host, port, _ := net.SplitHostPort(u.Host)
	ownerURL = fmt.Sprintf("postgres://zd_owner:owner-pw@%s/zd?sslmode=disable", net.JoinHostPort(host, port))
	appURL = fmt.Sprintf("postgres://zd_app:app-pw@%s/zd?sslmode=disable", net.JoinHostPort(host, port))
	return ownerURL, appURL, u.String()
}

func connect(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	p, err := dbconn.Open(context.Background(), dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func exec(t *testing.T, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func testConfig(t *testing.T, appURL, ownerURL string) config.Config {
	t.Helper()
	key, err := crypto.GenerateKEKString()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"ZENITDECK_DATABASE_URL":           appURL,
		"ZENITDECK_MIGRATION_DATABASE_URL": ownerURL,
		"ZENITDECK_MASTER_KEY":             key,
		"ZENITDECK_PUBLIC_URL":             "https://127.0.0.1",
		"ZENITDECK_HTTP_LISTEN":            "127.0.0.1:0",
		"ZENITDECK_AGENT_LISTEN":           "127.0.0.1:0",
		"ZENITDECK_AGENT_ENDPOINT":         "127.0.0.1:8443",
		"ZENITDECK_TELEMETRY_LISTEN":       "127.0.0.1:0",
		"ZENITDECK_RELEASES_DIR":           t.TempDir(),
		"ZENITDECK_AGENT_VERSION":          "latest",
	}
	cfg, err := config.Load("", func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.Argon2 = config.Argon2Config{MemoryKiB: 1024, Time: 1, Threads: 1}
	return cfg
}

// TestSeparateRoles migrates with the owner role and proves that the
// runtime role runs the panel but cannot change the schema, and that the
// TimescaleDB jobs (they run as the owner) keep working.
func TestSeparateRoles(t *testing.T) {
	ownerURL, appURL, suURL := startCluster(t, timescaleImage)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := testConfig(t, appURL, ownerURL)

	// Before the first migration the runtime role cannot create the schema.
	if err := dbconn.Migrate(ctx, config.Config{DB: config.DBConfig{URL: appURL}}, log); err == nil {
		t.Fatal("Migrate without migration role succeeded")
	}
	app := connect(t, appURL)
	if _, err := app.Exec(ctx, "CREATE TABLE early (id int)"); !dbconn.InsufficientPrivilege(err) {
		t.Fatalf("runtime role created a table before the migration: %v", err)
	}

	// Twice: idempotent (grants, policies).
	for i := range 2 {
		if err := dbconn.Migrate(ctx, cfg, log); err != nil {
			t.Fatalf("migrate %d: %v", i, err)
		}
	}
	owner := connect(t, ownerURL)

	t.Run("runtime role cannot change the schema", func(t *testing.T) {
		for _, sql := range []string{
			"CREATE TABLE evil (id int)",
			"CREATE SCHEMA evil",
			"CREATE FUNCTION evil() RETURNS int LANGUAGE sql AS 'SELECT 1'",
			"CREATE VIEW evil AS SELECT 1",
			"DROP TABLE servers",
			"ALTER TABLE users ADD COLUMN evil int",
			"ALTER TABLE audit_log DISABLE TRIGGER audit_log_no_update",
			"DROP TRIGGER audit_log_no_truncate ON audit_log",
			"CREATE INDEX evil ON servers (name)",
			"TRUNCATE agent_events",
			"TRUNCATE audit_log",
			"UPDATE audit_log SET actor = 'evil'",
			"DELETE FROM audit_log",
			"INSERT INTO goose_db_version (version_id, is_applied) VALUES (999999, true)",
			"DELETE FROM goose_db_version",
			"UPDATE goose_db_version SET is_applied = false",
			"SELECT remove_retention_policy('server_metrics')",
			"SELECT add_retention_policy('server_metrics', INTERVAL '1 hour', if_not_exists => true)",
			"DROP MATERIALIZED VIEW server_metrics_1m",
			"SELECT remove_retention_policy('k8s_metrics')",
		} {
			if _, err := app.Exec(ctx, sql); err == nil {
				t.Errorf("runtime role may run %q", sql)
			} else if !dbconn.InsufficientPrivilege(err) {
				t.Logf("%s: %v (not 42501, still refused)", sql, err)
			}
		}
		var version int64
		if err := app.QueryRow(ctx, "SELECT max(version_id) FROM goose_db_version").Scan(&version); err != nil || version == 0 {
			t.Fatalf("runtime role cannot read the schema version: %d, %v", version, err)
		}
	})

	t.Run("panel runs with the runtime role", func(t *testing.T) {
		// server.New applies migrations (none pending) and the metrics
		// policies (unchanged) with the runtime role.
		a, err := server.New(ctx, cfg, log)
		if err != nil {
			t.Fatalf("server.New with runtime role: %v", err)
		}
		defer a.Close()
		if _, err := a.CreateUser(ctx, "alice", "Alice", "correct-horse-battery-staple", auth.RoleAdmin); err != nil {
			t.Fatalf("create user: %v", err)
		}
		if _, err := a.StageSigningKey(ctx); err != nil {
			t.Fatalf("stage signing key: %v", err)
		}
		if broken, err := a.VerifyAudit(ctx); err != nil || broken != 0 {
			t.Fatalf("verify audit: broken at %d, %v", broken, err)
		}
		var entries int
		if err := app.QueryRow(ctx, "SELECT count(*) FROM audit_log").Scan(&entries); err != nil || entries < 2 {
			t.Fatalf("audit entries %d, %v", entries, err)
		}
		// Metrics: new hypertable chunks are created on insert by the
		// runtime role (owned by the hypertable owner).
		sid := uuid.New()
		exec(t, app, "INSERT INTO servers (id, name) VALUES ($1, 'web01')", sid)
		now := time.Now().UTC().Truncate(time.Minute)
		for _, ts := range []time.Time{now.Add(-72 * time.Hour), now.Add(-30 * time.Hour), now.Add(-5 * time.Minute)} {
			exec(t, app, `INSERT INTO server_metrics (time, server_id, cpu, cpu_iowait, cpu_steal, load1, load5, load15,
				mem_total, mem_used, mem_available, swap_total, swap_used, net_rx, net_tx, disk_read, disk_write,
				disk_used_percent_max, uptime, processes)
				VALUES ($1, $2, 0.5, 0, 0, 1, 1, 1, 100, 50, 50, 0, 0, 1, 1, 1, 1, 10, 100, 42)`, ts, sid)
		}
		var chunkOwners int
		if err := owner.QueryRow(ctx, `SELECT count(DISTINCT pg_get_userbyid(c.relowner)) FROM timescaledb_information.chunks ch
			JOIN pg_class c ON c.relname = ch.chunk_name
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = ch.chunk_schema
			WHERE ch.hypertable_name = 'server_metrics' AND pg_get_userbyid(c.relowner) <> 'zd_owner'`).Scan(&chunkOwners); err != nil {
			t.Fatal(err)
		}
		if chunkOwners != 0 {
			t.Fatal("chunks created by the runtime role are not owned by the schema owner")
		}

		// The policy jobs run as their owner: refresh the continuous
		// aggregates and apply retention like the scheduler does.
		rows, err := owner.Query(ctx, `SELECT job_id, proc_name, owner::text FROM timescaledb_information.jobs
			WHERE proc_name IN ('policy_refresh_continuous_aggregate', 'policy_retention', 'policy_compression') ORDER BY job_id`)
		if err != nil {
			t.Fatal(err)
		}
		type job struct {
			id          int
			proc, owner string
		}
		var jobs []job
		for rows.Next() {
			var j job
			if err := rows.Scan(&j.id, &j.proc, &j.owner); err != nil {
				t.Fatal(err)
			}
			jobs = append(jobs, j)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(jobs) == 0 {
			t.Fatal("no TimescaleDB policy jobs")
		}
		for _, j := range jobs {
			if j.owner != "zd_owner" {
				t.Errorf("job %d (%s) owned by %s", j.id, j.proc, j.owner)
			}
			if _, err := owner.Exec(ctx, fmt.Sprintf("CALL run_job(%d)", j.id)); err != nil {
				t.Errorf("run job %d (%s): %v", j.id, j.proc, err)
			}
		}
		var buckets int
		if err := app.QueryRow(ctx, "SELECT count(*) FROM server_metrics_1m WHERE server_id = $1", sid).Scan(&buckets); err != nil {
			t.Fatalf("runtime role reads the continuous aggregate: %v", err)
		}
		if buckets == 0 {
			t.Fatal("continuous aggregate empty after refresh")
		}
		if err := app.QueryRow(ctx, "SELECT count(*) FROM server_metrics_1h").Scan(&buckets); err != nil {
			t.Fatalf("runtime role reads server_metrics_1h: %v", err)
		}
	})

	t.Run("changed retention needs the migration role", func(t *testing.T) {
		changed := cfg
		changed.Metrics.RetentionRaw = metrics.Duration{Duration: cfg.Metrics.RetentionRaw.Duration + 24*time.Hour}
		if _, err := metrics.ApplyRetention(ctx, app, changed.Metrics, log); !dbconn.InsufficientPrivilege(err) {
			t.Fatalf("runtime role changed a retention policy: %v", err)
		}
		if err := dbconn.Migrate(ctx, changed, log); err != nil {
			t.Fatal(err)
		}
		if _, err := metrics.ApplyRetention(ctx, app, changed.Metrics, log); err != nil {
			t.Fatalf("unchanged policies with the runtime role: %v", err)
		}
		changed.K8sMonitoring.Retention.Duration += 24 * time.Hour
		if _, err := k8smonitor.ApplyRetention(ctx, app, changed.K8sMonitoring, log); !dbconn.InsufficientPrivilege(err) {
			t.Fatalf("runtime role changed the k8s retention policy: %v", err)
		}
		if err := dbconn.Migrate(ctx, changed, log); err != nil {
			t.Fatal(err)
		}
		if _, err := k8smonitor.ApplyRetention(ctx, app, changed.K8sMonitoring, log); err != nil {
			t.Fatalf("unchanged k8s policies with the runtime role: %v", err)
		}
	})

	t.Run("check", func(t *testing.T) {
		got := setup.CheckRoles(ctx, app, owner)
		if len(got) != 1 || got[0].Level != setup.LevelOK {
			t.Fatalf("separate roles: %+v", got)
		}
		got = setup.CheckRoles(ctx, owner, nil)
		if len(got) != 1 || got[0].Level != setup.LevelOK {
			t.Fatalf("single role: %+v", got)
		}
		got = setup.CheckRoles(ctx, owner, owner)
		if len(got) != 1 || got[0].Level != setup.LevelWarn {
			t.Fatalf("same role twice: %+v", got)
		}
		// A table the runtime role cannot use is reported.
		exec(t, owner, "CREATE TABLE ungranted (id int)")
		exec(t, owner, "REVOKE ALL ON ungranted FROM zd_app")
		got = setup.CheckRoles(ctx, app, owner)
		if len(got) != 1 || got[0].Level != setup.LevelWarn {
			t.Fatalf("missing grants: %+v", got)
		}
		if err := dbconn.GrantRuntime(ctx, owner, "zd_app", log); err != nil {
			t.Fatal(err)
		}
		if got = setup.CheckRoles(ctx, app, owner); got[0].Level != setup.LevelOK {
			t.Fatalf("after grant: %+v", got)
		}
		// Runtime role that owns tables (single role setups that set a
		// migration URL later) is reported.
		got = setup.CheckRoles(ctx, owner, app)
		if len(got) == 0 || got[0].Level != setup.LevelWarn {
			t.Fatalf("owner as runtime role: %+v", got)
		}
		// A runtime role that is a member of the owner role can SET ROLE
		// to it and keeps the DDL privileges.
		su := connect(t, suURL)
		exec(t, su, "GRANT zd_owner TO zd_app")
		got = setup.CheckRoles(ctx, app, owner)
		if len(got) == 0 || got[0].Level != setup.LevelWarn || !strings.Contains(got[0].Message, "member of the owner") {
			t.Fatalf("runtime role member of the owner: %+v", got)
		}
		exec(t, su, "REVOKE zd_owner FROM zd_app")
		if got = setup.CheckRoles(ctx, app, owner); got[0].Level != setup.LevelOK {
			t.Fatalf("after revoking the membership: %+v", got)
		}
	})

	t.Run("grant errors", func(t *testing.T) {
		if err := dbconn.GrantRuntime(ctx, owner, "no_such_role", log); err == nil {
			t.Fatal("grant to a missing role succeeded")
		}
		if err := dbconn.GrantRuntime(ctx, owner, "zd_owner", log); err != nil {
			t.Fatalf("same role must be a no-op: %v", err)
		}
	})
}

// TestSingleRole keeps the previous behavior: without a migration URL the
// panel migrates with its own role.
func TestSingleRole(t *testing.T) {
	ownerURL, _, _ := startCluster(t, timescaleImage)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := testConfig(t, ownerURL, "")
	if dbconn.Separate(cfg.DB) {
		t.Fatal("separate without migration url")
	}
	a, err := server.New(ctx, cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.CreateUser(ctx, "bob", "Bob", "correct-horse-battery-staple", auth.RoleAdmin); err != nil {
		t.Fatal(err)
	}
}

// TestSeparateRolesPlainPostgres: without TimescaleDB the metrics are plain
// tables and views; the runtime role deletes expired rows itself.
func TestSeparateRolesPlainPostgres(t *testing.T) {
	ownerURL, appURL, _ := startCluster(t, postgresImage)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := testConfig(t, appURL, ownerURL)
	if err := dbconn.Migrate(ctx, cfg, log); err != nil {
		t.Fatal(err)
	}
	a, err := server.New(ctx, cfg, log)
	if err != nil {
		t.Fatalf("server.New with runtime role: %v", err)
	}
	defer a.Close()
	if a.MetricsMode != metrics.ModePlain {
		t.Fatalf("metrics mode %v", a.MetricsMode)
	}
	app := connect(t, appURL)
	if _, err := app.Exec(ctx, "CREATE TABLE evil (id int)"); !dbconn.InsufficientPrivilege(err) {
		t.Fatalf("runtime role created a table: %v", err)
	}
	if _, err := metrics.Cleanup(ctx, app, cfg.Metrics, time.Now()); err != nil {
		t.Fatalf("metrics cleanup with the runtime role: %v", err)
	}
	var n int
	if err := app.QueryRow(ctx, "SELECT count(*) FROM server_metrics_1h").Scan(&n); err != nil {
		t.Fatalf("runtime role reads the aggregate view: %v", err)
	}
	if got := setup.CheckRoles(ctx, app, connect(t, ownerURL)); len(got) != 1 || got[0].Level != setup.LevelOK {
		t.Fatalf("check: %+v", got)
	}
}
