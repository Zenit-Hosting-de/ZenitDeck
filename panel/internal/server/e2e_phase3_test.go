package server_test

// Feature checks of the end-to-end test (TestEndToEndRealAgent) for Phase 3:
// containers (runtime detection and listing through a fake Docker Engine API
// on a unix socket, engine events -> restart-loop alert), API tokens (bearer
// authentication, role limits, denied ticket procedures, revocation),
// playbooks (built-in library), gameservers and backups (fail-closed agent
// policy, panel-side checks) and cluster type plugins (status of a
// non-plugin cluster).

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// e2eContainerID is the container of the fake engine.
const e2eContainerID = "4f2a9c0d1e3b4a5c6d7e8f901a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d"

// fakeEngine is a minimal Docker Engine API on a unix socket: /version,
// /info, /containers/json and /events. The event stream reports
// restartLoopEvents "die" events of the container once release is called.
type fakeEngine struct {
	socket  string
	release func()
	ready   chan struct{}
}

// restartLoopEvents matches alerts.container_restart_loop.threshold (default).
const restartLoopEvents = 5

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	// Unix socket paths are short (108 bytes): not below t.TempDir().
	dir, err := os.MkdirTemp("", "zde")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	var once sync.Once
	f := &fakeEngine{socket: sock, ready: ready, release: func() { once.Do(func() { close(ready) }) }}
	mux := http.NewServeMux()
	reply := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	mux.HandleFunc("GET /version", reply(map[string]any{
		"Version": "27.3.1", "ApiVersion": "1.47", "Os": "linux", "Arch": "amd64",
		"Components": []map[string]string{{"Name": "Engine", "Version": "27.3.1"}},
	}))
	mux.HandleFunc("GET /info", reply(map[string]any{
		"Containers": 1, "ContainersRunning": 1, "Images": 1, "Driver": "overlay2", "SecurityOptions": []string{"name=seccomp"},
	}))
	mux.HandleFunc("GET /containers/json", reply([]map[string]any{{
		"Id": e2eContainerID, "Names": []string{"/e2e-web"}, "Image": "nginx:1.27", "ImageID": "sha256:" + e2eContainerID,
		"Command": "nginx -g 'daemon off;'", "Created": time.Now().Add(-time.Hour).Unix(), "State": "running", "Status": "Up 1 hour",
		"Labels": map[string]string{"com.docker.compose.project": "e2e", "com.docker.compose.service": "web"},
	}}))
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		enc := json.NewEncoder(w)
		for i := 0; i < restartLoopEvents; i++ {
			_ = enc.Encode(map[string]any{
				"Type": "container", "Action": "die",
				"Actor": map[string]any{"ID": e2eContainerID, "Attributes": map[string]string{
					"name": "e2e-web", "image": "nginx:1.27", "exitCode": "1", "com.docker.compose.project": "e2e",
				}},
			})
		}
		if fl != nil {
			fl.Flush()
		}
		// Keep the stream open like the engine does.
		<-r.Context().Done()
	})
	srv := httptest.NewUnstartedServer(mux)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return f
}

