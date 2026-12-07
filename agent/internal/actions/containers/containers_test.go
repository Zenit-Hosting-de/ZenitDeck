package containers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/containers"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeSvc struct {
	calls     []string
	err       error
	validated *agentv1.ContainerAction
}

func (f *fakeSvc) rec(s string) { f.calls = append(f.calls, s) }

func (f *fakeSvc) ValidateAction(a *agentv1.ContainerAction) error { f.validated = a; return f.err }
func (f *fakeSvc) Detect(context.Context) (*agentv1.ContainerRuntimeInfo, error) {
	f.rec("detect")
	return &agentv1.ContainerRuntimeInfo{Runtime: "docker"}, f.err
}
func (f *fakeSvc) ListContainers(_ context.Context, all bool) (*agentv1.ContainerList, error) {
	f.rec(fmt.Sprint("list ", all))
	return &agentv1.ContainerList{}, f.err
}
func (f *fakeSvc) InspectContainer(_ context.Context, id string) (*agentv1.ContainerDetails, error) {
	f.rec("inspect " + id)
	return &agentv1.ContainerDetails{}, f.err
}
func (f *fakeSvc) ControlContainer(_ context.Context, c *agentv1.ControlContainer) (*agentv1.ContainerDetails, error) {
	f.rec("control " + c.GetId())
	return &agentv1.ContainerDetails{}, f.err
}
func (f *fakeSvc) ListImages(context.Context, bool) (*agentv1.ImageList, error) {
	f.rec("images")
	return &agentv1.ImageList{}, f.err
}
func (f *fakeSvc) PullImage(_ context.Context, p *agentv1.PullImage, progress func(string)) (*agentv1.ImageOperationResult, error) {
	f.rec("pull " + p.GetRef())
	progress("layer")
	return &agentv1.ImageOperationResult{}, f.err
}
func (f *fakeSvc) RemoveImage(_ context.Context, r *agentv1.RemoveImage) (*agentv1.ImageOperationResult, error) {
	f.rec("rmi " + r.GetRef())
	return &agentv1.ImageOperationResult{}, f.err
}
func (f *fakeSvc) PruneImages(_ context.Context, d bool) (*agentv1.ImageOperationResult, error) {
	f.rec(fmt.Sprint("prune ", d))
	return &agentv1.ImageOperationResult{}, f.err
}
func (f *fakeSvc) ListNetworks(context.Context) (*agentv1.ContainerNetworkList, error) {
	f.rec("networks")
	return &agentv1.ContainerNetworkList{}, f.err
}
func (f *fakeSvc) ListVolumes(context.Context) (*agentv1.ContainerVolumeList, error) {
	f.rec("volumes")
	return &agentv1.ContainerVolumeList{}, f.err
}
func (f *fakeSvc) ComposeList(context.Context) (*agentv1.ComposeProjectList, error) {
	f.rec("compose ls")
	return &agentv1.ComposeProjectList{}, f.err
}
func (f *fakeSvc) ComposeUp(_ context.Context, u *agentv1.ComposeUp, _ func(string)) (*agentv1.ComposeResult, error) {
	f.rec("up " + u.GetProject())
	return &agentv1.ComposeResult{}, f.err
}
func (f *fakeSvc) ComposeDown(_ context.Context, d *agentv1.ComposeDown) (*agentv1.ComposeResult, error) {
	f.rec("down " + d.GetProject())
	return &agentv1.ComposeResult{}, f.err
}
func (f *fakeSvc) ComposePs(_ context.Context, p string) (*agentv1.ComposeResult, error) {
	f.rec("ps " + p)
	return &agentv1.ComposeResult{}, f.err
}
func (f *fakeSvc) Stats(context.Context, []string) (*agentv1.ContainerStatsList, error) {
	f.rec("stats")
	return &agentv1.ContainerStatsList{}, f.err
}
func (f *fakeSvc) Logs(_ context.Context, l *agentv1.ContainerLogs, emit func([]byte) error) error {
	f.rec("logs " + l.GetId())
	if err := emit([]byte("line\n")); err != nil {
		return err
	}
	return f.err
}
func (f *fakeSvc) Exec(_ context.Context, e *agentv1.ContainerExec, _ containers.StreamConn) (int32, error) {
	f.rec("exec " + e.GetId())
	return 5, f.err
}

