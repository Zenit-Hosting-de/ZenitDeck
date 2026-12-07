package hakeepalived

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

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var update = flag.Bool("update", false, "rewrite golden files")

const multicastCfg = `{"instances":[{"name":"VI_1","interface":"eth0","virtual_router_id":51,"virtual_ipaddresses":["10.0.0.10/24"]}],
 "interfaces":{"00000000-0000-0000-0000-000000000002":"ens18"}}`

const unicastCfg = `{"instances":[{"name":"VI_1","interface":"eth0","virtual_router_id":51,"virtual_ipaddresses":["10.0.0.10/24","10.0.0.11"],"unicast":true,"nopreempt":true}],
 "priorities":{"00000000-0000-0000-0000-000000000003":200},
 "unicast_addresses":{"00000000-0000-0000-0000-000000000001":"10.0.0.1","00000000-0000-0000-0000-000000000002":"10.0.0.2",
  "00000000-0000-0000-0000-000000000003":"10.0.0.3","00000000-0000-0000-0000-000000000004":"10.0.0.4"}}`

func newProvider(t *testing.T, f *ct.Fake) *Provider {
	t.Helper()
	p, err := New(clustertools.DefaultConfig(), f)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func members(n int) []clustertypes.Member {
	var out []clustertypes.Member
	for i := 1; i <= n; i++ {
		out = append(out, ct.Member(i, "lb"+string(rune('0'+i))))
	}
	return out
}

func cluster(cfg string, ms []clustertypes.Member) clustertypes.Cluster {
	return clustertypes.Cluster{ID: "c1", Name: "vip", Type: Type, Config: json.RawMessage(cfg), Members: ms}
}

func TestPlanGolden(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		build func(p *Provider) (clustertools.Plan, error)
	}{
		{"create_multicast", func(p *Provider) (clustertools.Plan, error) {
			return p.BuildCreate(ctx, clustertypes.Spec{Type: Type, Config: json.RawMessage(multicastCfg)}, members(2))
		}},
		{"join_unicast", func(p *Provider) (clustertools.Plan, error) {
			all := members(4)
			return p.BuildJoin(ctx, cluster(unicastCfg, all[:3]), all[3:])
		}},
		{"join_multicast", func(p *Provider) (clustertools.Plan, error) {
			all := members(3)
			return p.BuildJoin(ctx, cluster(multicastCfg, all[:2]), all[2:])
		}},
		{"remove_unicast", func(p *Provider) (clustertools.Plan, error) {
			all := members(3)
			return p.BuildRemove(ctx, cluster(unicastCfg, all), all[2:])
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "keepalived_status", ct.LoadResult(t, "backup.json"))
			pl, err := tt.build(newProvider(t, f))
			if err != nil {
				t.Fatal(err)
			}
			ct.Golden(t, tt.name, clustertools.Render(pl, ct.IDNames(4)), *update)
		})
	}
}

func TestRender(t *testing.T) {
	cfg, err := ParseConfig(json.RawMessage(unicastCfg), 16)
	if err != nil {
		t.Fatal(err)
	}
	p := newProvider(t, ct.NewFake())
	ns, _ := p.nodes(members(3))
	cfgs, err := Render(cfg, ns)
	if err != nil {
		t.Fatal(err)
	}
	c3 := cfgs[ct.ID(3).String()].GetInstances()[0]
	if c3.GetPriority() != 200 || c3.GetState() != "BACKUP" || c3.GetUnicastSrcIp() != "10.0.0.3" ||
		!slices.Equal(c3.GetUnicastPeers(), []string{"10.0.0.1", "10.0.0.2"}) || !c3.GetNopreempt() {
		t.Fatalf("instance %+v", c3)
	}
	if cfgs[ct.ID(1).String()].GetRouterId() != "lb1" {
		t.Fatal("router id")
	}
	// Multicast: the highest priority member is MASTER, interface override applies.
	mc, _ := ParseConfig(json.RawMessage(multicastCfg), 16)
	cfgs, _ = Render(mc, ns)
	if cfgs[ct.ID(1).String()].GetInstances()[0].GetState() != "MASTER" || cfgs[ct.ID(2).String()].GetInstances()[0].GetInterface() != "ens18" {
		t.Fatal("multicast render")
	}
	for _, kc := range cfgs {
		if err := clustertools.ValidateKeepalived(kc, 16); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfigErrors(t *testing.T) {
	tests := []struct{ cfg, want string }{
		{`{}`, "1 to 16 VRRP instances"},
		{`{"instances":[{"name":"VI_1","interface":"eth0","virtual_router_id":0,"virtual_ipaddresses":["10.0.0.1"]}]}`, "virtual_router_id"},
		{`{"instances":[{"name":"VI_1","interface":"eth0","virtual_router_id":5,"virtual_ipaddresses":["10.0.0.300"]}]}`, "invalid virtual IP"},
		{`{"instances":[{"name":"VI_1","interface":"eth0;rm","virtual_router_id":5,"virtual_ipaddresses":["10.0.0.1"]}]}`, "invalid interface"},
		{`{"instances":[{"name":"VI_1","interface":"eth0","virtual_router_id":5,"virtual_ipaddresses":["10.0.0.1","fd00::1"]}]}`, "one address family"},
		{`{"instances":[{"name":"A","interface":"eth0","virtual_router_id":5,"virtual_ipaddresses":["10.0.0.1"]},{"name":"B","interface":"eth0","virtual_router_id":5,"virtual_ipaddresses":["10.0.0.2"]}]}`, "unique per interface"},
		{`{"instances":[{"name":"VI_1","interface":"eth0","virtual_router_id":5,"virtual_ipaddresses":["10.0.0.1"]}],"priorities":{"x":255}}`, "1..254"},
		{`{"instances":[],"script":"x"}`, "unknown field"},
	}
	for _, tt := range tests {
		_, err := ParseConfig(json.RawMessage(tt.cfg), 16)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.cfg, err, tt.want)
		}
	}
}

