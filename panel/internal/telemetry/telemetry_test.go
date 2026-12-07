package telemetry

import (
	"context"
	"strings"
	"testing"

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
