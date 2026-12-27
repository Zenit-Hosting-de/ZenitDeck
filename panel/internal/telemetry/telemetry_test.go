package telemetry

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestSetBuildInfo(t *testing.T) {
	tests := []struct{ version, commit string }{
		{"1.2.3", "abc123"},
		{"dev", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			m := New()
			m.SetBuildInfo(tt.version, tt.commit)
			want := `
# HELP zenitdeck_build_info Version and commit of the running panel (always 1).
# TYPE zenitdeck_build_info gauge
zenitdeck_build_info{commit="` + tt.commit + `",version="` + tt.version + `"} 1
`
			if err := testutil.GatherAndCompare(m.Registry(), strings.NewReader(want), "zenitdeck_build_info"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRegisterDBPool(t *testing.T) {
	tests := []struct {
		name      string
		stat      func() *pgxpool.Stat
		wantCount int
	}{
		{"no statistics", func() *pgxpool.Stat { return nil }, 0},
		{"pool statistics", poolStat(t), 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New()
			m.RegisterDBPool(tt.stat)
			n, err := testutil.GatherAndCount(m.Registry(),
				"zenitdeck_db_pool_acquired_connections", "zenitdeck_db_pool_idle_connections",
				"zenitdeck_db_pool_total_connections", "zenitdeck_db_pool_max_connections",
				"zenitdeck_db_pool_constructing_connections", "zenitdeck_db_pool_acquires_total",
				"zenitdeck_db_pool_acquire_waits_total", "zenitdeck_db_pool_canceled_acquires_total",
				"zenitdeck_db_pool_acquire_duration_seconds_total", "zenitdeck_db_pool_acquire_wait_duration_seconds_total")
			if err != nil {
				t.Fatal(err)
			}
			if n != tt.wantCount {
				t.Fatalf("%d pool series, want %d", n, tt.wantCount)
			}
		})
	}
}

// poolStat returns the statistics of a pool that never connects (lazy pool
// without connections), enough to check the exported series.
func poolStat(t *testing.T) func() *pgxpool.Stat {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://u@127.0.0.1:1/db?pool_max_conns=7")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MinConns = 0
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p.Stat
}

// TestPrecreatedSeries checks that the label values of the new counters are
// exported at 0 before the first event, and the certificate gauge once set.
func TestPrecreatedSeries(t *testing.T) {
	m := New()
	m.SetCertificateExpiry(CertAgentGateway, time.Unix(1900000000, 0))
	tests := []struct {
		metric string
		labels []string
	}{
		{"zenitdeck_agent_db_errors_total", []string{DBOpOnline, DBOpOffline, DBOpTouch, DBOpInventory, DBOpRetire, DBOpEvent}},
		{"zenitdeck_agent_messages_dropped_total", []string{DropInventory, DropCertificateRequest, DropEvent}},
	}
	for _, tt := range tests {
		t.Run(tt.metric, func(t *testing.T) {
			if n := testutil.CollectAndCount(m.Registry(), tt.metric); n != len(tt.labels) {
				t.Fatalf("%d series, want %d", n, len(tt.labels))
			}
		})
	}
	for _, name := range []string{"zenitdeck_audit_write_failures_total", "zenitdeck_tls_reload_errors_total", "zenitdeck_agent_tcp_connections"} {
		if n := testutil.CollectAndCount(m.Registry(), name); n != 1 {
			t.Fatalf("%s: %d series", name, n)
		}
	}
	want := `
# HELP zenitdeck_certificate_not_after_timestamp_seconds Expiry (Unix time) of the certificates the panel serves or signs with.
# TYPE zenitdeck_certificate_not_after_timestamp_seconds gauge
zenitdeck_certificate_not_after_timestamp_seconds{cert="agent_gateway"} 1.9e+09
`
	if err := testutil.GatherAndCompare(m.Registry(), strings.NewReader(want), "zenitdeck_certificate_not_after_timestamp_seconds"); err != nil {
		t.Fatal(err)
	}
}

func TestDomainMetricsRegistered(t *testing.T) {
	m := New()
	tests := []struct {
		metric string
		series int
	}{
		{"zenitdeck_rollouts_finished_total", len(RolloutFinalStatuses)},
		{"zenitdeck_drift_checks_total", 3},
		{"zenitdeck_update_refreshes_total", 2},
		{"zenitdeck_update_installs_total", len(InstallResults)},
		{"zenitdeck_service_control_total", 2 * len(ServiceOps)},
	}
	for _, tt := range tests {
		t.Run(tt.metric, func(t *testing.T) {
			if n := testutil.CollectAndCount(m.Registry(), tt.metric); n != tt.series {
				t.Fatalf("%d series, want %d", n, tt.series)
			}
		})
	}
}

func TestCountCollectors(t *testing.T) {
	tests := []struct {
		name    string
		active  map[string]int64
		pending int64
		err     error
		want    string
	}{
		{name: "counts", active: map[string]int64{RolloutRunning: 2, RolloutPausedOnFailure: 1, "bogus": 9}, pending: 3, want: `
# HELP zenitdeck_rollouts_active Rollouts that are not final (all panel instances) by status, read once per scrape.
# TYPE zenitdeck_rollouts_active gauge
zenitdeck_rollouts_active{status="paused"} 0
zenitdeck_rollouts_active{status="paused_on_failure"} 1
zenitdeck_rollouts_active{status="pending"} 0
zenitdeck_rollouts_active{status="running"} 2
# HELP zenitdeck_servers_security_updates_pending Servers with at least one pending security update (last refresh), read once per scrape.
# TYPE zenitdeck_servers_security_updates_pending gauge
zenitdeck_servers_security_updates_pending 3
`},
		{name: "query error exports nothing", err: errors.New("db down"), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New()
			m.RegisterRolloutsActive(time.Second, func(context.Context) (map[string]int64, error) { return tt.active, tt.err })
			m.RegisterSecurityUpdatesPending(time.Second, func(context.Context) (int64, error) { return tt.pending, tt.err })
			if err := testutil.GatherAndCompare(m.Registry(), strings.NewReader(tt.want),
				"zenitdeck_rollouts_active", "zenitdeck_servers_security_updates_pending"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRegisteredCountCollectors(t *testing.T) {
	tests := []struct {
		name     string
		servers  int64
		clusters int64
		srvErr   error
		clsErr   error
		want     string
	}{
		{
			name:     "counts",
			servers:  12,
			clusters: 3,
			want: `
# HELP zenitdeck_k8s_clusters_registered Registered Kubernetes clusters (all panel instances), read once per scrape.
# TYPE zenitdeck_k8s_clusters_registered gauge
zenitdeck_k8s_clusters_registered 3
# HELP zenitdeck_servers_registered Registered servers (all panel instances), read once per scrape.
# TYPE zenitdeck_servers_registered gauge
zenitdeck_servers_registered 12
`,
		},
		{
			name:     "zero counts",
			servers:  0,
			clusters: 0,
			want: `
# HELP zenitdeck_k8s_clusters_registered Registered Kubernetes clusters (all panel instances), read once per scrape.
# TYPE zenitdeck_k8s_clusters_registered gauge
zenitdeck_k8s_clusters_registered 0
# HELP zenitdeck_servers_registered Registered servers (all panel instances), read once per scrape.
# TYPE zenitdeck_servers_registered gauge
zenitdeck_servers_registered 0
`,
		},
		{
			name:     "servers error omits only servers metric",
			clusters: 2,
			srvErr:   errors.New("servers query failed"),
			want: `
# HELP zenitdeck_k8s_clusters_registered Registered Kubernetes clusters (all panel instances), read once per scrape.
# TYPE zenitdeck_k8s_clusters_registered gauge
zenitdeck_k8s_clusters_registered 2
`,
		},
		{
			name:    "clusters error omits only clusters metric",
			servers: 7,
			clsErr:  errors.New("clusters query failed"),
			want: `
# HELP zenitdeck_servers_registered Registered servers (all panel instances), read once per scrape.
# TYPE zenitdeck_servers_registered gauge
zenitdeck_servers_registered 7
`,
		},
		{
			name:   "both errors export nothing",
			srvErr: errors.New("db down"),
			clsErr: errors.New("db down"),
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New()
			var srvDeadlineOK, clsDeadlineOK bool
			const timeout = 250 * time.Millisecond
			m.RegisterServersRegistered(timeout, func(ctx context.Context) (int64, error) {
				d, ok := ctx.Deadline()
				srvDeadlineOK = ok && time.Until(d) <= timeout
				return tt.servers, tt.srvErr
			})
			m.RegisterK8sClustersRegistered(timeout, func(ctx context.Context) (int64, error) {
				d, ok := ctx.Deadline()
				clsDeadlineOK = ok && time.Until(d) <= timeout
				return tt.clusters, tt.clsErr
			})
			if err := testutil.GatherAndCompare(m.Registry(), strings.NewReader(tt.want),
				"zenitdeck_servers_registered", "zenitdeck_k8s_clusters_registered"); err != nil {
				t.Fatal(err)
			}
			if !srvDeadlineOK || !clsDeadlineOK {
				t.Fatalf("expected bounded deadline on scrape queries: servers=%v clusters=%v", srvDeadlineOK, clsDeadlineOK)
			}
		})
	}
}

func TestRegisterRegisteredCounts(t *testing.T) {
	t.Run("nil pool registers nothing", func(t *testing.T) {
		m := New()
		m.RegisterRegisteredCounts(time.Second, nil)
		n, err := testutil.GatherAndCount(m.Registry(), "zenitdeck_servers_registered", "zenitdeck_k8s_clusters_registered")
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%d series, want 0", n)
		}
	})

	t.Run("unreachable pool omits metrics", func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://u@127.0.0.1:1/db?pool_max_conns=2")
		if err != nil {
			t.Fatal(err)
		}
		cfg.MinConns = 0
		p, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)

		m := New()
		m.RegisterRegisteredCounts(200*time.Millisecond, p)
		n, err := testutil.GatherAndCount(m.Registry(), "zenitdeck_servers_registered", "zenitdeck_k8s_clusters_registered")
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%d series, want 0", n)
		}
	})
}
