package containersapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type fakeGW struct {
	mu        sync.Mutex
	connected bool
	envs      []*agentv1.ActionEnvelope
	answer    func(a *agentv1.ContainerAction) (*agentv1.ActionResult, error)
}

func (f *fakeGW) IsConnected(uuid.UUID) bool { return f.connected }

func (f *fakeGW) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{}
	r.Set(env)
	f.mu.Lock()
	f.envs = append(f.envs, env)
	f.mu.Unlock()
	if !f.connected {
		return nil, gateway.ErrNotConnected
	}
	return f.answer(env.GetContainers())
}

func (f *fakeGW) ops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.envs {
		m := e.GetContainers().ProtoReflect()
		out = append(out, string(m.WhichOneof(m.Descriptor().Oneofs().ByName("op")).Name()))
	}
	return out
}

// defaultAnswer simulates a docker host with one container "web".
func defaultAnswer(a *agentv1.ContainerAction) (*agentv1.ActionResult, error) {
	r := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
	web := &agentv1.Container{Id: "abc123abc123", Names: []string{"/web"}, Image: "nginx:1.27", State: "running"}
	switch {
	case a.GetDetect() != nil:
		r.Result = &agentv1.ActionResult_ContainerRuntime{ContainerRuntime: &agentv1.ContainerRuntimeInfo{Runtime: "docker", Available: true, Version: "27.1"}}
	case a.GetListContainers() != nil:
		r.Result = &agentv1.ActionResult_ContainerList{ContainerList: &agentv1.ContainerList{Containers: []*agentv1.Container{web}}}
	case a.GetInspectContainer() != nil, a.GetControl() != nil:
		r.Result = &agentv1.ActionResult_ContainerDetails{ContainerDetails: &agentv1.ContainerDetails{Container: web,
			EnvNames: []string{"PASSWORD", "HOME"}, Removed: a.GetControl().GetOp() == agentv1.ContainerOperation_CONTAINER_OPERATION_REMOVE}}
	case a.GetPullImage() != nil, a.GetRemoveImage() != nil, a.GetPruneImages() != nil:
		r.Result = &agentv1.ActionResult_ImageOperation{ImageOperation: &agentv1.ImageOperationResult{Ref: a.GetPullImage().GetRef(), Status: "ok"}}
	default:
		return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "unsupported"}, nil
	}
	return r, nil
}

type fakeServers struct{ servers map[uuid.UUID]sqlc.Server }

func (f fakeServers) GetServer(_ context.Context, id uuid.UUID) (sqlc.Server, error) {
	s, ok := f.servers[id]
	if !ok {
		return sqlc.Server{}, pgx.ErrNoRows
	}
	return s, nil
}

type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	fail    bool
}

func (m *memAudit) Write(_ context.Context, e audit.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("audit down")
	}
	m.entries = append(m.entries, e)
	return nil
}

func (m *memAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return m.Write(ctx, e)
}

func (m *memAudit) last() audit.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) == 0 {
		return audit.Entry{}
	}
	return m.entries[len(m.entries)-1]
}

type env struct {
	svc    *Service
	gw     *fakeGW
	audit  *memAudit
	server uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	cfg := containers.DefaultConfig()
	gw := &fakeGW{connected: true, answer: defaultAnswer}
	cs, err := containers.NewService(&containers.GatewayAgent{GW: gw, Codec: containers.ProtoCodec{}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := uuid.New()
	al := &memAudit{}
	s, err := New(Options{Service: cs, Servers: fakeServers{servers: map[uuid.UUID]sqlc.Server{server: {ID: server, Name: "web-1"}}},
		Audit: al, FreshMFAWindow: 5 * time.Minute, Log: quietLog(), Tickets: NewTicketStore(30*time.Second, 10, 2),
		SessionToken: func(context.Context) string { return "session-token" }})
	if err != nil {
		t.Fatal(err)
	}
	return &env{svc: s, gw: gw, audit: al, server: server}
}

func userCtx(role auth.Role, mfaAge time.Duration) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice", Role: role, MFA: true,
		MFAAt: time.Now().Add(-mfaAge)})
}

func TestPolicyCoversServices(t *testing.T) {
	p := Policy()
	for _, svc := range []string{"ContainerService", "ComposeService"} {
		sd := apiv1.File_zenitdeck_api_v1_containers_proto.Services().ByName(protoreflect.Name(svc))
		for i := 0; i < sd.Methods().Len(); i++ {
			proc := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(i).Name())
			if _, ok := p[proc]; !ok {
				t.Errorf("no policy for %s", proc)
			}
		}
	}
	if p[apiv1connect.ComposeServiceCreateStackProcedure].MinRole != auth.RoleAdmin ||
		p[apiv1connect.ContainerServiceListContainersProcedure].MinRole != auth.RoleReadonly ||
		p[apiv1connect.ContainerServiceStopContainerProcedure].MinRole != auth.RoleOperator {
		t.Fatal("unexpected roles")
	}
}