// writeFakeCompose writes a "docker compose" stand-in that answers
// "version --short".
func writeFakeCompose(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "fake-compose")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho 2.29.7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// bearerTransport adds an API token to every request (no cookies).
type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (b *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

// checkContainers covers ContainerService against the fake engine and the
// restart-loop alert fed by the agent's engine event watcher.
func checkContainers(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, serverID string, engine *fakeEngine) {
	t.Helper()
	cs := apiv1connect.NewContainerServiceClient(viewer, base)
	rt, err := cs.GetRuntime(ctx, connect.NewRequest(&apiv1.GetContainerRuntimeRequest{ServerId: serverID}))
	if err != nil {
		t.Fatalf("container runtime: %v", err)
	}
	if r := rt.Msg.GetRuntime(); !rt.Msg.GetConnected() || r.GetKind() != "docker" || r.GetVersion() != "27.3.1" ||
		!r.GetComposeAvailable() || r.GetComposeVersion() != "2.29.7" {
		t.Fatalf("container runtime: %v", rt.Msg)
	}
	list, err := cs.ListContainers(ctx, connect.NewRequest(&apiv1.ListContainersRequest{ServerId: serverID, All: true}))
	if err != nil {
		t.Fatalf("list containers: %v", err)
	}
	if c := list.Msg.GetContainers(); len(c) != 1 || c[0].GetName() != "e2e-web" || c[0].GetComposeProject() != "e2e" || c[0].GetState() != "running" {
		t.Fatalf("containers: %v", list.Msg)
	}
	_, err = cs.RestartContainer(ctx, connect.NewRequest(&apiv1.ContainerActionRequest{ServerId: serverID, ContainerId: e2eContainerID}))
	wantCode(t, "restart container as readonly", err, connect.CodePermissionDenied)
	_, err = cs.ListContainers(ctx, connect.NewRequest(&apiv1.ListContainersRequest{ServerId: "not-a-uuid"}))
	wantCode(t, "list containers with an invalid server id", err, connect.CodeInvalidArgument)

	// Restart loop: an agent_event rule on the synthetic event kind.
	rule, err := apiv1connect.NewAlertServiceClient(admin, base).CreateRule(ctx, connect.NewRequest(&apiv1.CreateAlertRuleRequest{Rule: &apiv1.AlertRule{
		Name:      "e2e container restart loop",
		Scope:     &apiv1.AlertScope{Selector: &apiv1.AlertScope_ServerIds{ServerIds: &apiv1.AlertServerIDs{Ids: []string{serverID}}}},
		Condition: &apiv1.AlertCondition{Kind: &apiv1.AlertCondition_AgentEvent{AgentEvent: &apiv1.AlertAgentEvent{Kind: "container_restart_loop"}}},
		Severity:  apiv1.AlertSeverity_ALERT_SEVERITY_WARNING,
		Enabled:   true,
	}}))
	if err != nil {
		t.Fatalf("create restart loop rule: %v", err)
	}
	// The evaluator matches events against the rules of its last tick
	// (alerts.evaluation_interval = 1s in this test): let it load the rule
	// before the engine reports the restarts.
	time.Sleep(3 * time.Second)
	engine.release()
	waitAlertState(t, ctx, viewer, base, rule.Msg.GetRule().GetId(), serverID, apiv1.AlertState_ALERT_STATE_FIRING)
}

// checkAPITokens covers APITokenService and bearer authentication: a
// read-only token reads, cannot write, cannot create tickets and stops
// working when revoked.
func checkAPITokens(t *testing.T, ctx context.Context, admin *apiClient, base, serverID string) {
	t.Helper()
	tokens := apiv1connect.NewAPITokenServiceClient(admin.http, base)
	created, err := tokens.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{
		Name: "e2e-cli", Role: apiv1.Role_ROLE_READONLY, ExpiresAt: timestampIn(time.Hour),
	}))
	if err != nil {
		t.Fatalf("create api token: %v", err)
	}
	if created.Msg.GetSecret() == "" || created.Msg.GetToken().GetRole() != apiv1.Role_ROLE_READONLY {
		t.Fatalf("created token: %v", created.Msg.GetToken())
	}
	tr, ok := admin.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport %T", admin.http.Transport)
	}
	bearer := &http.Client{Transport: &bearerTransport{base: tr.Clone(), token: created.Msg.GetSecret()}, Timeout: 30 * time.Second}

	srv := apiv1connect.NewServerServiceClient(bearer, base)
	got, err := srv.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: serverID}))
	if err != nil || got.Msg.GetServer().GetId() != serverID {
		t.Fatalf("get server with api token: %v %v", got, err)
	}
	_, err = srv.CreateEnrollToken(ctx, connect.NewRequest(&apiv1.CreateEnrollTokenRequest{Name: "e2e-token-write"}))
	wantCode(t, "write with a read-only api token", err, connect.CodePermissionDenied)
	_, err = apiv1connect.NewContainerServiceClient(bearer, base).CreateContainerStreamTicket(ctx,
		connect.NewRequest(&apiv1.CreateContainerStreamTicketRequest{ServerId: serverID, ContainerId: e2eContainerID}))
	wantCode(t, "stream ticket with an api token", err, connect.CodePermissionDenied)
	_, err = apiv1connect.NewAPITokenServiceClient(bearer, base).CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{
		Name: "e2e-dangerous", Dangerous: true,
	}))
	wantCode(t, "dangerous token created with an api token", err, connect.CodePermissionDenied)

	// Dangerous actions (SECURITY.md 4.6) need a fresh second factor, which
	// an operator token without the dangerous flag never has.
	opToken, err := tokens.CreateToken(ctx, connect.NewRequest(&apiv1.CreateAPITokenRequest{
		Name: "e2e-operator", Role: apiv1.Role_ROLE_OPERATOR, ExpiresAt: timestampIn(time.Hour),
	}))
	if err != nil {
		t.Fatalf("create operator api token: %v", err)
	}
	opBearer := &http.Client{Transport: &bearerTransport{base: tr.Clone(), token: opToken.Msg.GetSecret()}, Timeout: 30 * time.Second}
	_, err = apiv1connect.NewGameserverServiceClient(opBearer, base).DeleteInstance(ctx, connect.NewRequest(&apiv1.DeleteGameserverInstanceRequest{
		Id: uuid.NewString(), ConfirmName: "mc1", RemoveData: true,
	}))
	wantCode(t, "delete gameserver with a non-dangerous api token", err, connect.CodePermissionDenied)
	if err != nil && !strings.Contains(err.Error(), "fresh second factor required") {
		t.Fatalf("delete gameserver with a non-dangerous api token: %v", err)
	}
	if _, err := tokens.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: opToken.Msg.GetToken().GetId()})); err != nil {
		t.Fatalf("revoke operator api token: %v", err)
	}

	bad := &http.Client{Transport: &bearerTransport{base: tr.Clone(), token: "zdp_" + "invalid"}, Timeout: 30 * time.Second}
	_, err = apiv1connect.NewServerServiceClient(bad, base).GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: serverID}))
	wantCode(t, "invalid api token", err, connect.CodeUnauthenticated)

	if _, err := tokens.RevokeToken(ctx, connect.NewRequest(&apiv1.RevokeAPITokenRequest{Id: created.Msg.GetToken().GetId()})); err != nil {
		t.Fatalf("revoke api token: %v", err)
	}
	_, err = srv.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: serverID}))
	wantCode(t, "revoked api token", err, connect.CodeUnauthenticated)
}

