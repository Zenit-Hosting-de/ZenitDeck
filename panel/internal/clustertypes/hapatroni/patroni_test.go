package hapatroni

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	ct "github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools/clustertoolstest"
)

var update = flag.Bool("update", false, "rewrite golden files")

func newProvider(t *testing.T, f *ct.Fake) *Provider {
	t.Helper()
	p, err := New(clustertools.DefaultConfig(), f)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func members(names ...string) []clustertypes.Member {
	var out []clustertypes.Member
	for i, n := range names {
		out = append(out, ct.Member(i+1, n))
	}
	return out
}

func cluster(cfg string, ms []clustertypes.Member) clustertypes.Cluster {
	return clustertypes.Cluster{ID: "c1", Name: "pg-main", Type: Type, Config: json.RawMessage(cfg), Members: ms}
}

func TestPlanGolden(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		build func(p *Provider) (clustertools.Plan, error)
	}{
		{"create", func(p *Provider) (clustertools.Plan, error) {
			return p.BuildCreate(ctx, clustertypes.Spec{Type: Type}, members("db1", "db2", "srv-x"))
		}},
		{"join", func(p *Provider) (clustertools.Plan, error) {
			all := members("db1", "db2", "db3")
			return p.BuildJoin(ctx, cluster(`{"scope":"pg-main"}`, all[:2]), all[2:])
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "patroni_status", ct.LoadResult(t, "healthy.json"))
			pl, err := tt.build(newProvider(t, f))
			if err != nil {
				t.Fatal(err)
			}
			ct.Golden(t, tt.name, clustertools.Render(pl, ct.IDNames(3)), *update)
		})
	}
	// Remove is membership only.
	all := members("db1", "db2", "db3")
	pl, err := newProvider(t, ct.NewFake()).PlanRemove(ctx, cluster(`{}`, all), all[2:])
	if err != nil || pl.Destructive || len(pl.Steps) != 2 || pl.Steps[0].Internal.Op != "remove_member" {
		t.Fatalf("remove %+v %v", pl, err)
	}
}

func TestPlanErrors(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		setup func(f *ct.Fake)
		build func(p *Provider) error
		want  string
	}{
		{"scope mismatch", func(f *ct.Fake) {
			f.Set(ct.ID(1), "patroni_status", ct.LoadResult(t, "healthy.json"))
			f.Set(ct.ID(2), "patroni_status", ct.LoadResult(t, "other_scope.json"))
		}, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, members("db1", "db2"))
			return err
		}, "belongs to scope"},
		{"api unreachable", func(f *ct.Fake) { f.Fail(uuid.Nil, "patroni_status", errors.New("connection refused")) }, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, members("db1"))
			return err
		}, "REST API not reachable"},
		{"bad rest url", func(*ct.Fake) {}, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"rest_url":"http://u:p@h"}`)}, members("db1"))
			return err
		}, "rest_url"},
		{"offline member", func(f *ct.Fake) { f.Set(uuid.Nil, "patroni_status", ct.LoadResult(t, "healthy.json")) }, func(p *Provider) error {
			ms := members("db1")
			ms[0].Facts.Online = false
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, ms)
			return err
		}, "offline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			tt.setup(f)
			err := tt.build(newProvider(t, f))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestStatusMapping(t *testing.T) {
	tests := []struct {
		name, fixture string
		cfg           string
		state         clustertypes.State
		unhealthy     []int
		reason        string
	}{
		{"healthy", "healthy.json", `{}`, clustertypes.StateHealthy, nil, ""},
		{"lagging", "lagging.json", `{}`, clustertypes.StateDegraded, []int{2}, "lag more than"},
		{"no leader", "no_leader.json", `{}`, clustertypes.StateCritical, []int{0, 2}, "no leader"},
		{"paused", "paused.json", `{}`, clustertypes.StateDegraded, nil, "maintenance mode"},
		{"scope", "healthy.json", `{"scope":"pg-x"}`, clustertypes.StateCritical, nil, "differs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "patroni_status", ct.LoadResult(t, tt.fixture))
			r, err := newProvider(t, f).Report(context.Background(), cluster(tt.cfg, members("db1", "db2", "db3")))
			if err != nil {
				t.Fatal(err)
			}
			if r.Status.State != tt.state {
				t.Fatalf("state %s, want %s (%v)", r.Status.State, tt.state, r.Status.Reasons)
			}
			var bad []int
			for i, m := range r.Status.Members {
				if !m.Healthy {
					bad = append(bad, i)
				}
			}
			if !slices.Equal(bad, tt.unhealthy) {
				t.Fatalf("unhealthy %v, want %v (%+v)", bad, tt.unhealthy, r.Status.Members)
			}
			if tt.reason != "" && !strings.Contains(strings.Join(r.Status.Reasons, "|"), tt.reason) {
				t.Fatalf("reasons %v lack %q", r.Status.Reasons, tt.reason)
			}
			d := r.Detail.(*Detail)
			if d.Members[0].ServerID == "" {
				t.Fatalf("members not linked: %+v", d.Members)
			}
		})
	}
}

func TestSwitchover(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		fixture   string
		candidate string
		failover  bool
		wantErr   error
		wantOp    string
	}{
		{"switchover any", "healthy.json", "", false, nil, "patroni_switchover"},
		{"switchover to db3", "healthy.json", "db3", false, nil, "patroni_switchover"},
		{"candidate is leader", "healthy.json", "db1", false, clustertools.ErrPrecondition, ""},
		{"unknown candidate", "healthy.json", "db9", false, clustertools.ErrNotFound, ""},
		{"invalid candidate", "healthy.json", "db 1;", false, clustertools.ErrInvalid, ""},
		{"no leader switchover", "no_leader.json", "db2", false, clustertools.ErrPrecondition, ""},
		{"stopped candidate", "no_leader.json", "db3", true, clustertools.ErrPrecondition, ""},
		{"failover", "no_leader.json", "db2", true, nil, "patroni_failover"},
		{"failover without candidate", "no_leader.json", "", true, clustertools.ErrInvalid, ""},
		{"paused", "paused.json", "db2", false, clustertools.ErrPrecondition, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "patroni_status", ct.LoadResult(t, tt.fixture))
			res, err := newProvider(t, f).Switchover(ctx, cluster(`{"rest_url":"http://127.0.0.1:8008"}`, members("db1", "db2", "db3")),
				tt.candidate, tt.failover, clustertools.RunMeta{AuditID: "a"})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			calls := f.Calls()
			last := calls[len(calls)-1]
			if last.Op != tt.wantOp {
				t.Fatalf("op %s", last.Op)
			}
			if so := last.Action.GetClustertools().GetPatroniSwitchover(); so != nil &&
				(so.GetLeader() != "db1" || so.GetCandidate() != tt.candidate || so.GetRestUrl() != "http://127.0.0.1:8008") {
				t.Fatalf("switchover %+v", so)
			}
			if res.ServerID != ct.ID(1).String() {
				t.Fatal("server")
			}
		})
	}
}