func TestPreflight(t *testing.T) {
	tests := []struct {
		name, fixture string
		fail          bool
		cfg           string
		blocking      string
	}{
		{"ok", "backup.json", false, multicastCfg, ""},
		{"not installed", "not_installed.json", false, multicastCfg, "keepalived"},
		{"unreachable", "", true, multicastCfg, "keepalived"},
		{"unicast missing address", "backup.json", false, `{"instances":[{"name":"V","interface":"eth0","virtual_router_id":5,"virtual_ipaddresses":["10.0.0.1"],"unicast":true}]}`, "render"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			if tt.fail {
				f.Fail(uuid.Nil, "keepalived_status", errors.New("capability clustertools disabled"))
			} else {
				f.Set(uuid.Nil, "keepalived_status", ct.LoadResult(t, tt.fixture))
			}
			rep, err := newProvider(t, f).Preflight(context.Background(), clustertypes.Spec{Type: Type, Config: json.RawMessage(tt.cfg)}, members(2))
			if err != nil {
				t.Fatal(err)
			}
			perr := clustertools.PreflightError(rep)
			if tt.blocking == "" && perr != nil || tt.blocking != "" && (perr == nil || !strings.Contains(perr.Error(), tt.blocking)) {
				t.Fatalf("preflight error %v, want %q", perr, tt.blocking)
			}
		})
	}
	// A foreign configuration is a warning in the plan.
	f := ct.NewFake()
	f.Set(uuid.Nil, "keepalived_status", ct.LoadResult(t, "foreign_config.json"))
	pl, err := newProvider(t, f).BuildCreate(context.Background(), clustertypes.Spec{Type: Type, Config: json.RawMessage(multicastCfg)}, members(2))
	if err != nil || !strings.Contains(strings.Join(pl.Warnings, "|"), "not written by ZenitDeck") {
		t.Fatalf("warnings %v %v", pl.Warnings, err)
	}
}

func TestStatusMapping(t *testing.T) {
	tests := []struct {
		name      string
		fixtures  []string // per member, "" = unreachable
		state     clustertypes.State
		unhealthy []int
		reason    string
		holders   int
	}{
		{"healthy", []string{"master.json", "backup.json"}, clustertypes.StateHealthy, nil, "", 1},
		{"no holder", []string{"backup.json", "backup.json"}, clustertypes.StateCritical, nil, "not held by any member", 0},
		{"split brain", []string{"master.json", "master.json"}, clustertypes.StateCritical, nil, "split brain", 2},
		{"standby faulty", []string{"master.json", "fault.json"}, clustertypes.StateDegraded, []int{1}, "no healthy standby", 1},
		{"standby unreachable", []string{"master.json", ""}, clustertypes.StateDegraded, []int{1}, "1 of 2 members unhealthy", 1},
		{"none answered", []string{"", ""}, clustertypes.StateUnknown, []int{0, 1}, "no member answered", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			for i, fx := range tt.fixtures {
				if fx == "" {
					f.Fail(ct.ID(i+1), "keepalived_status", errors.New("timeout"))
				} else {
					f.Set(ct.ID(i+1), "keepalived_status", ct.LoadResult(t, fx))
				}
			}
			r, err := newProvider(t, f).Report(context.Background(), cluster(multicastCfg, members(len(tt.fixtures))))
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
				t.Fatalf("unhealthy %v, want %v", bad, tt.unhealthy)
			}
			if tt.reason != "" && !strings.Contains(strings.Join(r.Status.Reasons, "|"), tt.reason) {
				t.Fatalf("reasons %v lack %q", r.Status.Reasons, tt.reason)
			}
			d := r.Detail.(*Detail)
			if len(d.VIPs) != 1 || len(d.VIPs[0].Holders) != tt.holders || d.Members[0].Priority != 150 {
				t.Fatalf("detail %+v", d)
			}
		})
	}
}

func TestRemoveSteps(t *testing.T) {
	f := ct.NewFake()
	all := members(2)
	pl, err := newProvider(t, f).BuildRemove(context.Background(), cluster(multicastCfg, all), all[1:])
	if err != nil {
		t.Fatal(err)
	}
	if !pl.Destructive {
		t.Fatal("remove must be destructive")
	}
	ops := []agentv1.UnitOperation{}
	for _, s := range pl.Steps {
		if c := s.Action.GetService().GetControl(); c != nil {
			ops = append(ops, c.GetOp())
		}
	}
	if !slices.Equal(ops, []agentv1.UnitOperation{agentv1.UnitOperation_UNIT_OPERATION_STOP, agentv1.UnitOperation_UNIT_OPERATION_DISABLE}) {
		t.Fatalf("ops %v", ops)
	}
	if _, err := newProvider(t, f).BuildRemove(context.Background(), cluster(multicastCfg, all), all); err == nil {
		t.Fatal("removing all members must fail")
	}
}