func TestContainerHandlers(t *testing.T) {
	tests := []struct {
		name       string
		offline    bool
		call       func(e *env, ctx context.Context) error
		wantCode   connect.Code // 0 = success
		wantOps    []string
		wantAudit  string // action of the last audit entry ("" = none)
		wantResult string
	}{
		{name: "list", call: func(e *env, ctx context.Context) error {
			r, err := e.svc.ListContainers(ctx, connect.NewRequest(&apiv1.ListContainersRequest{ServerId: e.server.String(), All: true}))
			if err == nil && (len(r.Msg.GetContainers()) != 1 || r.Msg.GetContainers()[0].GetName() != "web") {
				t.Fatalf("containers %v", r.Msg)
			}
			return err
		}, wantOps: []string{"list_containers"}},
		{name: "inspect redacts env", call: func(e *env, ctx context.Context) error {
			r, err := e.svc.InspectContainer(ctx, connect.NewRequest(&apiv1.InspectContainerRequest{ServerId: e.server.String(), ContainerId: "web"}))
			if err == nil && strings.Join(r.Msg.GetDetails().GetEnvKeys(), ",") != "HOME,PASSWORD" {
				t.Fatalf("env keys %v", r.Msg.GetDetails().GetEnvKeys())
			}
			return err
		}, wantOps: []string{"inspect_container"}},
		{name: "unknown server", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.ListImages(ctx, connect.NewRequest(&apiv1.ListContainerImagesRequest{ServerId: uuid.NewString()}))
			return err
		}, wantCode: connect.CodeNotFound},
		{name: "invalid server id", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.ListImages(ctx, connect.NewRequest(&apiv1.ListContainerImagesRequest{ServerId: "x"}))
			return err
		}, wantCode: connect.CodeInvalidArgument},
		{name: "runtime offline", offline: true, call: func(e *env, ctx context.Context) error {
			r, err := e.svc.GetRuntime(ctx, connect.NewRequest(&apiv1.GetContainerRuntimeRequest{ServerId: e.server.String()}))
			if err == nil && r.Msg.GetConnected() {
				t.Fatal("connected")
			}
			return err
		}},
		{name: "stop audited", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.StopContainer(ctx, connect.NewRequest(&apiv1.ContainerActionRequest{ServerId: e.server.String(), ContainerId: "web", TimeoutSeconds: 10}))
			return err
		}, wantOps: []string{"control"}, wantAudit: "container.stop", wantResult: audit.ResultOK},
		{name: "stop offline audited error", offline: true, call: func(e *env, ctx context.Context) error {
			_, err := e.svc.StopContainer(ctx, connect.NewRequest(&apiv1.ContainerActionRequest{ServerId: e.server.String(), ContainerId: "web"}))
			return err
		}, wantCode: connect.CodeUnavailable, wantOps: []string{"control"}, wantAudit: "container.stop", wantResult: audit.ResultError},
		{name: "invalid container never sent", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.StartContainer(ctx, connect.NewRequest(&apiv1.ContainerActionRequest{ServerId: e.server.String(), ContainerId: "x;reboot"}))
			return err
		}, wantCode: connect.CodeInvalidArgument, wantAudit: "container.start", wantResult: audit.ResultError},
		{name: "remove wrong confirm", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.RemoveContainer(ctx, connect.NewRequest(&apiv1.RemoveContainerRequest{ServerId: e.server.String(), ContainerId: "abc123abc123", ConfirmName: "db"}))
			return err
		}, wantCode: connect.CodeInvalidArgument, wantOps: []string{"inspect_container"}, wantAudit: "container.remove", wantResult: audit.ResultError},
		{name: "pull invalid ref", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.PullImage(ctx, connect.NewRequest(&apiv1.PullContainerImageRequest{ServerId: e.server.String(), Reference: "-x"}))
			return err
		}, wantCode: connect.CodeInvalidArgument, wantAudit: "container.image.pull", wantResult: audit.ResultError},
		{name: "pull", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.PullImage(ctx, connect.NewRequest(&apiv1.PullContainerImageRequest{ServerId: e.server.String(), Reference: "nginx:1.27"}))
			return err
		}, wantOps: []string{"pull_image"}, wantAudit: "container.image.pull", wantResult: audit.ResultOK},
		{name: "prune", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.PruneImages(ctx, connect.NewRequest(&apiv1.PruneContainerImagesRequest{ServerId: e.server.String(), All: true}))
			return err
		}, wantOps: []string{"prune_images"}, wantAudit: "container.image.prune", wantResult: audit.ResultOK},
		{name: "agent error", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.ListVolumes(ctx, connect.NewRequest(&apiv1.ListContainerVolumesRequest{ServerId: e.server.String()}))
			return err
		}, wantCode: connect.CodeFailedPrecondition, wantOps: []string{"list_volumes"}},
		{name: "image check without job engine", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.StartImageUpdateCheck(ctx, connect.NewRequest(&apiv1.StartImageUpdateCheckRequest{}))
			return err
		}, wantCode: connect.CodeUnavailable, wantAudit: "container.image_update_check", wantResult: audit.ResultError},
		{name: "stacks without library", call: func(e *env, ctx context.Context) error {
			_, err := e.svc.ListStacks(ctx, connect.NewRequest(&apiv1.ListComposeStacksRequest{}))
			return err
		}, wantCode: connect.CodeUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.gw.connected = !tc.offline
			err := tc.call(e, userCtx(auth.RoleOperator, time.Minute))
			if tc.wantCode == 0 && err != nil {
				t.Fatalf("err = %v", err)
			}
			if tc.wantCode != 0 && connect.CodeOf(err) != tc.wantCode {
				t.Fatalf("code = %v (%v), want %v", connect.CodeOf(err), err, tc.wantCode)
			}
			if got := strings.Join(e.gw.ops(), ","); got != strings.Join(tc.wantOps, ",") {
				t.Fatalf("ops = %q, want %q", got, strings.Join(tc.wantOps, ","))
			}
			last := e.audit.last()
			if last.Action != tc.wantAudit || (tc.wantAudit != "" && last.Result != tc.wantResult) {
				t.Fatalf("audit = %s/%s (%s), want %s/%s", last.Action, last.Result, last.Error, tc.wantAudit, tc.wantResult)
			}
			if tc.wantAudit != "" && last.Actor != "alice" {
				t.Fatalf("actor %q", last.Actor)
			}
		})
	}
}

