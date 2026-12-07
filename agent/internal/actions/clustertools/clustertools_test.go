package clustertools

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	ct "github.com/zenit-hosting-de/zenitdeck/agent/internal/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const secret = "S3cretRootPW"

// fakeService records the operation and fails with an error containing the
// join password, to prove the handler redacts it.
type fakeService struct {
	called   string
	fail     bool
	validate error
}

func (f *fakeService) ValidateAction(*agentv1.ClusterToolAction) error { return f.validate }

func (f *fakeService) cmd(op string) (*agentv1.ClusterToolCommandResult, error) {
	f.called = op
	if f.fail {
		return nil, errors.New("pvecm failed: password " + secret + " rejected")
	}
	return &agentv1.ClusterToolCommandResult{Operation: op}, nil
}

func (f *fakeService) PveStatus(context.Context) (*agentv1.PveClusterStatus, error) {
	f.called = "pve_status"
	return &agentv1.PveClusterStatus{}, nil
}
func (f *fakeService) PveCreate(context.Context, *agentv1.PveCreate) (*agentv1.ClusterToolCommandResult, error) {
	return f.cmd("pve_create")
}
func (f *fakeService) PveJoin(context.Context, *agentv1.PveJoin) (*agentv1.ClusterToolCommandResult, error) {
	return f.cmd("pve_join")
}
func (f *fakeService) PveDelNode(context.Context, *agentv1.PveDelNode) (*agentv1.ClusterToolCommandResult, error) {
	return f.cmd("pve_del_node")
}
func (f *fakeService) CephStatus(context.Context) (*agentv1.CephClusterStatus, error) {
	f.called = "ceph_status"
	return &agentv1.CephClusterStatus{}, nil
}
func (f *fakeService) CephOsdList(context.Context) (*agentv1.CephOsdTree, error) {
	f.called = "ceph_osd_list"
	return &agentv1.CephOsdTree{}, nil
}
func (f *fakeService) CephOsdMark(_ context.Context, _ uint32, in bool) (*agentv1.ClusterToolCommandResult, error) {
	if in {
		return f.cmd("ceph_osd_in")
	}
	return f.cmd("ceph_osd_out")
}
func (f *fakeService) CephOsdSafeToDestroy(context.Context, uint32) (*agentv1.CephOsdSafety, error) {
	f.called = "ceph_osd_safe_to_destroy"
	return &agentv1.CephOsdSafety{}, nil
}
func (f *fakeService) CephOsdPurge(_ context.Context, _ *agentv1.CephOsdPurge, p func(string)) (*agentv1.ClusterToolCommandResult, error) {
	p("purging")
	return f.cmd("ceph_osd_purge")
}
func (f *fakeService) KeepalivedRender(_ context.Context, _ *agentv1.KeepalivedRender, p func(string)) (*agentv1.KeepalivedRenderResult, error) {
	f.called = "keepalived_render"
	p("rendering with authpw")
	return &agentv1.KeepalivedRenderResult{}, nil
}
func (f *fakeService) KeepalivedStatus(context.Context) (*agentv1.KeepalivedState, error) {
	f.called = "keepalived_status"
	return &agentv1.KeepalivedState{}, nil
}
func (f *fakeService) PatroniStatus(context.Context, string) (*agentv1.PatroniClusterState, error) {
	f.called = "patroni_status"
	return &agentv1.PatroniClusterState{}, nil
}
func (f *fakeService) PatroniSwitchover(context.Context, *agentv1.PatroniSwitchover) (*agentv1.ClusterToolCommandResult, error) {
	return f.cmd("patroni_switchover")
}
func (f *fakeService) PatroniFailover(context.Context, *agentv1.PatroniFailover) (*agentv1.ClusterToolCommandResult, error) {
	return f.cmd("patroni_failover")
}
func (f *fakeService) RedisSentinelStatus(context.Context) (*agentv1.RedisSentinelState, error) {
	f.called = "redis_sentinel_status"
	return &agentv1.RedisSentinelState{}, nil
}
func (f *fakeService) RedisSentinelFailover(context.Context, string) (*agentv1.ClusterToolCommandResult, error) {
	return f.cmd("redis_sentinel_failover")
}

func env(a *agentv1.ClusterToolAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Clustertools{Clustertools: a}}
}

