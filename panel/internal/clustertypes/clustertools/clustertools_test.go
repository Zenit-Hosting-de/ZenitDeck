package clustertools_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	ct "github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools/clustertoolstest"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestParseConfig(t *testing.T) {
	tests := []struct {
		in   string
		want string // error substring, "" = ok
	}{
		{``, ""},
		{`{"status_timeout":"20s","ceph":{"max_osd_id":100}}`, ""},
		{`{"status_timeout":"0s"}`, "status_timeout"},
		{`{"status_timeout":20}`, "duration must be a string"},
		{`{"concurrency":0}`, "concurrency"},
		{`{"keepalived":{"unit":"keepalived; rm"}}`, "keepalived.unit"},
		{`{"ceph":{"safe_to_destroy_poll":"2h","safe_to_destroy_timeout":"1h"}}`, "safe_to_destroy_poll"},
		{`{"bogus":1}`, "unknown field"},
		{`{} {}`, "trailing"},
	}
	for _, tt := range tests {
		c, err := clustertools.ParseConfig([]byte(tt.in))
		if tt.want == "" {
			if err != nil {
				t.Errorf("%s: %v", tt.in, err)
			}
			if tt.in != "" && strings.Contains(tt.in, "20s") && c.StatusTimeout.Duration != 20*time.Second {
				t.Errorf("status_timeout not applied")
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err %v, want %q", tt.in, err, tt.want)
		}
	}
}

func ctAction(a *agentv1.ClusterToolAction) *agentv1.ClusterToolAction { return a }

func TestValidateAction(t *testing.T) {
	cfg := clustertools.DefaultConfig()
	fp := strings.Repeat("AB:", 31) + "AB"
	tests := []struct {
		name string
		a    *agentv1.ClusterToolAction
		ok   bool
	}{
		{"nil", nil, false},
		{"empty", &agentv1.ClusterToolAction{}, false},
		{"status", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveStatus{PveStatus: &agentv1.PveStatus{}}}, true},
		{"create", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "prod-1"}}}, true},
		{"create long name", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "a-very-long-cluster"}}}, false},
		{"create shell", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{ClusterName: "x;rm"}}}, false},
		{"join ssh", ctAction(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{PeerAddress: "pve1.example.org", UseSsh: true}}}), true},
		{"join ssh with password", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{PeerAddress: "pve1", UseSsh: true, Password: "x"}}}, false},
		{"join pw no fp", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{PeerAddress: "10.0.0.1"}}}, false},
		{"join pw fp", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{PeerAddress: "10.0.0.1", Fingerprint: fp}}}, true},
		{"join bad peer", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{PeerAddress: "-x", UseSsh: true}}}, false},
		{"delnode", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveDelNode{PveDelNode: &agentv1.PveDelNode{Node: "pve3", Confirm: "pve3"}}}, true},
		{"delnode no confirm", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveDelNode{PveDelNode: &agentv1.PveDelNode{Node: "pve3"}}}, false},
		{"osd out", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdOut{CephOsdOut: &agentv1.CephOsdOut{Id: 12}}}, true},
		{"osd out range", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdOut{CephOsdOut: &agentv1.CephOsdOut{Id: 100000}}}, false},
		{"purge", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{Id: 3, Confirm: "osd.3"}}}, true},
		{"purge bad confirm", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{Id: 3, Confirm: "osd.4"}}}, false},
		{"patroni url", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniStatus{PatroniStatus: &agentv1.PatroniStatus{RestUrl: "https://127.0.0.1:8008"}}}, true},
		{"patroni url creds", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniStatus{PatroniStatus: &agentv1.PatroniStatus{RestUrl: "http://a:b@x"}}}, false},
		{"patroni url file", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniStatus{PatroniStatus: &agentv1.PatroniStatus{RestUrl: "file:///etc/passwd"}}}, false},
		{"switchover", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniSwitchover{PatroniSwitchover: &agentv1.PatroniSwitchover{Leader: "db1"}}}, true},
		{"failover no candidate", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniFailover{PatroniFailover: &agentv1.PatroniFailover{}}}, false},
		{"sentinel failover", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelFailover{RedisSentinelFailover: &agentv1.RedisSentinelFailover{MasterName: "my-master"}}}, true},
		{"sentinel failover bad", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelFailover{RedisSentinelFailover: &agentv1.RedisSentinelFailover{MasterName: "a b"}}}, false},
		{"keepalived auth", &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_KeepalivedRender{KeepalivedRender: &agentv1.KeepalivedRender{Config: &agentv1.KeepalivedConfig{
			Instances: []*agentv1.VrrpInstance{{Name: "V", State: "MASTER", Interface: "eth0", VirtualRouterId: 1, Priority: 100, AuthPass: "secret", VirtualIpaddresses: []string{"10.0.0.1"}}}}}}}, false},
	}
	for _, tt := range tests {
		err := clustertools.ValidateAction(tt.a, cfg)
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v, ok want %v", tt.name, err, tt.ok)
		}
	}
}