func tokenCtx(role auth.Role, dangerous bool) context.Context {
	p := auth.Principal{UserID: uuid.New(), Username: "alice", Role: role, MFA: true}
	if dangerous {
		p.MFAAt = time.Now()
	}
	return auth.WithAPIToken(auth.WithPrincipal(context.Background(), p), auth.APITokenInfo{ID: uuid.New(), Dangerous: dangerous})
}

// TestRemoveContainerNeedsFreshMFA: removing a container is a dangerous
// action (SECURITY.md 4.6): typed name plus a fresh second factor.
func TestRemoveContainerNeedsFreshMFA(t *testing.T) {
	tests := []struct {
		name       string
		ctx        context.Context
		confirm    string
		wantCode   connect.Code
		wantOps    []string
		wantResult string
	}{
		{"fresh session", userCtx(auth.RoleOperator, time.Minute), "web", 0, []string{"inspect_container", "control"}, audit.ResultOK},
		{"stale session", userCtx(auth.RoleOperator, time.Hour), "web", connect.CodePermissionDenied, nil, audit.ResultDenied},
		{"session without mfa time", auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice", Role: auth.RoleOperator, MFA: true}),
			"web", connect.CodePermissionDenied, nil, audit.ResultDenied},
		{"plain api token", tokenCtx(auth.RoleOperator, false), "web", connect.CodePermissionDenied, nil, audit.ResultDenied},
		{"dangerous api token", tokenCtx(auth.RoleOperator, true), "web", 0, []string{"inspect_container", "control"}, audit.ResultOK},
		{"fresh but wrong name", userCtx(auth.RoleOperator, time.Minute), "db", connect.CodeInvalidArgument, []string{"inspect_container"}, audit.ResultError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			_, err := e.svc.RemoveContainer(tc.ctx, connect.NewRequest(&apiv1.RemoveContainerRequest{ServerId: e.server.String(), ContainerId: "abc123abc123", ConfirmName: tc.confirm, Force: true}))
			if tc.wantCode == 0 && err != nil {
				t.Fatalf("err = %v", err)
			}
			if tc.wantCode != 0 && connect.CodeOf(err) != tc.wantCode {
				t.Fatalf("code = %v (%v), want %v", connect.CodeOf(err), err, tc.wantCode)
			}
			if tc.wantCode == connect.CodePermissionDenied && !strings.Contains(err.Error(), "fresh second factor required") {
				t.Fatalf("message %v", err)
			}
			if got := strings.Join(e.gw.ops(), ","); got != strings.Join(tc.wantOps, ",") {
				t.Fatalf("ops = %q, want %q", got, strings.Join(tc.wantOps, ","))
			}
			if l := e.audit.last(); l.Action != "container.remove" || l.Result != tc.wantResult {
				t.Fatalf("audit = %s/%s", l.Action, l.Result)
			}
		})
	}
}

