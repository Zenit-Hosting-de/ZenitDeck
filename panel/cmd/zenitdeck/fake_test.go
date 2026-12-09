package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

const (
	testToken   = "zdp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	serverID    = "0190c0de-0000-7000-8000-000000000001"
	kubeToken   = "zdk_kubetoken"
	fixedTime   = "2026-12-01T12:00:00Z"
	k8sIDValid  = "0190c0de-0000-7000-8000-0000000000c8"
	jobIDValid  = "0190c0de-0000-7000-8000-000000000011"
	alertValid  = "0190c0de-0000-7000-8000-000000000021"
	tokenValid  = "0190c0de-0000-7000-8000-000000000031"
	rolloutID   = "0190c0de-0000-7000-8000-000000000041"
	failedJobID = "0190c0de-0000-7000-8000-000000000012"
)

var t0, _ = time.Parse(time.RFC3339, fixedTime)

// recorder keeps the requests the fake panel received.
type recorder struct {
	mu    sync.Mutex
	calls []string
	reqs  map[string]any
}

func (r *recorder) add(proc string, msg any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, proc)
	if r.reqs == nil {
		r.reqs = map[string]any{}
	}
	r.reqs[proc] = msg
}

func (r *recorder) count(proc string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c == proc {
			n++
		}
	}
	return n
}

// authCheck rejects requests without the test token.
type authCheck struct{}

func (authCheck) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Header().Get("Authorization") != "Bearer "+testToken {
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
		}
		return next(ctx, req)
	}
}
func (authCheck) WrapStreamingClient(n connect.StreamingClientFunc) connect.StreamingClientFunc {
	return n
}
func (authCheck) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if conn.RequestHeader().Get("Authorization") != "Bearer "+testToken {
			return connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
		}
		return next(ctx, conn)
	}
}

type fakePanel struct {
	rec *recorder
	apiv1connect.UnimplementedAuthServiceHandler
}

func (f *fakePanel) Me(context.Context, *connect.Request[apiv1.MeRequest]) (*connect.Response[apiv1.MeResponse], error) {
	f.rec.add("Me", nil)
	return connect.NewResponse(&apiv1.MeResponse{User: &apiv1.User{Username: "alice", Role: apiv1.Role_ROLE_OPERATOR}}), nil
}

type fakeServers struct {
	rec *recorder
	apiv1connect.UnimplementedServerServiceHandler
}

func (f *fakeServers) ListServers(_ context.Context, r *connect.Request[apiv1.ListServersRequest]) (*connect.Response[apiv1.ListServersResponse], error) {
	f.rec.add("ListServers", r.Msg)
	return connect.NewResponse(&apiv1.ListServersResponse{Servers: []*apiv1.Server{{
		Id: serverID, Name: "web1", Status: apiv1.ServerStatus_SERVER_STATUS_ONLINE, AgentVersion: "1.2.3",
		Labels: map[string]string{"env": "prod"}, Inventory: &agentv1.Inventory{OsName: "Debian"},
	}}}), nil
}

func (f *fakeServers) GetServer(_ context.Context, r *connect.Request[apiv1.GetServerRequest]) (*connect.Response[apiv1.GetServerResponse], error) {
	f.rec.add("GetServer", r.Msg)
	if r.Msg.Id != serverID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}
	return connect.NewResponse(&apiv1.GetServerResponse{Server: &apiv1.Server{Id: serverID, Name: "web1",
		Inventory: &agentv1.Inventory{Hostname: "web1.example.org", Kernel: "6.1"}}}), nil
}

func (f *fakeServers) PingServer(_ context.Context, r *connect.Request[apiv1.PingServerRequest]) (*connect.Response[apiv1.PingServerResponse], error) {
	f.rec.add("PingServer", r.Msg)
	return connect.NewResponse(&apiv1.PingServerResponse{RoundTripMs: 7}), nil
}

type fakeUnits struct {
	rec *recorder
	apiv1connect.UnimplementedServiceUnitServiceHandler
}

