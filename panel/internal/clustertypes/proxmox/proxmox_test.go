package proxmox

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"strings"
	"testing"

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
	return clustertypes.Cluster{ID: "c1", Name: "pve", Type: Type, Config: json.RawMessage(cfg), Members: ms}
}

func TestPlanGolden(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		setup func(f *ct.Fake)
		build func(p *Provider) (clustertools.Plan, error)
	}{
		{
			name:  "create_ssh",
			setup: func(f *ct.Fake) { f.Set(ct.ID(0), "pve_status", ct.LoadResult(t, "status_unclustered.json")) },
			build: func(p *Provider) (clustertools.Plan, error) {
				return p.BuildCreate(ctx, clustertypes.Spec{Name: "pve", Type: Type, Config: json.RawMessage(
					`{"cluster_name":"pve-prod","link0_addresses":{"00000000-0000-0000-0000-000000000001":"10.0.0.1"}}`)},
					members("pve1", "pve2", "pve3"))
			},
		},
		{
			name:  "create_password",
			setup: func(f *ct.Fake) { f.Set(ct.ID(0), "pve_status", ct.LoadResult(t, "status_unclustered.json")) },
			build: func(p *Provider) (clustertools.Plan, error) {
				return p.BuildCreate(ctx, clustertypes.Spec{Name: "pve", Type: Type, Config: json.RawMessage(`{"cluster_name":"pve-prod",` +
					`"join_mode":"password","peer_address":"10.0.0.1","peer_fingerprint":"` + strings.Repeat("ab:", 31) + `ab"}`)},
					members("pve1", "pve2"))
			},
		},
		{
			name: "join",
			setup: func(f *ct.Fake) {
				f.Set(ct.ID(1), "pve_status", ct.LoadResult(t, "status_healthy.json"))
				f.Set(ct.ID(4), "pve_status", ct.LoadResult(t, "status_unclustered.json"))
			},
			build: func(p *Provider) (clustertools.Plan, error) {
				all := members("pve1", "pve2", "pve3", "pve4")
				return p.BuildJoin(ctx, cluster(`{"cluster_name":"pve-prod"}`, all[:3]), all[3:])
			},
		},
		{
			name:  "remove",
			setup: func(f *ct.Fake) { f.Set(ct.ID(0), "pve_status", ct.LoadResult(t, "status_one_offline.json")) },
			build: func(p *Provider) (clustertools.Plan, error) {
				all := members("pve1", "pve2", "pve3")
				return p.BuildRemove(ctx, cluster(`{}`, all), all[2:])
			},
		},
		{
			name:  "remove_online_node",
			setup: func(f *ct.Fake) { f.Set(ct.ID(0), "pve_status", ct.LoadResult(t, "status_healthy.json")) },
			build: func(p *Provider) (clustertools.Plan, error) {
				all := members("pve1", "pve2", "pve3")
				return p.BuildRemove(ctx, cluster(`{}`, all), all[2:])
			},
		},
		{
			name:  "remove_two_offline",
			setup: func(f *ct.Fake) { f.Set(ct.ID(0), "pve_status", ct.LoadResult(t, "status_five_two_offline.json")) },
			build: func(p *Provider) (clustertools.Plan, error) {
				all := members("pve1", "pve2", "pve3", "pve4", "pve5")
				return p.BuildRemove(ctx, cluster(`{}`, all), all[3:])
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			tt.setup(f)
			pl, err := tt.build(newProvider(t, f))
			if err != nil {
				t.Fatal(err)
			}
			ct.Golden(t, tt.name, clustertools.Render(pl, ct.IDNames(5)), *update)
			// Interface conversion keeps steps and flags.
			cp := clustertools.ToClusterPlan(pl)
			if len(cp.Steps) != len(pl.Steps) || cp.Destructive != pl.Destructive {
				t.Fatal("conversion lost steps")
			}
		})
	}
}

