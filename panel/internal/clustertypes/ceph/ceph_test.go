package ceph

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

const fsid = "0f2b5f4e-1c7a-4c63-9f3e-2b7d0e1a9c11"

func newProvider(t *testing.T, f *ct.Fake) *Provider {
	t.Helper()
	p, err := New(clustertools.DefaultConfig(), f)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// threeNodes: ceph1..3, all mon+osd; ceph4 osd only.
func nodes() []clustertypes.Member {
	return []clustertypes.Member{
		ct.Member(1, "ceph1", "mon", "osd"), ct.Member(2, "ceph2", "mon", "osd"), ct.Member(3, "ceph3", "mon", "osd"), ct.Member(4, "ceph4", "osd"),
	}
}

func cluster(cfg string, ms []clustertypes.Member) clustertypes.Cluster {
	return clustertypes.Cluster{ID: "c1", Name: "ceph", Type: Type, Config: json.RawMessage(cfg), Members: ms}
}

func TestPlanGolden(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		setup func(f *ct.Fake)
		build func(p *Provider) (clustertools.Plan, error)
	}{
		{"create", func(f *ct.Fake) {
			f.Set(uuid.Nil, "ceph_status", ct.LoadResult(t, "status_ok.json"))
			f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree.json"))
		}, func(p *Provider) (clustertools.Plan, error) {
			return p.BuildCreate(ctx, clustertypes.Spec{Type: Type}, nodes()[:3])
		}},
		{"join_unknown_host", func(f *ct.Fake) {
			f.Set(uuid.Nil, "ceph_status", ct.LoadResult(t, "status_ok.json"))
			f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree.json"))
		}, func(p *Provider) (clustertools.Plan, error) {
			all := nodes()
			return p.BuildJoin(ctx, cluster(`{"fsid":"`+fsid+`"}`, all[:3]), all[3:])
		}},
		{"remove_host", func(f *ct.Fake) {
			f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree.json"))
		}, func(p *Provider) (clustertools.Plan, error) {
			all := nodes()[:3]
			return p.BuildRemove(ctx, cluster(`{}`, all), all[2:])
		}},
		{"remove_no_osds", func(f *ct.Fake) {
			f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree.json"))
		}, func(p *Provider) (clustertools.Plan, error) {
			all := nodes()
			return p.BuildRemove(ctx, cluster(`{}`, all), all[3:])
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			tt.setup(f)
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
		{"fsid mismatch", func(f *ct.Fake) {
			f.Set(ct.ID(1), "ceph_status", ct.LoadResult(t, "status_ok.json"))
			f.Set(ct.ID(2), "ceph_status", ct.LoadResult(t, "status_other.json"))
		}, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, nodes()[:2])
			return err
		}, "belongs to cluster"},
		{"no admin member", func(*ct.Fake) {}, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, nodes()[3:])
			return err
		}, "role mon or admin"},
		{"admin unreachable", func(f *ct.Fake) { f.Fail(uuid.Nil, "ceph_status", errors.New("no keyring")) }, func(p *Provider) error {
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, nodes()[:1])
			return err
		}, "ceph status failed"},
		{"remove all", func(f *ct.Fake) { f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree.json")) }, func(p *Provider) error {
			_, err := p.PlanRemove(ctx, cluster(`{}`, nodes()), nodes())
			return err
		}, "cannot remove all"},
		{"remove all osds", func(f *ct.Fake) { f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree.json")) }, func(p *Provider) error {
			all := append(slices.Clone(nodes()[:3]), ct.Member(5, "mgmt", "admin"))
			_, err := p.PlanRemove(ctx, cluster(`{}`, all), all[:3])
			return err
		}, "no OSD would remain"},
		{"no admin remains", func(f *ct.Fake) { f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree.json")) }, func(p *Provider) error {
			all := nodes()
			_, err := p.PlanRemove(ctx, cluster(`{}`, all), all[:3])
			return err
		}, "no remaining member with role mon or admin"},
		{"bad role", func(*ct.Fake) {}, func(p *Provider) error {
			m := ct.Member(1, "ceph1")
			m.Role = "rgw"
			_, err := p.PlanCreate(ctx, clustertypes.Spec{Type: Type}, []clustertypes.Member{m})
			return err
		}, "unknown role"},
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
		name, status, tree string
		cfg                string
		state              clustertypes.State
		unhealthy          []int
		reasons            []string
	}{
		{"ok", "status_ok.json", "tree.json", `{}`, clustertypes.StateHealthy, nil, nil},
		{"warn", "status_warn.json", "tree_degraded.json", `{}`, clustertypes.StateDegraded, []int{1, 2},
			[]string{"HEALTH_WARN", "OSD_DOWN: 1 osds down", "2 of 3 monitors in quorum", "1 of 6 OSDs down"}},
		{"err", "status_err.json", "tree.json", `{}`, clustertypes.StateCritical, nil, []string{"HEALTH_ERR", "no active mgr"}},
		{"fsid", "status_ok.json", "tree.json", `{"fsid":"aaaaaaaa-1c7a-4c63-9f3e-2b7d0e1a9c11"}`, clustertypes.StateCritical, nil, []string{"differs"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "ceph_status", ct.LoadResult(t, tt.status))
			f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, tt.tree))
			r, err := newProvider(t, f).Report(context.Background(), cluster(tt.cfg, nodes()[:3]))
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
			for _, want := range tt.reasons {
				if !slices.Contains(r.Status.Reasons, want) && !strings.Contains(strings.Join(r.Status.Reasons, "|"), want) {
					t.Errorf("reasons %v lack %q", r.Status.Reasons, want)
				}
			}
			d := r.Detail.(*Detail)
			if len(d.OSDs) != 6 || d.OSDs[0].ID != 0 || d.OSDs[5].ID != 5 || d.OSDs[0].ServerID != ct.ID(1).String() {
				t.Fatalf("osds %+v", d.OSDs)
			}
			if tt.name == "warn" && (len(d.Checks) != 1 || len(d.PGStates) != 2) {
				t.Fatalf("muted checks must be hidden: %+v", d.Checks)
			}
		})
	}
	// No answer.
	f := ct.NewFake()
	f.Fail(uuid.Nil, "ceph_status", errors.New("timeout"))
	r, _ := newProvider(t, f).Report(context.Background(), cluster(`{}`, nodes()[:2]))
	if r.Status.State != clustertypes.StateUnknown || r.Status.Members[0].Healthy {
		t.Fatalf("no answer: %+v", r.Status)
	}
}

