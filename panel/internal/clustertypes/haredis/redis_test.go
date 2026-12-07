package haredis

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

// members: r1..r3 sentinels, r4 redis only.
func members() []clustertypes.Member {
	return []clustertypes.Member{ct.Member(1, "r1", "sentinel"), ct.Member(2, "r2", "sentinel"), ct.Member(3, "r3", "sentinel"), ct.Member(4, "r4", "redis")}
}

func cluster(cfg string, ms []clustertypes.Member) clustertypes.Cluster {
	return clustertypes.Cluster{ID: "c1", Name: "cache", Type: Type, Config: json.RawMessage(cfg), Members: ms}
}

func TestPlanGolden(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		build func(p *Provider) (clustertools.Plan, error)
	}{
		{"create", func(p *Provider) (clustertools.Plan, error) {
			return p.BuildCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"masters":["cache"]}`)}, members())
		}},
		{"create_two_sentinels", func(p *Provider) (clustertools.Plan, error) {
			return p.BuildCreate(ctx, clustertypes.Spec{Type: Type}, members()[:2])
		}},
		{"join", func(p *Provider) (clustertools.Plan, error) {
			all := members()
			return p.BuildJoin(ctx, cluster(`{}`, all[:3]), all[3:])
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "redis_sentinel_status", ct.LoadResult(t, "healthy.json"))
			pl, err := tt.build(newProvider(t, f))
			if err != nil {
				t.Fatal(err)
			}
			ct.Golden(t, tt.name, clustertools.Render(pl, ct.IDNames(4)), *update)
		})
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
		{"master missing", func(f *ct.Fake) { f.Set(uuid.Nil, "redis_sentinel_status", ct.LoadResult(t, "healthy.json")) }, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"masters":["sessions"]}`)}, members())
			return err
		}, "does not monitor master"},
		{"no sentinel", func(*ct.Fake) {}, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, members()[3:])
			return err
		}, "role sentinel"},
		{"unreachable", func(f *ct.Fake) { f.Fail(uuid.Nil, "redis_sentinel_status", errors.New("NOAUTH")) }, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, members()[:1])
			return err
		}, "Sentinel not reachable"},
		{"invalid master name", func(*ct.Fake) {}, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"masters":["a b"]}`)}, members())
			return err
		}, "invalid or duplicate"},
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
		name      string
		fixtures  []string // per sentinel r1..r3, "" = unreachable
		cfg       string
		state     clustertypes.State
		unhealthy []int
		reason    string
	}{
		{"healthy", []string{"healthy.json", "healthy.json", "healthy.json"}, `{"masters":["cache"]}`, clustertypes.StateHealthy, nil, ""},
		{"one sentinel down", []string{"healthy.json", "", "healthy.json"}, `{}`, clustertypes.StateDegraded, []int{1}, "1 of 3 sentinels unreachable"},
		{"odown", []string{"odown.json", "odown.json", "odown.json"}, `{}`, clustertypes.StateCritical, nil, "objectively down"},
		{"disagree", []string{"healthy.json", "failover_moved.json", "healthy.json"}, `{}`, clustertypes.StateDegraded, nil, "disagree"},
		{"missing master", []string{"healthy.json", "empty.json", "healthy.json"}, `{"masters":["cache"]}`, clustertypes.StateHealthy, []int{1}, ""},
		{"not monitored", []string{"empty.json", "empty.json", "empty.json"}, `{"masters":["cache"]}`, clustertypes.StateCritical, []int{0, 1, 2}, "not monitored"},
		{"none answered", []string{"", "", ""}, `{}`, clustertypes.StateUnknown, []int{0, 1, 2}, "no sentinel answered"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			for i, fx := range tt.fixtures {
				if fx == "" {
					f.Fail(ct.ID(i+1), "redis_sentinel_status", errors.New("connection refused"))
				} else {
					f.Set(ct.ID(i+1), "redis_sentinel_status", ct.LoadResult(t, fx))
				}
			}
			r, err := newProvider(t, f).Report(context.Background(), cluster(tt.cfg, members()))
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
			if len(d.Sentinels) != 3 {
				t.Fatalf("sentinels %+v", d.Sentinels)
			}
			if tt.name == "healthy" && (len(d.Masters) != 2 || d.Masters[0].SeenBySentinels != 3 || !d.Masters[0].OK) {
				t.Fatalf("masters %+v", d.Masters)
			}
		})
	}
}

func TestFailover(t *testing.T) {
	tests := []struct {
		name, fixture, master string
		wantErr               error
	}{
		{"ok", "healthy.json", "cache", nil},
		{"unknown", "healthy.json", "sessions", clustertools.ErrNotFound},
		{"invalid", "healthy.json", "a;b", clustertools.ErrInvalid},
		{"no replica", "odown.json", "queue", clustertools.ErrPrecondition},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "redis_sentinel_status", ct.LoadResult(t, tt.fixture))
			f.Offline[ct.ID(1)] = true
			res, err := newProvider(t, f).Failover(context.Background(), cluster(`{}`, members()), tt.master, clustertools.RunMeta{AuditID: "x"})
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
			if last.Op != "redis_sentinel_failover" || last.Server != ct.ID(2) || res.ServerID != ct.ID(2).String() ||
				last.Action.GetClustertools().GetRedisSentinelFailover().GetMasterName() != "cache" {
				t.Fatalf("call %+v", last)
			}
		})
	}
}