// checkPhase3Services covers the playbook library, gameservers and backups
// (agent policy off: fail-closed) and cluster plugins.
func checkPhase3Services(t *testing.T, ctx context.Context, viewer, admin *http.Client, base, serverID string) {
	t.Helper()
	pbs, err := apiv1connect.NewPlaybookServiceClient(viewer, base).ListPlaybooks(ctx, connect.NewRequest(&apiv1.ListPlaybooksRequest{}))
	if err != nil || len(pbs.Msg.GetPlaybooks()) == 0 || pbs.Msg.GetSchemaJson() == "" {
		t.Fatalf("list playbooks: %v %v", pbs, err)
	}
	runs, err := apiv1connect.NewPlaybookServiceClient(viewer, base).ListRuns(ctx, connect.NewRequest(&apiv1.ListPlaybookRunsRequest{}))
	if err != nil || len(runs.Msg.GetRuns()) != 0 {
		t.Fatalf("list playbook runs: %v %v", runs, err)
	}

	gs := apiv1connect.NewGameserverServiceClient(viewer, base)
	if _, err := gs.ListTemplates(ctx, connect.NewRequest(&apiv1.ListGameserverTemplatesRequest{})); err != nil {
		t.Fatalf("list gameserver templates: %v", err)
	}
	inst, err := gs.ListInstances(ctx, connect.NewRequest(&apiv1.ListGameserverInstancesRequest{ServerId: serverID}))
	if err != nil || len(inst.Msg.GetInstances()) != 0 {
		t.Fatalf("list gameserver instances: %v %v", inst, err)
	}

	// Backup targets carry credentials: operators and admins only.
	bk := apiv1connect.NewBackupServiceClient(viewer, base)
	_, err = bk.ListTargets(ctx, connect.NewRequest(&apiv1.ListBackupTargetsRequest{}))
	wantCode(t, "list backup targets as readonly", err, connect.CodePermissionDenied)
	targets, err := apiv1connect.NewBackupServiceClient(admin, base).ListTargets(ctx, connect.NewRequest(&apiv1.ListBackupTargetsRequest{}))
	if err != nil || len(targets.Msg.GetTargets()) != 0 {
		t.Fatalf("list backup targets: %v %v", targets, err)
	}
	_, err = bk.CreateTarget(ctx, connect.NewRequest(&apiv1.CreateBackupTargetRequest{Name: "e2e", Endpoint: "https://s3.example.org", Bucket: "b"}))
	wantCode(t, "create backup target as readonly", err, connect.CodePermissionDenied)
	_, err = apiv1connect.NewBackupServiceClient(admin, base).CreateTarget(ctx, connect.NewRequest(&apiv1.CreateBackupTargetRequest{
		Name: "e2e", Endpoint: "ftp://s3.example.org", Bucket: "b",
	}))
	wantCode(t, "backup target with an invalid endpoint", err, connect.CodeInvalidArgument)

	clusters, err := apiv1connect.NewLogicalClusterServiceClient(viewer, base).ListClusters(ctx, connect.NewRequest(&apiv1.ListClustersRequest{}))
	if err != nil || len(clusters.Msg.GetClusters()) == 0 {
		t.Fatalf("list clusters: %v %v", clusters, err)
	}
	cp := apiv1connect.NewClusterPluginServiceClient(viewer, base)
	_, err = cp.GetPluginStatus(ctx, connect.NewRequest(&apiv1.GetPluginStatusRequest{ClusterId: clusters.Msg.GetClusters()[0].GetId()}))
	wantCode(t, "plugin status of a generic cluster", err, connect.CodeFailedPrecondition)
	_, err = cp.GetPluginStatus(ctx, connect.NewRequest(&apiv1.GetPluginStatusRequest{ClusterId: "00000000-0000-4000-8000-000000000001"}))
	wantCode(t, "plugin status of an unknown cluster", err, connect.CodeNotFound)
	checkPluginPlans(ctx, t, cp, apiv1connect.NewClusterPluginServiceClient(admin, base), clusters.Msg.GetClusters()[0].GetId(), serverID)
}