func TestOsdAction(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		id      uint32
		op      OsdOp
		safe    string
		offline []int
		wantErr error
		wantOn  int    // server index the action ran on
		wantOp  string // last op
	}{
		{"out", 2, OsdOut, "", nil, nil, 1, "ceph_osd_out"},
		{"out already out", 3, OsdOut, "", nil, clustertools.ErrPrecondition, 0, ""},
		{"in", 3, OsdIn, "", nil, nil, 1, "ceph_osd_in"},
		{"in already in", 2, OsdIn, "", nil, clustertools.ErrPrecondition, 0, ""},
		{"unknown osd", 42, OsdOut, "", nil, clustertools.ErrNotFound, 0, ""},
		{"purge in osd", 2, OsdPurge, "", nil, clustertools.ErrPrecondition, 0, ""},
		{"purge unsafe", 3, OsdPurge, "unsafe.json", nil, clustertools.ErrPrecondition, 0, ""},
		{"purge on host", 3, OsdPurge, "safe.json", nil, nil, 2, "ceph_osd_purge"},
		{"purge host offline down osd", 3, OsdPurge, "safe.json", []int{2}, nil, 1, "ceph_osd_purge"},
		{"purge host offline up osd", 5, OsdPurge, "safe.json", []int{3}, clustertools.ErrPrecondition, 0, ""},
		{"out of range", 99999, OsdOut, "", nil, clustertools.ErrInvalid, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := ct.NewFake()
			f.Set(uuid.Nil, "ceph_osd_list", ct.LoadResult(t, "tree_degraded.json"))
			if tt.safe != "" {
				f.Set(uuid.Nil, "ceph_osd_safe_to_destroy", ct.LoadResult(t, tt.safe))
			}
			for _, i := range tt.offline {
				f.Offline[ct.ID(i)] = true
			}
			res, err := newProvider(t, f).OsdAction(ctx, cluster(`{}`, nodes()[:3]), tt.id, tt.op, clustertools.RunMeta{RequestedBy: "alice", AuditID: "a1"})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				for _, c := range f.Calls() {
					if c.Op == "ceph_osd_purge" || c.Op == "ceph_osd_out" || c.Op == "ceph_osd_in" {
						t.Fatalf("no change expected, got %s", c.Op)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			calls := f.Calls()
			last := calls[len(calls)-1]
			if last.Op != tt.wantOp || last.Server != ct.ID(tt.wantOn) || last.Meta.AuditID != "a1" {
				t.Fatalf("last call %s on %s (%+v)", last.Op, last.Server, last.Meta)
			}
			if tt.op == OsdPurge {
				pg := last.Action.GetClustertools().GetCephOsdPurge()
				if pg.GetConfirm() != "osd.3" || pg.GetStopDaemon() != (tt.wantOn == 2) {
					t.Fatalf("purge %+v", pg)
				}
			}
			if res.OSD.ID != tt.id {
				t.Fatal("osd")
			}
		})
	}
}