func (f *fakeUnits) ListUnits(_ context.Context, r *connect.Request[apiv1.ListUnitsRequest]) (*connect.Response[apiv1.ListUnitsResponse], error) {
	f.rec.add("ListUnits", r.Msg)
	return connect.NewResponse(&apiv1.ListUnitsResponse{Units: []*agentv1.Unit{{Name: "nginx.service", LoadState: "loaded",
		ActiveState: "active", SubState: "running", Description: "nginx web server"}}}), nil
}

func (f *fakeUnits) ControlUnit(_ context.Context, r *connect.Request[apiv1.ControlUnitRequest]) (*connect.Response[apiv1.ControlUnitResponse], error) {
	f.rec.add("ControlUnit", r.Msg)
	return connect.NewResponse(&apiv1.ControlUnitResponse{Unit: &agentv1.Unit{Name: r.Msg.Unit, ActiveState: "active", SubState: "running"}}), nil
}

type fakeUpdates struct {
	rec *recorder
	apiv1connect.UnimplementedUpdateServiceHandler
}

func (f *fakeUpdates) ListUpdates(_ context.Context, r *connect.Request[apiv1.ListUpdatesRequest]) (*connect.Response[apiv1.ListUpdatesResponse], error) {
	f.rec.add("ListUpdates", r.Msg)
	return connect.NewResponse(&apiv1.ListUpdatesResponse{Servers: []*apiv1.ServerUpdates{{ServerId: serverID, ServerName: "web1",
		Connected: true, TotalCount: 3, SecurityCount: 1, RebootRequired: true,
		Updates: []*apiv1.PackageUpdate{{Name: "openssl", CurrentVersion: "3.0.1", NewVersion: "3.0.2", Security: true}}}}}), nil
}

func (f *fakeUpdates) InstallUpdates(_ context.Context, r *connect.Request[apiv1.InstallUpdatesRequest]) (*connect.Response[apiv1.InstallUpdatesResponse], error) {
	f.rec.add("InstallUpdates", r.Msg)
	return connect.NewResponse(&apiv1.InstallUpdatesResponse{JobId: jobIDValid}), nil
}

func (f *fakeUpdates) UpdateAgents(_ context.Context, r *connect.Request[apiv1.UpdateAgentsRequest]) (*connect.Response[apiv1.UpdateAgentsResponse], error) {
	f.rec.add("UpdateAgents", r.Msg)
	return connect.NewResponse(&apiv1.UpdateAgentsResponse{Version: "v1.3.0", Targets: []*apiv1.AgentUpdateTarget{
		{ServerId: serverID, ServerName: "web1", CurrentVersion: "1.2.3", JobId: jobIDValid},
		{ServerId: "x", ServerName: "web2", CurrentVersion: "v1.3.0", SkippedReason: "already at version v1.3.0"},
	}}), nil
}

func (f *fakeUpdates) GetJob(_ context.Context, r *connect.Request[apiv1.GetJobRequest]) (*connect.Response[apiv1.GetJobResponse], error) {
	f.rec.add("GetJob", r.Msg)
	return connect.NewResponse(&apiv1.GetJobResponse{Job: &apiv1.Job{Id: r.Msg.JobId, State: apiv1.JobState_JOB_STATE_RUNNING}}), nil
}

func (f *fakeUpdates) WatchJob(_ context.Context, r *connect.Request[apiv1.WatchJobRequest], s *connect.ServerStream[apiv1.JobEvent]) error {
	f.rec.add("WatchJob", r.Msg)
	final := apiv1.JobState_JOB_STATE_SUCCEEDED
	if r.Msg.JobId == failedJobID {
		final = apiv1.JobState_JOB_STATE_FAILED
	}
	if r.Msg.AfterSeq == 0 {
		_ = s.Send(&apiv1.JobEvent{JobId: r.Msg.JobId, Seq: 1, Time: timestamppb.New(t0), Kind: apiv1.JobEventKind_JOB_EVENT_KIND_PROGRESS, Message: "downloading", Percent: 40})
		// First stream ends early (like auth.max_stream_duration): the CLI reconnects.
		return connect.NewError(connect.CodeUnavailable, errors.New("stream ended"))
	}
	return s.Send(&apiv1.JobEvent{JobId: r.Msg.JobId, Seq: 2, Time: timestamppb.New(t0), Kind: apiv1.JobEventKind_JOB_EVENT_KIND_STATE, State: final})
}

