package k8smonitorapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smonitor"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

var (
	cID = uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	t0  = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
)

type fakeMonitor struct {
	mu     sync.Mutex
	health map[uuid.UUID]k8smonitor.Health
	query  k8smonitor.MetricsQuery
	qerr   error
	filter k8smonitor.ProblemFilter
	subs   []chan k8smonitor.Health
}

func (f *fakeMonitor) Config() k8smonitor.Config { return k8smonitor.Defaults() }

func (f *fakeMonitor) Health(id uuid.UUID) (k8smonitor.Health, bool) {
	h, ok := f.health[id]
	return h, ok
}

func (f *fakeMonitor) Problems(_ uuid.UUID, flt k8smonitor.ProblemFilter) ([]k8smonitor.Problem, time.Time, bool) {
	f.filter = flt
	return []k8smonitor.Problem{{Kind: k8smonitor.KindNodeNotReady, Severity: "critical", Name: "n2", Since: t0}}, t0, true
}

func (f *fakeMonitor) QueryMetrics(_ context.Context, q k8smonitor.MetricsQuery) (k8smonitor.MetricsResult, error) {
	f.query = q
	if f.qerr != nil {
		return k8smonitor.MetricsResult{}, f.qerr
	}
	return k8smonitor.MetricsResult{Step: time.Minute, Series: []k8smonitor.Series{{Field: "cpu_cores", Object: "n1", Unit: "cores",
		Points: []k8smonitor.Point{{Time: t0, Value: 1.5}}}}}, nil
}

func (f *fakeMonitor) Subscribe(uuid.UUID) (<-chan k8smonitor.Health, func()) {
	ch := make(chan k8smonitor.Health, 1)
	f.mu.Lock()
	f.subs = append(f.subs, ch)
	f.mu.Unlock()
	return ch, func() {}
}

type fakeClusters struct{}

func (fakeClusters) GetK8sClusterMode(_ context.Context, id uuid.UUID) (sqlc.GetK8sClusterModeRow, error) {
	if id != cID {
		return sqlc.GetK8sClusterModeRow{}, pgx.ErrNoRows
	}
	return sqlc.GetK8sClusterModeRow{ID: id, Name: "prod"}, nil
}