// checkPluginPlans checks that membership plans are wired (never
// Unimplemented): operator access, the real server table behind DBMembers and
// the plugin check of the planner. Nothing is executed (generic cluster).
func checkPluginPlans(ctx context.Context, t *testing.T, viewer, admin apiv1connect.ClusterPluginServiceClient, clusterID, serverID string) {
	t.Helper()
	join := func(server string) *apiv1.PlanPluginMembersRequest {
		return &apiv1.PlanPluginMembersRequest{ClusterId: clusterID, Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN,
			Members: []*apiv1.PluginPlanMember{{ServerId: server}}}
	}
	_, err := viewer.PlanMembers(ctx, connect.NewRequest(join(serverID)))
	wantCode(t, "plan members as readonly", err, connect.CodePermissionDenied)
	_, err = viewer.ExecutePlan(ctx, connect.NewRequest(&apiv1.ExecutePluginPlanRequest{ClusterId: clusterID,
		Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_JOIN, Members: join(serverID).GetMembers()}))
	wantCode(t, "execute plan as readonly", err, connect.CodePermissionDenied)
	_, err = admin.PlanMembers(ctx, connect.NewRequest(join("00000000-0000-4000-8000-0000000000ff")))
	wantCode(t, "plan the join of an unknown server", err, connect.CodeNotFound)
	_, err = admin.PlanMembers(ctx, connect.NewRequest(join(serverID)))
	wantCode(t, "plan members of a generic cluster", err, connect.CodeFailedPrecondition)
	_, err = admin.ExecutePlan(ctx, connect.NewRequest(&apiv1.ExecutePluginPlanRequest{ClusterId: clusterID,
		Operation: apiv1.PluginMemberOperation_PLUGIN_MEMBER_OPERATION_REMOVE, Members: join(serverID).GetMembers()}))
	wantCode(t, "execute a plan on a generic cluster", err, connect.CodeFailedPrecondition)
}

// phase3Capabilities checks the capabilities reported for the e2e agent
// policy (containers on; gameservers, backups and cluster tools off).
func phase3Capabilities(c interface {
	GetContainers() bool
	GetGameservers() bool
	GetBackups() bool
	GetClustertools() bool
},
) error {
	if !c.GetContainers() || c.GetGameservers() || c.GetBackups() || c.GetClustertools() {
		return fmt.Errorf("phase 3 capabilities do not reflect the local policy: containers=%v gameservers=%v backups=%v clustertools=%v",
			c.GetContainers(), c.GetGameservers(), c.GetBackups(), c.GetClustertools())
	}
	return nil
}