type fakeClusters struct {
	rec *recorder
	apiv1connect.UnimplementedLogicalClusterServiceHandler
}

func (f *fakeClusters) ListClusters(context.Context, *connect.Request[apiv1.ListClustersRequest]) (*connect.Response[apiv1.ListClustersResponse], error) {
	f.rec.add("ListClusters", nil)
	return connect.NewResponse(&apiv1.ListClustersResponse{Clusters: []*apiv1.LogicalCluster{{Id: "c1", Name: "prod", Type: "generic", MemberCount: 3}}}), nil
}

type fakeRollouts struct {
	rec *recorder
	apiv1connect.UnimplementedRolloutServiceHandler
}

func (f *fakeRollouts) ListRollouts(_ context.Context, r *connect.Request[apiv1.ListRolloutsRequest]) (*connect.Response[apiv1.ListRolloutsResponse], error) {
	f.rec.add("ListRollouts", r.Msg)
	return connect.NewResponse(&apiv1.ListRolloutsResponse{Rollouts: []*apiv1.Rollout{{Id: rolloutID, Name: "patch-day",
		Status: apiv1.RolloutStatus_ROLLOUT_STATUS_RUNNING, TotalBatches: 3, CurrentBatch: 1}}}), nil
}

func (f *fakeRollouts) GetRollout(_ context.Context, r *connect.Request[apiv1.GetRolloutRequest]) (*connect.Response[apiv1.GetRolloutResponse], error) {
	f.rec.add("GetRollout", r.Msg)
	return connect.NewResponse(&apiv1.GetRolloutResponse{Rollout: &apiv1.Rollout{Id: rolloutID, Name: "patch-day",
		Status: apiv1.RolloutStatus_ROLLOUT_STATUS_PAUSED_ON_FAILURE, TotalBatches: 1,
		Batches: []*apiv1.RolloutBatch{{Steps: []*apiv1.RolloutStep{{ServerName: "web1",
			Status: apiv1.RolloutStepStatus_ROLLOUT_STEP_STATUS_FAILED, Error: "dpkg lock"}}}}}}), nil
}

type fakeAlerts struct {
	rec *recorder
	apiv1connect.UnimplementedAlertServiceHandler
}

func (f *fakeAlerts) ListAlerts(_ context.Context, r *connect.Request[apiv1.ListAlertsRequest]) (*connect.Response[apiv1.ListAlertsResponse], error) {
	f.rec.add("ListAlerts", r.Msg)
	return connect.NewResponse(&apiv1.ListAlertsResponse{Alerts: []*apiv1.Alert{{Id: alertValid, RuleName: "disk full",
		ServerName: "web1", State: apiv1.AlertState_ALERT_STATE_FIRING, Severity: apiv1.AlertSeverity_ALERT_SEVERITY_CRITICAL}}}), nil
}

func (f *fakeAlerts) AcknowledgeAlert(_ context.Context, r *connect.Request[apiv1.AcknowledgeAlertRequest]) (*connect.Response[apiv1.AcknowledgeAlertResponse], error) {
	f.rec.add("AcknowledgeAlert", r.Msg)
	return connect.NewResponse(&apiv1.AcknowledgeAlertResponse{Alert: &apiv1.Alert{Id: r.Msg.AlertId}}), nil
}

type fakeK8s struct {
	rec *recorder
	apiv1connect.UnimplementedKubernetesServiceHandler
}

func (f *fakeK8s) ListClusters(context.Context, *connect.Request[apiv1.ListK8SClustersRequest]) (*connect.Response[apiv1.ListK8SClustersResponse], error) {
	f.rec.add("ListK8sClusters", nil)
	return connect.NewResponse(&apiv1.ListK8SClustersResponse{Clusters: []*apiv1.K8SCluster{{Id: k8sIDValid, Name: "kube1",
		Status: apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_ONLINE, Distribution: "k3s", NodeCount: 3, ReadyNodeCount: 3}}}), nil
}

func (f *fakeK8s) GetCluster(_ context.Context, r *connect.Request[apiv1.GetK8SClusterRequest]) (*connect.Response[apiv1.GetK8SClusterResponse], error) {
	f.rec.add("GetK8sCluster", r.Msg)
	return connect.NewResponse(&apiv1.GetK8SClusterResponse{Cluster: &apiv1.K8SCluster{Id: r.Msg.Id, Name: "kube1"}}), nil
}