func TestStreamTickets(t *testing.T) {
	tests := []struct {
		name     string
		role     auth.Role
		mfaAge   time.Duration
		req      *apiv1.CreateContainerStreamTicketRequest
		wantCode connect.Code
		wantPath string
	}{
		{name: "logs operator", role: auth.RoleOperator, req: &apiv1.CreateContainerStreamTicketRequest{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, ContainerId: "web"}, wantPath: LogsPath},
		{name: "logs tail too large", role: auth.RoleOperator, req: &apiv1.CreateContainerStreamTicketRequest{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, ContainerId: "web", TailLines: 100000}, wantCode: connect.CodeInvalidArgument},
		{name: "exec operator denied", role: auth.RoleOperator, req: &apiv1.CreateContainerStreamTicketRequest{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC, ContainerId: "web"}, wantCode: connect.CodePermissionDenied},
		{name: "exec stale mfa", role: auth.RoleAdmin, mfaAge: time.Hour, req: &apiv1.CreateContainerStreamTicketRequest{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC, ContainerId: "web"}, wantCode: connect.CodePermissionDenied},
		{name: "exec admin", role: auth.RoleAdmin, req: &apiv1.CreateContainerStreamTicketRequest{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC, ContainerId: "web", Command: []string{"/bin/bash"}, User: "1000"}, wantPath: ExecPath},
		{name: "exec bad user", role: auth.RoleAdmin, req: &apiv1.CreateContainerStreamTicketRequest{Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_EXEC, ContainerId: "web", User: "root;id"}, wantCode: connect.CodeInvalidArgument},
		{name: "no kind", role: auth.RoleAdmin, req: &apiv1.CreateContainerStreamTicketRequest{ContainerId: "web"}, wantCode: connect.CodeInvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			tc.req.ServerId = e.server.String()
			ctx := userCtx(tc.role, tc.mfaAge)
			r, err := e.svc.CreateContainerStreamTicket(ctx, connect.NewRequest(tc.req))
			if tc.wantCode != 0 {
				if connect.CodeOf(err) != tc.wantCode {
					t.Fatalf("code = %v (%v)", connect.CodeOf(err), err)
				}
				if l := e.audit.last(); l.Action != "container.stream_ticket.create" || l.Result == audit.ResultOK {
					t.Fatalf("audit %+v", l)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.Msg.GetPath() != tc.wantPath || !strings.HasPrefix(r.Msg.GetTicket(), ticketPrefix) {
				t.Fatalf("resp %v", r.Msg)
			}
			p, _ := auth.PrincipalFrom(ctx)
			chk := RedeemCheck{SessionToken: "session-token", UserID: p.UserID, Path: tc.wantPath}
			// Wrong path: consumed and rejected.
			bad := chk
			bad.Path = "/ws/other"
			if _, err := e.svc.o.Tickets.Redeem(r.Msg.GetTicket(), bad); !errors.Is(err, ErrTicketMismatch) {
				t.Fatalf("redeem wrong path: %v", err)
			}
			if _, err := e.svc.o.Tickets.Redeem(r.Msg.GetTicket(), chk); !errors.Is(err, ErrTicketInvalid) {
				t.Fatalf("ticket must be single use: %v", err)
			}
		})
	}
}

func TestTicketStoreLimits(t *testing.T) {
	ts := NewTicketStore(time.Second, 10, 1)
	now := time.Now()
	ts.now = func() time.Time { return now }
	u := uuid.New()
	cl := StreamClaims{UserID: u, Kind: apiv1.ContainerStreamKind_CONTAINER_STREAM_KIND_LOGS, SessionHash: HashSession("t")}
	tk, _, err := ts.Issue(cl)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ts.Issue(cl); !errors.Is(err, ErrTooManyTickets) {
		t.Fatalf("per-user limit: %v", err)
	}
	now = now.Add(2 * time.Second)
	if _, err := ts.Redeem(tk, RedeemCheck{SessionToken: "t", UserID: u, Path: LogsPath}); !errors.Is(err, ErrTicketExpired) {
		t.Fatalf("expired: %v", err)
	}
	if _, err := ts.Redeem("garbage", RedeemCheck{}); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("garbage: %v", err)
	}
}