func TestPlanErrors(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		fixture string
		build   func(p *Provider) error
		want    string
	}{
		{"create without name", "status_unclustered.json", func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, members("pve1"))
			return err
		}, "cluster_name is required"},
		{"create on clustered node", "status_other_cluster.json", func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"cluster_name":"x"}`)}, members("pve4"))
			return err
		}, "already a node of cluster"},
		{"invalid node name", "status_unclustered.json", func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"cluster_name":"x"}`)}, members("bad_name"))
			return err
		}, "not a valid node name"},
		{"join not quorate", "status_no_quorum.json", func(p *Provider) error {
			all := members("pve1", "pve2", "pve3", "pve4")
			_, err := p.PlanJoin(ctx, cluster(`{}`, all[:3]), all[3:])
			return err
		}, "not quorate"},
		{"remove loses quorum", "status_one_offline.json", func(p *Provider) error {
			all := members("pve1", "pve2", "pve3")
			_, err := p.PlanRemove(ctx, cluster(`{}`, all), all[1:2])
			return err
		}, "without quorum"},
		{"remove all", "status_healthy.json", func(p *Provider) error {
			all := members("pve1")
			_, err := p.PlanRemove(ctx, cluster(`{}`, all), all)
			return err
		}, "at least one node must remain"},
		{"remove non member", "status_healthy.json", func(p *Provider) error {
			_, err := p.PlanRemove(ctx, cluster(`{}`, members("pve1", "pve2")), []clustertypes.Member{ct.Member(9, "x")})
			return err
		}, "not a member"},
		{"password without fingerprint", "status_unclustered.json", func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"cluster_name":"x","join_mode":"password"}`)}, members("pve1"))
			return err
		}, "peer_fingerprint"},
		{"unknown config field", "status_unclustered.json", func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(`{"cluster_name":"x","bogus":1}`)}, members("pve1"))
			return err
		}, "unknown field"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(ct.ID(0), "pve_status", ct.LoadResult(t, tt.fixture))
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
		fixture   string
		members   []string
		offline   bool // all agents offline
		state     clustertypes.State
		unhealthy []int
		reason    string
	}{
		{"healthy", "status_healthy.json", []string{"pve1", "pve2", "pve3"}, false, clustertypes.StateHealthy, nil, ""},
		{"one offline", "status_one_offline.json", []string{"pve1", "pve2", "pve3"}, false, clustertypes.StateDegraded, []int{2}, "1 of 3 nodes offline"},
		{"no quorum", "status_no_quorum.json", []string{"pve1", "pve2", "pve3"}, false, clustertypes.StateCritical, []int{1, 2}, "not quorate"},
		{"member not a node", "status_healthy.json", []string{"pve1", "pve9"}, false, clustertypes.StateDegraded, []int{1}, "not nodes of the cluster"},
		{"name mismatch", "status_other_cluster.json", []string{"pve4"}, false, clustertypes.StateDegraded, nil, "differs from the configured"},
		{"unclustered", "status_unclustered.json", []string{"pve1"}, false, clustertypes.StateCritical, []int{0}, "not part of"},
		{"no answer", "status_healthy.json", []string{"pve1", "pve2"}, true, clustertypes.StateUnknown, []int{0, 1}, "no member answered"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(ct.ID(0), "pve_status", ct.LoadResult(t, tt.fixture))
			ms := members(tt.members...)
			if tt.offline {
				for i := range ms {
					f.Offline[ct.ID(i+1)] = true
				}
			}
			p := newProvider(t, f)
			r, err := p.Report(context.Background(), cluster(`{"cluster_name":"pve-prod"}`, ms))
			if err != nil {
				t.Fatal(err)
			}
			if r.Status.State != tt.state {
				t.Fatalf("state = %s, want %s (%v)", r.Status.State, tt.state, r.Status.Reasons)
			}
			var bad []int
			for i, m := range r.Status.Members {
				if !m.Healthy {
					bad = append(bad, i)
				}
			}
			if !equalInts(bad, tt.unhealthy) {
				t.Fatalf("unhealthy = %v, want %v", bad, tt.unhealthy)
			}
			if tt.reason != "" && !strings.Contains(strings.Join(r.Status.Reasons, "|"), tt.reason) {
				t.Fatalf("reasons %v lack %q", r.Status.Reasons, tt.reason)
			}
			if !tt.offline && tt.fixture == "status_healthy.json" && len(tt.members) == 3 {
				d := r.Detail.(*Detail)
				if d.ToleratedFailures != 1 || len(d.Nodes) != 3 || d.Nodes[1].ServerID != ct.ID(2).String() {
					t.Fatalf("detail = %+v", d)
				}
			}
		})
	}
}

func TestEmptyAndConfig(t *testing.T) {
	p := newProvider(t, ct.NewFake())
	st, err := p.Status(context.Background(), cluster(`{}`, nil))
	if err != nil || st.State != clustertypes.StateEmpty {
		t.Fatalf("empty: %v %v", st, err)
	}
	out, err := p.ValidateConfig(json.RawMessage(`{"cluster_name":"a","peer_fingerprint":"` + strings.Repeat("ab:", 31) + `ab"}`))
	if err != nil || !strings.Contains(string(out), `"join_mode":"ssh"`) || !strings.Contains(string(out), "AB:AB") {
		t.Fatalf("validate: %s %v", out, err)
	}
	var schema map[string]any
	if err := json.Unmarshal(p.ConfigSchema(), &schema); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PlanUpgrade(context.Background(), clustertypes.Cluster{}, "", clustertypes.RolloutStrategy{}); !errors.Is(err, clustertypes.ErrUnsupported) {
		t.Fatal("upgrade must be unsupported")
	}
	if !p.Capabilities().Remove || p.Capabilities().Upgrade {
		t.Fatal("capabilities")
	}
}

func TestQuorumAfterRemoval(t *testing.T) {
	st := ct.LoadResult(t, "status_five_two_offline.json").GetPveClusterStatus()
	tests := []struct {
		removed                  []string
		expected, needed, online uint32
	}{
		{nil, 5, 3, 3},
		{[]string{"pve4", "pve5"}, 3, 2, 3},
		{[]string{"pve1"}, 4, 3, 2},
	}
	for _, tt := range tests {
		rm := map[string]bool{}
		for _, r := range tt.removed {
			rm[r] = true
		}
		e, n, o := QuorumAfterRemoval(st, rm)
		if e != tt.expected || n != tt.needed || o != tt.online {
			t.Errorf("%v: got %d/%d/%d", tt.removed, e, n, o)
		}
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