func TestSanitize(t *testing.T) {
	if got := clustertools.Sanitize("a\x00b\nc\x1b[31m", 100); got != "ab c[31m" {
		t.Fatalf("%q", got)
	}
	if got := clustertools.Sanitize("äöü", 3); got != "ä…" {
		t.Fatalf("%q", got)
	}
}

type internalRec struct{ ops []string }

func (r *internalRec) Internal(_ context.Context, s clustertools.Step) error {
	r.ops = append(r.ops, string(s.Kind)+":"+s.ServerID)
	return nil
}

type filler struct{}

func (filler) Fill(_ context.Context, s clustertools.Step, env *agentv1.ActionEnvelope) error {
	env.GetClustertools().GetPveJoin().Password = "pw"
	return nil
}

func TestExecutor(t *testing.T) {
	id := ct.ID(1)
	join := clustertools.Envelope(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{PeerAddress: "p", Fingerprint: "x"}}})
	safe := clustertools.Envelope(&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdSafeToDestroy{CephOsdSafeToDestroy: &agentv1.CephOsdSafeToDestroy{Id: 1}}})
	b := clustertools.NewBuilder("t", "op", "s")
	b.Seq(clustertools.Step{Name: "join", Kind: clustertools.StepAgent, ServerID: id.String(), Action: join, Timeout: time.Second,
		Runtime: []string{clustertools.RuntimePveRootPassword}})
	b.Seq(clustertools.Step{Name: "poll", Kind: clustertools.StepPoll, ServerID: id.String(), Action: safe, Timeout: time.Hour,
		Poll: time.Minute, Until: clustertools.UntilCephSafeToDestroy})
	b.Memberships(clustertools.StepMembershipAdd, []clustertools.Node{{ServerID: id, Name: "n"}}).Finalize()
	pl := b.Plan()

	f := ct.NewFake()
	polls := 0
	f.Set(uuid.Nil, "ceph_osd_safe_to_destroy", &agentv1.ActionResult{Result: &agentv1.ActionResult_CephOsdSafety{CephOsdSafety: &agentv1.CephOsdSafety{}}})
	rec := &internalRec{}
	var events []string
	e := &clustertools.Executor{Agent: f, Internal: rec, Runtime: filler{},
		Progress: func(ev clustertools.StepEvent) { events = append(events, ev.Step.Name+":"+ev.Status) },
		Sleep: func(context.Context, time.Duration) error {
			polls++
			if polls == 3 {
				f.Set(uuid.Nil, "ceph_osd_safe_to_destroy", &agentv1.ActionResult{Result: &agentv1.ActionResult_CephOsdSafety{CephOsdSafety: &agentv1.CephOsdSafety{SafeToDestroy: true}}})
			}
			return nil
		}}
	if err := e.Execute(context.Background(), pl); err != nil {
		t.Fatal(err)
	}
	calls := f.Calls()
	if calls[0].Action.GetClustertools().GetPveJoin().GetPassword() != "pw" {
		t.Fatal("runtime secret not filled")
	}
	if pl.Steps[0].Action.GetClustertools().GetPveJoin().GetPassword() != "" {
		t.Fatal("plan must not be mutated")
	}
	if len(calls) != 5 || polls != 3 || len(rec.ops) != 2 {
		t.Fatalf("calls %d polls %d internal %v", len(calls), polls, rec.ops)
	}
	if events[len(events)-1] != "finalize:succeeded" {
		t.Fatalf("events %v", events)
	}

	// Without runtime filler the step fails, later batches do not run.
	f2 := ct.NewFake()
	rec2 := &internalRec{}
	err := (&clustertools.Executor{Agent: f2, Internal: rec2}).Execute(context.Background(), pl)
	if err == nil || !strings.Contains(err.Error(), "runtime secrets") || len(rec2.ops) != 0 {
		t.Fatalf("err %v ops %v", err, rec2.ops)
	}

	// Poll timeout.
	f3 := ct.NewFake()
	f3.Set(uuid.Nil, "ceph_osd_safe_to_destroy", &agentv1.ActionResult{Result: &agentv1.ActionResult_CephOsdSafety{CephOsdSafety: &agentv1.CephOsdSafety{}}})
	e3 := &clustertools.Executor{Agent: f3, Sleep: func(context.Context, time.Duration) error { return nil }}
	_, err = e3.RunStep(context.Background(), clustertools.Step{Name: "p", Kind: clustertools.StepPoll, ServerID: id.String(), Action: safe,
		Timeout: time.Millisecond, Poll: time.Second, Until: clustertools.UntilCephSafeToDestroy})
	if err == nil || !strings.Contains(err.Error(), "not reached") {
		t.Fatalf("poll timeout: %v", err)
	}

	// Agent errors are reported.
	f4 := ct.NewFake()
	f4.Set(uuid.Nil, "pve_join", &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "pvecm add failed\x00"})
	_, err = (&clustertools.Executor{Agent: f4, Runtime: filler{}}).RunStep(context.Background(), pl.Steps[0])
	var ae *clustertools.ActionError
	if !errors.As(err, &ae) || ae.Msg != "pvecm add failed" {
		t.Fatalf("action error %v", err)
	}
}

