package gameservers

import (
	"context"
	"errors"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/gameservers"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeSvc struct {
	calls []string
	err   error
}

func (f *fakeSvc) rec(s string) { f.calls = append(f.calls, s) }

func (f *fakeSvc) ValidateAction(*agentv1.GameserverAction) error { return f.err }
func (f *fakeSvc) Install(_ context.Context, in *agentv1.GameserverInstall, p func(string)) (*agentv1.GameserverOperationResult, error) {
	f.rec("install " + in.GetInstanceId())
	p("step")
	return &agentv1.GameserverOperationResult{}, f.err
}
func (f *fakeSvc) Update(_ context.Context, in *agentv1.GameserverUpdate, _ func(string)) (*agentv1.GameserverOperationResult, error) {
	f.rec("update " + in.GetInstanceId())
	return &agentv1.GameserverOperationResult{}, f.err
}
func (f *fakeSvc) Uninstall(_ context.Context, in *agentv1.GameserverUninstall, _ func(string)) (*agentv1.GameserverOperationResult, error) {
	f.rec("uninstall " + in.GetInstanceId())
	return &agentv1.GameserverOperationResult{}, f.err
}
func (f *fakeSvc) Control(_ context.Context, id, verb string) (*agentv1.GameserverInstance, error) {
	f.rec(verb + " " + id)
	return &agentv1.GameserverInstance{}, f.err
}
func (f *fakeSvc) Status(_ context.Context, id string, _ bool) (*agentv1.GameserverInstance, error) {
	f.rec("status " + id)
	return &agentv1.GameserverInstance{}, f.err
}
func (f *fakeSvc) List(context.Context, bool) (*agentv1.GameserverInstanceList, error) {
	f.rec("list")
	return &agentv1.GameserverInstanceList{}, f.err
}
func (f *fakeSvc) Configure(_ context.Context, in *agentv1.GameserverConfigure) (*agentv1.GameserverInstance, error) {
	f.rec("configure " + in.GetInstanceId())
	return &agentv1.GameserverInstance{}, f.err
}
func (f *fakeSvc) ConsoleCommand(_ context.Context, id, cmd string) (*agentv1.GameserverConsoleResult, error) {
	f.rec("console " + id + " " + cmd)
	return &agentv1.GameserverConsoleResult{}, f.err
}
func (f *fakeSvc) BuildInfo(_ context.Context, id string) (*agentv1.GameserverBuildInfo, error) {
	f.rec("build " + id)
	return &agentv1.GameserverBuildInfo{}, f.err
}
func (f *fakeSvc) Console(_ context.Context, a *agentv1.GameserverConsoleAttach, _ gameservers.StreamConn, _ gameservers.Follower) (int32, error) {
	f.rec("attach " + a.GetInstanceId())
	return 0, f.err
}

func envOf(a *agentv1.GameserverAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Gameservers{Gameservers: a}}
}

func TestExecute(t *testing.T) {
	tests := []struct {
		name   string
		a      *agentv1.GameserverAction
		call   string
		result string
	}{
		{"install", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{InstanceId: "a"}}}, "install a", "gameserver_operation"},
		{"update", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Update{Update: &agentv1.GameserverUpdate{InstanceId: "a"}}}, "update a", "gameserver_operation"},
		{"uninstall", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Uninstall{Uninstall: &agentv1.GameserverUninstall{InstanceId: "a"}}}, "uninstall a", "gameserver_operation"},
		{"start", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Start{Start: &agentv1.GameserverStart{InstanceId: "a"}}}, "start a", "gameserver_instance"},
		{"stop", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Stop{Stop: &agentv1.GameserverStop{InstanceId: "a"}}}, "stop a", "gameserver_instance"},
		{"restart", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Restart{Restart: &agentv1.GameserverRestart{InstanceId: "a"}}}, "restart a", "gameserver_instance"},
		{"status", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Status{Status: &agentv1.GameserverStatusQuery{InstanceId: "a"}}}, "status a", "gameserver_instance"},
		{"configure", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Configure{Configure: &agentv1.GameserverConfigure{InstanceId: "a"}}}, "configure a", "gameserver_instance"},
		{"list", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_List{List: &agentv1.GameserverListInstances{}}}, "list", "gameserver_instances"},
		{"console", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_ConsoleCommand{ConsoleCommand: &agentv1.GameserverConsoleCommand{InstanceId: "a", Command: "list"}}}, "console a list", "gameserver_console"},
		{"build", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_BuildInfo{BuildInfo: &agentv1.GameserverBuildQuery{InstanceId: "a"}}}, "build a", "gameserver_build_info"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeSvc{}
			h := Handler{Svc: f}
			res, err := h.Execute(context.Background(), envOf(tt.a), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(f.calls) != 1 || f.calls[0] != tt.call {
				t.Fatalf("calls = %v", f.calls)
			}
			od := res.ProtoReflect().Descriptor().Oneofs().ByName("result")
			if fd := res.ProtoReflect().WhichOneof(od); fd == nil || string(fd.Name()) != tt.result {
				t.Fatalf("result field = %v", fd)
			}
			// Errors propagate without a result.
			f.err = errors.New("boom")
			if res, err := h.Execute(context.Background(), envOf(tt.a), nil); err == nil || res != nil {
				t.Fatalf("error not propagated: %v %v", res, err)
			}
		})
	}
}

func TestStreamOnlyAndValidate(t *testing.T) {
	f := &fakeSvc{}
	h := Handler{Svc: f}
	attach := &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Console{Console: &agentv1.GameserverConsoleAttach{InstanceId: "a"}}}
	if _, err := h.Execute(context.Background(), envOf(attach), nil); !errors.Is(err, ErrStreamOnly) {
		t.Fatalf("attach as action = %v", err)
	}
	if err := h.Validate(&agentv1.ActionEnvelope{}); err == nil {
		t.Fatal("missing action accepted")
	}
	if h.Capability() != CapabilityGameservers {
		t.Fatal("capability")
	}
	code, err := ConsoleStreamHandler{Svc: f}.ServeConn(context.Background(), envOf(attach), nil)
	if code != 0 || err != nil || f.calls[0] != "attach a" {
		t.Fatalf("ServeConn = %d %v %v", code, err, f.calls)
	}
	if code, err := (ConsoleStreamHandler{Svc: f}).ServeConn(context.Background(), envOf(&agentv1.GameserverAction{}), nil); code == 0 || err == nil {
		t.Fatal("stream without console authorization served")
	}
}

func TestRegister(t *testing.T) {
	d := actions.NewDispatcher()
	Register(d, &fakeSvc{})
	if _, ok := d.Lookup(Kind); !ok {
		t.Fatal("not registered")
	}
}