func env(a *agentv1.ContainerAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Containers{Containers: a}}
}

func TestRegisterAndCapability(t *testing.T) {
	d := actions.NewDispatcher()
	Register(d, &fakeSvc{})
	h, ok := d.Lookup(Kind)
	if !ok || h.Capability() != "containers" {
		t.Fatalf("handler = %v, %v", h, ok)
	}
}

func TestValidate(t *testing.T) {
	f := &fakeSvc{}
	h := Handler{Svc: f}
	if err := h.Validate(&agentv1.ActionEnvelope{}); err == nil {
		t.Fatal("missing action accepted")
	}
	a := &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Detect{Detect: &agentv1.ContainerDetect{}}}
	if err := h.Validate(env(a)); err != nil || f.validated != a {
		t.Fatalf("err = %v", err)
	}
	f.err = errors.New("bad")
	if err := h.Validate(env(a)); err == nil {
		t.Fatal("service validation ignored")
	}
}

func TestExecute(t *testing.T) {
	tests := []struct {
		name     string
		a        *agentv1.ContainerAction
		wantCall string
		wantRes  string // ActionResult oneof field name
		wantErr  string
	}{
		{"detect", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Detect{Detect: &agentv1.ContainerDetect{}}}, "detect", "container_runtime", ""},
		{"list", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ListContainers{ListContainers: &agentv1.ListContainers{All: true}}}, "list true", "container_list", ""},
		{"inspect", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_InspectContainer{InspectContainer: &agentv1.InspectContainer{Id: "x"}}}, "inspect x", "container_details", ""},
		{"control", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Control{Control: &agentv1.ControlContainer{Id: "x", Op: 1}}}, "control x", "container_details", ""},
		{"images", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ListImages{ListImages: &agentv1.ListImages{}}}, "images", "image_list", ""},
		{"pull", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_PullImage{PullImage: &agentv1.PullImage{Ref: "nginx"}}}, "pull nginx", "image_operation", ""},
		{"rmi", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_RemoveImage{RemoveImage: &agentv1.RemoveImage{Ref: "nginx"}}}, "rmi nginx", "image_operation", ""},
		{"prune", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_PruneImages{PruneImages: &agentv1.PruneImages{DanglingOnly: true}}}, "prune true", "image_operation", ""},
		{"networks", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ListNetworks{ListNetworks: &agentv1.ListContainerNetworks{}}}, "networks", "container_networks", ""},
		{"volumes", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ListVolumes{ListVolumes: &agentv1.ListContainerVolumes{}}}, "volumes", "container_volumes", ""},
		{"compose ls", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeList{ComposeList: &agentv1.ComposeList{}}}, "compose ls", "compose_projects", ""},
		{"up", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeUp{ComposeUp: &agentv1.ComposeUp{Project: "p"}}}, "up p", "compose_result", ""},
		{"down", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposeDown{ComposeDown: &agentv1.ComposeDown{Project: "p"}}}, "down p", "compose_result", ""},
		{"ps", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_ComposePs{ComposePs: &agentv1.ComposePs{Project: "p"}}}, "ps p", "compose_result", ""},
		{"stats", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Stats{Stats: &agentv1.ContainerStatsQuery{}}}, "stats", "container_stats", ""},
		{"logs stream only", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Logs{Logs: &agentv1.ContainerLogs{Id: "x"}}}, "", "", "only valid as data stream"},
		{"exec stream only", &agentv1.ContainerAction{Op: &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: "x"}}}, "", "", "only valid as data stream"},
		{"no op", &agentv1.ContainerAction{}, "", "", "without operation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeSvc{}
			var prog []string
			res, err := Handler{Svc: f}.Execute(context.Background(), env(tt.a), func(m string, _ uint32) { prog = append(prog, m) })
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || len(f.calls) != 0 {
					t.Fatalf("err = %v, calls %v", err, f.calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(f.calls) != 1 || f.calls[0] != tt.wantCall {
				t.Fatalf("calls = %v", f.calls)
			}
			fd := res.ProtoReflect().WhichOneof(res.ProtoReflect().Descriptor().Oneofs().ByName("result"))
			if fd == nil || string(fd.Name()) != tt.wantRes {
				t.Fatalf("result field = %v, want %s", fd, tt.wantRes)
			}
		})
	}
}