func TestToClusterPlan(t *testing.T) {
	id := ct.ID(1)
	b := clustertools.NewBuilder("t", "op", "sum").Destructive().Warn("w %d", 1)
	b.Seq(clustertools.Step{Name: "a", Kind: clustertools.StepAgent, ServerID: id.String(),
		Action: clustertools.UnitEnvelope("x.service", agentv1.UnitOperation_UNIT_OPERATION_STOP)})
	b.Seq(clustertools.Step{Name: "w", Kind: clustertools.StepWait, Timeout: time.Second})
	b.Memberships(clustertools.StepMembershipRemove, []clustertools.Node{{ServerID: id, Name: "n", Role: "osd"}}).Finalize()
	cp := clustertools.ToClusterPlan(b.Plan())
	if !cp.Destructive || cp.Warnings[0] != "w 1" || len(cp.Steps) != 4 {
		t.Fatalf("%+v", cp)
	}
	if cp.Steps[0].Target.Kind != clustertypes.TargetServer || cp.Steps[0].Action == nil || cp.Steps[1].HealthCheck.Wait != time.Second ||
		cp.Steps[2].Internal.Op != "remove_member" || cp.Steps[2].Internal.Roles[0] != "osd" || cp.Steps[3].Internal.Op != "finalize" {
		t.Fatalf("%+v", cp.Steps)
	}
	if cp.Steps[0].Batch != 1 || cp.Steps[3].Batch != 4 {
		t.Fatal("batches")
	}
}

func TestParseNodes(t *testing.T) {
	m1, m2 := ct.Member(1, "a"), ct.Member(2, "A")
	_, err := clustertools.ParseNodes([]clustertypes.Member{m1, m2}, clustertools.NodeOptions{NameRe: clustertools.PveNodeNameRe})
	if err == nil || !strings.Contains(err.Error(), "used twice") {
		t.Fatalf("duplicate names: %v", err)
	}
	ns, err := clustertools.ParseNodes([]clustertypes.Member{m1, m2}, clustertools.NodeOptions{NameRe: clustertools.PveNodeNameRe,
		Names: map[string]string{ct.ID(2).String(): "b"}})
	if err != nil || ns[1].Name != "b" || ns[1].ServerName != "A" {
		t.Fatalf("%+v %v", ns, err)
	}
	if _, err := clustertools.ParseNodes([]clustertypes.Member{m1, m1}, clustertools.NodeOptions{}); err == nil {
		t.Fatal("duplicate id")
	}
	if _, err := clustertools.ParseNodes([]clustertypes.Member{m1, m2}, clustertools.NodeOptions{MaxMembers: 1}); err == nil {
		t.Fatal("max members")
	}
}