func (f *fakeK8s) CreateKubeconfig(_ context.Context, r *connect.Request[apiv1.CreateKubeconfigRequest]) (*connect.Response[apiv1.CreateKubeconfigResponse], error) {
	f.rec.add("CreateKubeconfig", r.Msg)
	kc := `apiVersion: v1
kind: Config
clusters:
- name: zenitdeck-kube1
  cluster:
    server: https://deck.example.org/k8s/clusters/` + r.Msg.ClusterId + `
users:
- name: zenitdeck-kube1-alice
  user:
    token: ` + kubeToken + `
contexts:
- name: zenitdeck-kube1
  context:
    cluster: zenitdeck-kube1
    user: zenitdeck-kube1-alice
current-context: zenitdeck-kube1
`
	return connect.NewResponse(&apiv1.CreateKubeconfigResponse{Kubeconfig: kc, Token: &apiv1.KubeconfigToken{
		ExpiresAt: timestamppb.New(t0.Add(time.Duration(r.Msg.TtlSeconds) * time.Second))}}), nil
}

type fakeTokens struct {
	rec *recorder
	apiv1connect.UnimplementedAPITokenServiceHandler
}

func (f *fakeTokens) ListTokens(_ context.Context, r *connect.Request[apiv1.ListAPITokensRequest]) (*connect.Response[apiv1.ListAPITokensResponse], error) {
	f.rec.add("ListTokens", r.Msg)
	return connect.NewResponse(&apiv1.ListAPITokensResponse{Tokens: []*apiv1.APIToken{{Id: tokenValid, Name: "ci", Username: "alice",
		Role: apiv1.Role_ROLE_READONLY, Prefix: "zdp_AbCdEf", ExpiresAt: timestamppb.New(t0.Add(time.Hour))}}}), nil
}

func (f *fakeTokens) CreateToken(_ context.Context, r *connect.Request[apiv1.CreateAPITokenRequest]) (*connect.Response[apiv1.CreateAPITokenResponse], error) {
	f.rec.add("CreateToken", r.Msg)
	return connect.NewResponse(&apiv1.CreateAPITokenResponse{Secret: "zdp_newsecret", Token: &apiv1.APIToken{Id: tokenValid, Name: r.Msg.Name, Role: r.Msg.Role}}), nil
}

func (f *fakeTokens) RevokeToken(_ context.Context, r *connect.Request[apiv1.RevokeAPITokenRequest]) (*connect.Response[apiv1.RevokeAPITokenResponse], error) {
	f.rec.add("RevokeToken", r.Msg)
	if r.Msg.Id != tokenValid {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("api token not found"))
	}
	return connect.NewResponse(&apiv1.RevokeAPITokenResponse{}), nil
}

// newFakePanel starts a TLS Connect server with the fake handlers.
func newFakePanel(t *testing.T) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	opts := connect.WithInterceptors(authCheck{})
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewAuthServiceHandler(&fakePanel{rec: rec}, opts))
	mux.Handle(apiv1connect.NewServerServiceHandler(&fakeServers{rec: rec}, opts))
	mux.Handle(apiv1connect.NewServiceUnitServiceHandler(&fakeUnits{rec: rec}, opts))
	mux.Handle(apiv1connect.NewUpdateServiceHandler(&fakeUpdates{rec: rec}, opts))
	mux.Handle(apiv1connect.NewLogicalClusterServiceHandler(&fakeClusters{rec: rec}, opts))
	mux.Handle(apiv1connect.NewRolloutServiceHandler(&fakeRollouts{rec: rec}, opts))
	mux.Handle(apiv1connect.NewAlertServiceHandler(&fakeAlerts{rec: rec}, opts))
	mux.Handle(apiv1connect.NewKubernetesServiceHandler(&fakeK8s{rec: rec}, opts))
	mux.Handle(apiv1connect.NewAPITokenServiceHandler(&fakeTokens{rec: rec}, opts))
	mux.Handle(apiv1connect.NewPlaybookServiceHandler(&fakePlaybooks{rec: rec}, opts))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	watchRetryDelay = time.Millisecond
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, rec
}