func TestExecuteError(t *testing.T) {
	f := &fakeSvc{err: errors.New("engine down")}
	res, err := Handler{Svc: f}.Execute(context.Background(), env(&agentv1.ContainerAction{Op: &agentv1.ContainerAction_ListImages{ListImages: &agentv1.ListImages{}}}), nil)
	if err == nil || res != nil {
		t.Fatalf("res = %v, err = %v", res, err)
	}
}

type conn struct {
	sent [][]byte
}

func (c *conn) Send(f *agentv1.StreamFrame) error {
	c.sent = append(c.sent, f.GetData().GetData())
	return nil
}
func (c *conn) Incoming() <-chan *agentv1.StreamFrame { return nil }

func TestStreamHandlers(t *testing.T) {
	logsEnv := env(&agentv1.ContainerAction{Op: &agentv1.ContainerAction_Logs{Logs: &agentv1.ContainerLogs{Id: "web"}}})
	execEnv := env(&agentv1.ContainerAction{Op: &agentv1.ContainerAction_Exec{Exec: &agentv1.ContainerExec{Id: "web", Cmd: []string{"sh"}}}})
	tests := []struct {
		name     string
		serve    func(*fakeSvc, *agentv1.ActionEnvelope, *conn) (int32, error)
		env      *agentv1.ActionEnvelope
		svcErr   error
		wantCode int32
		wantErr  bool
		wantCall string
	}{
		{"logs", func(f *fakeSvc, e *agentv1.ActionEnvelope, c *conn) (int32, error) {
			return LogsStreamHandler{Svc: f}.ServeConn(context.Background(), e, c)
		}, logsEnv, nil, 0, false, "logs web"},
		{"logs error", func(f *fakeSvc, e *agentv1.ActionEnvelope, c *conn) (int32, error) {
			return LogsStreamHandler{Svc: f}.ServeConn(context.Background(), e, c)
		}, logsEnv, errors.New("x"), 1, true, "logs web"},
		{"logs with exec authorization", func(f *fakeSvc, e *agentv1.ActionEnvelope, c *conn) (int32, error) {
			return LogsStreamHandler{Svc: f}.ServeConn(context.Background(), e, c)
		}, execEnv, nil, 1, true, ""},
		{"exec", func(f *fakeSvc, e *agentv1.ActionEnvelope, c *conn) (int32, error) {
			return ExecStreamHandler{Svc: f}.ServeConn(context.Background(), e, c)
		}, execEnv, nil, 5, false, "exec web"},
		{"exec with logs authorization", func(f *fakeSvc, e *agentv1.ActionEnvelope, c *conn) (int32, error) {
			return ExecStreamHandler{Svc: f}.ServeConn(context.Background(), e, c)
		}, logsEnv, nil, 1, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeSvc{err: tt.svcErr}
			c := &conn{}
			code, err := tt.serve(f, tt.env, c)
			if code != tt.wantCode || (err != nil) != tt.wantErr {
				t.Fatalf("code = %d, err = %v", code, err)
			}
			if tt.wantCall == "" && len(f.calls) != 0 || tt.wantCall != "" && (len(f.calls) != 1 || f.calls[0] != tt.wantCall) {
				t.Fatalf("calls = %v", f.calls)
			}
		})
	}
	if (LogsStreamHandler{}).Kind() != Kind || (ExecStreamHandler{}).Kind() != Kind {
		t.Fatal("kind")
	}
}