func TestExecuteMapsResults(t *testing.T) {
	tests := []struct {
		op         *agentv1.ClusterToolAction
		wantCalled string
		wantResult string // ActionResult oneof field name
	}{
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveStatus{PveStatus: &agentv1.PveStatus{}}}, "pve_status", "pve_cluster_status"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveCreate{PveCreate: &agentv1.PveCreate{}}}, "pve_create", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{}}}, "pve_join", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveDelNode{PveDelNode: &agentv1.PveDelNode{}}}, "pve_del_node", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephStatus{CephStatus: &agentv1.CephStatus{}}}, "ceph_status", "ceph_cluster_status"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdList{CephOsdList: &agentv1.CephOsdList{}}}, "ceph_osd_list", "ceph_osd_tree"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdOut{CephOsdOut: &agentv1.CephOsdOut{}}}, "ceph_osd_out", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdIn{CephOsdIn: &agentv1.CephOsdIn{}}}, "ceph_osd_in", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdSafeToDestroy{CephOsdSafeToDestroy: &agentv1.CephOsdSafeToDestroy{}}}, "ceph_osd_safe_to_destroy", "ceph_osd_safety"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{}}}, "ceph_osd_purge", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_KeepalivedRender{KeepalivedRender: &agentv1.KeepalivedRender{}}}, "keepalived_render", "keepalived_render"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_KeepalivedStatus{KeepalivedStatus: &agentv1.KeepalivedStatus{}}}, "keepalived_status", "keepalived_state"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniStatus{PatroniStatus: &agentv1.PatroniStatus{}}}, "patroni_status", "patroni_cluster_state"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniSwitchover{PatroniSwitchover: &agentv1.PatroniSwitchover{}}}, "patroni_switchover", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PatroniFailover{PatroniFailover: &agentv1.PatroniFailover{}}}, "patroni_failover", "cluster_tool_command"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelStatus{RedisSentinelStatus: &agentv1.RedisSentinelStatus{}}}, "redis_sentinel_status", "redis_sentinel_state"},
		{&agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_RedisSentinelFailover{RedisSentinelFailover: &agentv1.RedisSentinelFailover{}}}, "redis_sentinel_failover", "cluster_tool_command"},
	}
	for _, tt := range tests {
		t.Run(tt.wantCalled, func(t *testing.T) {
			f := &fakeService{}
			res, err := Handler{Svc: f}.Execute(context.Background(), env(tt.op), nil)
			if err != nil {
				t.Fatal(err)
			}
			if f.called != tt.wantCalled {
				t.Fatalf("called %q", f.called)
			}
			od := res.ProtoReflect().Descriptor().Oneofs().ByName("result")
			fd := res.ProtoReflect().WhichOneof(od)
			if fd == nil || string(fd.Name()) != tt.wantResult {
				t.Fatalf("result field %v, want %s", fd, tt.wantResult)
			}
		})
	}
}

func TestSecretsRedacted(t *testing.T) {
	join := &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_PveJoin{PveJoin: &agentv1.PveJoin{Password: secret}}}
	f := &fakeService{fail: true}
	_, err := Handler{Svc: f}.Execute(context.Background(), env(join), nil)
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("err = %v", err)
	}

	f = &fakeService{validate: errors.New("bad value " + secret)}
	if err := (Handler{Svc: f}).Validate(env(join)); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("validate err = %v", err)
	}
	// Execute re-validates and does not run on failure.
	if _, err := (Handler{Svc: f}).Execute(context.Background(), env(join), nil); err == nil || f.called != "" {
		t.Fatalf("executed despite invalid parameters: %v %q", err, f.called)
	}

	ka := &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_KeepalivedRender{KeepalivedRender: &agentv1.KeepalivedRender{
		Config: &agentv1.KeepalivedConfig{Instances: []*agentv1.VrrpInstance{{AuthPass: "authpw"}}},
	}}}
	var msgs []string
	_, err = Handler{Svc: &fakeService{}}.Execute(context.Background(), env(ka), func(m string, _ uint32) { msgs = append(msgs, m) })
	if err != nil || len(msgs) != 1 || strings.Contains(msgs[0], "authpw") {
		t.Fatalf("progress %v err %v", msgs, err)
	}
}

func TestValidateMissing(t *testing.T) {
	if err := (Handler{Svc: &fakeService{}}).Validate(&agentv1.ActionEnvelope{}); err == nil {
		t.Fatal("missing action accepted")
	}
}

func TestRegisterAndCapability(t *testing.T) {
	d := actions.NewDispatcher()
	Register(d, &fakeService{})
	h, ok := d.Lookup(Kind)
	if !ok {
		t.Fatal("not registered")
	}
	if h.Capability() != CapabilityClusterTools || CapabilityClusterTools != "clustertools" {
		t.Fatalf("capability %q", h.Capability())
	}
	// Until config.Policy knows the capability, the policy denies it (fail closed).
	if (config.Policy{Kubernetes: true, Services: true, System: true}).Allows(CapabilityClusterTools) {
		t.Log("config.Policy already allows clustertools (wiring done)")
	}
}

func TestRealServiceValidation(t *testing.T) {
	svc, err := ct.New(ct.DefaultConfig(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := Handler{Svc: svc}
	bad := &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{Id: 1, Confirm: "osd.2"}}}
	if err := h.Validate(env(bad)); err == nil {
		t.Fatal("wrong confirmation accepted")
	}
	good := &agentv1.ClusterToolAction{Op: &agentv1.ClusterToolAction_CephOsdPurge{CephOsdPurge: &agentv1.CephOsdPurge{Id: 1, Confirm: "osd.1"}}}
	if err := h.Validate(env(good)); err != nil {
		t.Fatal(err)
	}
}