func setup(t *testing.T) (*Service, *fakeMonitor) {
	t.Helper()
	fm := &fakeMonitor{health: map[uuid.UUID]k8smonitor.Health{cID: {ClusterID: cID, State: k8smonitor.StateCritical, NodesReady: 2,
		ProblemCounts: map[string]int{k8smonitor.KindNodeNotReady: 1}, ProblemsTotal: 1,
		Certificates: []k8smonitor.Certificate{{Source: "cluster-ca", NotAfter: t0, DaysLeft: 5}}}}}
	s, err := New(Deps{Monitor: fm, Clusters: fakeClusters{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return s, fm
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return connect.CodeUnknown
}

func TestPolicyCoversAllProcedures(t *testing.T) {
	pol := Policy()
	sd := apiv1.File_zenitdeck_api_v1_k8smonitoring_proto.Services().ByName("K8sMonitoringService")
	if sd == nil || sd.Methods().Len() != len(pol) {
		t.Fatalf("policy %d entries", len(pol))
	}
	for i := 0; i < sd.Methods().Len(); i++ {
		a, ok := pol["/"+string(sd.FullName())+"/"+string(sd.Methods().Get(i).Name())]
		if !ok || a.Public || a.AllowPending || a.MinRole != auth.RoleReadonly {
			t.Errorf("%s: %+v", sd.Methods().Get(i).Name(), a)
		}
	}
}

func TestGetClusterHealth(t *testing.T) {
	s, _ := setup(t)
	tests := []struct {
		name      string
		id        string
		wantCode  connect.Code
		wantState apiv1.K8SHealthState
	}{
		{name: "known", id: cID.String(), wantState: apiv1.K8SHealthState_K8S_HEALTH_STATE_CRITICAL},
		{name: "invalid id", id: "nope", wantCode: connect.CodeInvalidArgument},
		{name: "unknown cluster", id: uuid.NewString(), wantCode: connect.CodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := s.GetClusterHealth(context.Background(), connect.NewRequest(&apiv1.GetK8SClusterHealthRequest{ClusterId: tt.id}))
			if code(err) != tt.wantCode && (tt.wantCode != 0 || err != nil) {
				t.Fatalf("err = %v", err)
			}
			if tt.wantCode != 0 {
				return
			}
			h := res.Msg.GetHealth()
			if h.GetState() != tt.wantState || h.GetClusterName() != "prod" || h.GetNodesReady() != 2 ||
				len(h.GetProblemCounts()) != 1 || h.GetCertificates()[0].GetDaysLeft() != 5 {
				t.Fatalf("health = %+v", h)
			}
		})
	}
	// Never collected: unknown.
	s2, fm := setup(t)
	delete(fm.health, cID)
	res, err := s2.GetClusterHealth(context.Background(), connect.NewRequest(&apiv1.GetK8SClusterHealthRequest{ClusterId: cID.String()}))
	if err != nil || res.Msg.GetHealth().GetState() != apiv1.K8SHealthState_K8S_HEALTH_STATE_UNKNOWN {
		t.Fatalf("res = %+v %v", res, err)
	}
}

func TestListProblems(t *testing.T) {
	s, fm := setup(t)
	tests := []struct {
		name     string
		req      *apiv1.ListK8SProblemsRequest
		wantCode connect.Code
	}{
		{name: "ok", req: &apiv1.ListK8SProblemsRequest{ClusterId: cID.String(), MinSeverity: "warning", Kinds: []string{"node_not_ready"}}},
		{name: "bad severity", req: &apiv1.ListK8SProblemsRequest{ClusterId: cID.String(), MinSeverity: "fatal"}, wantCode: connect.CodeInvalidArgument},
		{name: "bad kind", req: &apiv1.ListK8SProblemsRequest{ClusterId: cID.String(), Kinds: []string{"x"}}, wantCode: connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := s.ListProblems(context.Background(), connect.NewRequest(tt.req))
			if tt.wantCode != 0 {
				if code(err) != tt.wantCode {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || len(res.Msg.GetProblems()) != 1 || !res.Msg.GetTruncated() || fm.filter.MinSeverity != "warning" {
				t.Fatalf("res = %+v %v", res, err)
			}
		})
	}
}

func TestQueryClusterMetrics(t *testing.T) {
	s, fm := setup(t)
	valid := func() *apiv1.QueryK8SClusterMetricsRequest {
		return &apiv1.QueryK8SClusterMetricsRequest{ClusterId: cID.String(), From: timestamppb.New(t0), To: timestamppb.New(t0.Add(time.Hour)),
			Scope: apiv1.K8SMetricScope_K8S_METRIC_SCOPE_NODE, StepSeconds: 120,
			Fields: []apiv1.K8SMetricField{apiv1.K8SMetricField_K8S_METRIC_FIELD_CPU_CORES}}
	}
	tests := []struct {
		name     string
		mod      func(r *apiv1.QueryK8SClusterMetricsRequest)
		qerr     error
		wantCode connect.Code
	}{
		{name: "ok", mod: func(*apiv1.QueryK8SClusterMetricsRequest) {}},
		{name: "no scope", mod: func(r *apiv1.QueryK8SClusterMetricsRequest) { r.Scope = 0 }, wantCode: connect.CodeInvalidArgument},
		{name: "no range", mod: func(r *apiv1.QueryK8SClusterMetricsRequest) { r.From = nil }, wantCode: connect.CodeInvalidArgument},
		{name: "bad field", mod: func(r *apiv1.QueryK8SClusterMetricsRequest) { r.Fields = []apiv1.K8SMetricField{99} }, wantCode: connect.CodeInvalidArgument},
		{name: "invalid query", mod: func(*apiv1.QueryK8SClusterMetricsRequest) {}, qerr: k8smonitor.ErrInvalidQuery, wantCode: connect.CodeInvalidArgument},
		{name: "db error", mod: func(*apiv1.QueryK8SClusterMetricsRequest) {}, qerr: errors.New("db"), wantCode: connect.CodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fm.qerr = tt.qerr
			r := valid()
			tt.mod(r)
			res, err := s.QueryClusterMetrics(context.Background(), connect.NewRequest(r))
			if tt.wantCode != 0 {
				if code(err) != tt.wantCode {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if fm.query.Scope != k8smonitor.ScopeNode || fm.query.Step != 2*time.Minute || fm.query.Fields[0] != "cpu_cores" {
				t.Fatalf("query = %+v", fm.query)
			}
			if res.Msg.GetStepSeconds() != 60 || res.Msg.GetSeries()[0].GetPoints()[0].GetValue() != 1.5 {
				t.Fatalf("res = %+v", res.Msg)
			}
		})
	}
}

func TestWatchClusterHealth(t *testing.T) {
	s, fm := setup(t)
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewK8SMonitoringServiceHandler(s))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := apiv1connect.NewK8SMonitoringServiceClient(srv.Client(), srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := client.WatchClusterHealth(ctx, connect.NewRequest(&apiv1.WatchK8SClusterHealthRequest{ClusterId: cID.String()}))
	if err != nil {
		t.Fatal(err)
	}
	if !stream.Receive() || stream.Msg().GetHealth().GetState() != apiv1.K8SHealthState_K8S_HEALTH_STATE_CRITICAL {
		t.Fatalf("first message: %v", stream.Err())
	}
	fm.mu.Lock()
	sub := fm.subs[0]
	fm.mu.Unlock()
	sub <- k8smonitor.Health{ClusterID: cID, State: k8smonitor.StateHealthy}
	if !stream.Receive() || stream.Msg().GetHealth().GetState() != apiv1.K8SHealthState_K8S_HEALTH_STATE_HEALTHY ||
		stream.Msg().GetHealth().GetClusterName() != "prod" {
		t.Fatalf("second message: %v", stream.Err())
	}
	_ = stream.Close()

	bad, err := client.WatchClusterHealth(ctx, connect.NewRequest(&apiv1.WatchK8SClusterHealthRequest{ClusterId: uuid.NewString()}))
	if err == nil {
		if bad.Receive() || code(bad.Err()) != connect.CodeNotFound {
			t.Fatalf("unknown cluster: %v", bad.Err())
		}
	}
}
