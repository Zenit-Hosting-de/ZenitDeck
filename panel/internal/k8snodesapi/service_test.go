package k8snodesapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/nodes"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

var (
	clusterID = uuid.MustParse("cccccccc-cccc-cccc-cccc-cccccccccccc")
	userID    = uuid.MustParse("dddddddd-dddd-dddd-dddd-dddddddddddd")
)

type fakeNodes struct {
	err       error
	lastActor nodes.Actor
	lastCord  *bool
	labels    nodes.LabelChange
	taints    []corev1.Taint
}

func (f *fakeNodes) Config() nodes.Config { return nodes.DefaultConfig() }

func (f *fakeNodes) ListNodesForUser(_ context.Context, _ uuid.UUID, a nodes.Actor) (nodes.List, error) {
	f.lastActor = a
	return nodes.List{Cluster: nodes.Cluster{ID: clusterID, Readonly: true}, Nodes: []nodes.NodeView{{Name: "n1", Ready: true,
		Taints: []nodes.Taint{{Key: "node.kubernetes.io/unschedulable", Effect: "NoSchedule", Protected: true}},
		Server: &nodes.LinkedServer{ServerID: userID, ServerName: "srv", HasMetrics: true, CPUPercent: 12}}}}, f.err
}

func (f *fakeNodes) GetNodeForUser(_ context.Context, _ uuid.UUID, a nodes.Actor, name string) (nodes.Detail, error) {
	f.lastActor = a
	return nodes.Detail{Node: nodes.NodeView{Name: name}, Pods: []nodes.PodView{{Namespace: "a", Name: "p", Restarts: 3}}}, f.err
}

func (f *fakeNodes) SetSchedulable(_ context.Context, _ uuid.UUID, a nodes.Actor, name string, u bool) (nodes.NodeView, error) {
	f.lastActor, f.lastCord = a, &u
	return nodes.NodeView{Name: name, Unschedulable: u}, f.err
}

func (f *fakeNodes) SetLabels(_ context.Context, _ uuid.UUID, a nodes.Actor, name string, ch nodes.LabelChange) (nodes.NodeView, error) {
	f.lastActor, f.labels = a, ch
	return nodes.NodeView{Name: name}, f.err
}

func (f *fakeNodes) SetTaints(_ context.Context, _ uuid.UUID, a nodes.Actor, name string, d []corev1.Taint) (nodes.NodeView, error) {
	f.lastActor, f.taints = a, d
	return nodes.NodeView{Name: name}, f.err
}

type fakeDrains struct {
	err     error
	payload *nodes.DrainPayload
	by      uuid.UUID
}

func (f *fakeDrains) Enqueue(_ context.Context, _ sqlc.DBTX, p nodes.DrainPayload, by uuid.UUID) (jobs.Record, error) {
	if f.err != nil {
		return jobs.Record{}, f.err
	}
	f.payload, f.by = &p, by
	return jobs.Record{ID: uuid.MustParse("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")}, nil
}

type fakeTx struct{}

func (fakeTx) InTx(_ context.Context, fn func(pgx.Tx) error) error { return fn(nil) }

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (f *fakeAudit) Write(_ context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return nil
}

func (f *fakeAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return f.Write(ctx, e)
}

func (f *fakeAudit) last(t *testing.T) audit.Entry {
	t.Helper()
	if len(f.entries) == 0 {
		t.Fatal("no audit entry")
	}
	return f.entries[len(f.entries)-1]
}

func setup(t *testing.T) (*Service, *fakeNodes, *fakeDrains, *fakeAudit, context.Context) {
	t.Helper()
	fn, fd, fa := &fakeNodes{}, &fakeDrains{}, &fakeAudit{}
	s, err := New(Deps{Nodes: fn, Drains: fd, Tx: fakeTx{}, Audit: fa, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator})
	return s, fn, fd, fa, ctx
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
	sd := apiv1.File_zenitdeck_api_v1_k8snodes_proto.Services().ByName("K8sNodeService")
	if sd == nil {
		t.Fatal("service descriptor missing")
	}
	if sd.Methods().Len() != len(pol) {
		t.Errorf("policy %d entries, service %d methods", len(pol), sd.Methods().Len())
	}
	for i := 0; i < sd.Methods().Len(); i++ {
		name := string(sd.Methods().Get(i).Name())
		a, ok := pol["/"+string(sd.FullName())+"/"+name]
		if !ok {
			t.Errorf("no policy for %s", name)
			continue
		}
		want := auth.RoleOperator
		if strings.HasPrefix(name, "List") || strings.HasPrefix(name, "Get") {
			want = auth.RoleReadonly
		}
		if a.Public || a.AllowPending || a.MinRole != want {
			t.Errorf("%s: %+v, want min role %v", name, a, want)
		}
	}
}

func TestCordonAndErrors(t *testing.T) {
	tests := []struct {
		name       string
		clusterID  string
		err        error
		wantCode   connect.Code
		wantResult string
	}{
		{name: "ok", clusterID: clusterID.String(), wantResult: audit.ResultOK},
		{name: "invalid cluster id", clusterID: "x", wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultDenied},
		{name: "readonly cluster", clusterID: clusterID.String(), err: nodes.ErrReadonly, wantCode: connect.CodeFailedPrecondition, wantResult: audit.ResultDenied},
		{name: "offline", clusterID: clusterID.String(), err: nodes.ErrClusterOffline, wantCode: connect.CodeUnavailable, wantResult: audit.ResultError},
		{name: "rbac", clusterID: clusterID.String(), err: nodes.ErrForbidden, wantCode: connect.CodePermissionDenied, wantResult: audit.ResultDenied},
		{name: "unknown node", clusterID: clusterID.String(), err: nodes.ErrNodeNotFound, wantCode: connect.CodeNotFound, wantResult: audit.ResultDenied},
		{name: "conflict", clusterID: clusterID.String(), err: nodes.ErrConflict, wantCode: connect.CodeAborted, wantResult: audit.ResultDenied},
		{name: "internal", clusterID: clusterID.String(), err: errors.New("boom"), wantCode: connect.CodeInternal, wantResult: audit.ResultError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, fn, _, fa, ctx := setup(t)
			fn.err = tt.err
			res, err := s.CordonNode(ctx, connect.NewRequest(&apiv1.CordonK8SNodeRequest{ClusterId: tt.clusterID, Name: "n1"}))
			if tt.wantCode == 0 {
				if err != nil {
					t.Fatal(err)
				}
				if !res.Msg.GetNode().GetUnschedulable() || fn.lastActor != (nodes.Actor{Username: "alice", Role: "operator"}) {
					t.Fatalf("node %+v actor %+v", res.Msg.GetNode(), fn.lastActor)
				}
			} else if code(err) != tt.wantCode {
				t.Fatalf("code = %v (%v), want %v", code(err), err, tt.wantCode)
			}
			e := fa.last(t)
			if e.Action != nodes.ActionCordon || e.Result != tt.wantResult || e.Actor != "alice" || e.TargetKind != nodes.TargetNode ||
				e.TargetID != tt.clusterID+"/n1" || !e.ActorUserID.Valid {
				t.Fatalf("audit = %+v", e)
			}
		})
	}
	s, fn, _, fa, ctx := setup(t)
	if _, err := s.UncordonNode(ctx, connect.NewRequest(&apiv1.UncordonK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1"})); err != nil {
		t.Fatal(err)
	}
	if *fn.lastCord || fa.last(t).Action != nodes.ActionUncordon {
		t.Fatal("uncordon not applied")
	}
}

func TestDrainNode(t *testing.T) {
	tests := []struct {
		name       string
		req        *apiv1.DrainK8SNodeRequest
		enqErr     error
		wantCode   connect.Code
		wantResult string
		wantGrace  int
	}{
		{name: "ok", req: &apiv1.DrainK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1", ConfirmName: "n1", DeleteEmptydirData: true},
			wantResult: audit.ResultOK, wantGrace: -1},
		{name: "explicit grace", req: &apiv1.DrainK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1", ConfirmName: "n1", GracePeriodSeconds: 30},
			wantResult: audit.ResultOK, wantGrace: 30},
		{name: "confirm mismatch", req: &apiv1.DrainK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1", ConfirmName: "n2"},
			wantCode: connect.CodeFailedPrecondition, wantResult: audit.ResultDenied},
		{name: "negative grace", req: &apiv1.DrainK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1", ConfirmName: "n1", GracePeriodSeconds: -5},
			wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultDenied},
		{name: "invalid node", req: &apiv1.DrainK8SNodeRequest{ClusterId: clusterID.String(), Name: "N 1", ConfirmName: "N 1"},
			wantCode: connect.CodeInvalidArgument, wantResult: audit.ResultDenied},
		{name: "already running", req: &apiv1.DrainK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1", ConfirmName: "n1"},
			enqErr: &jobs.DuplicateError{ExistingID: uuid.New()}, wantCode: connect.CodeAlreadyExists, wantResult: audit.ResultDenied},
		{name: "readonly", req: &apiv1.DrainK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1", ConfirmName: "n1"},
			enqErr: nodes.ErrReadonly, wantCode: connect.CodeFailedPrecondition, wantResult: audit.ResultDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, fd, fa, ctx := setup(t)
			fd.err = tt.enqErr
			res, err := s.DrainNode(ctx, connect.NewRequest(tt.req))
			e := fa.last(t)
			if e.Action != nodes.ActionDrain || e.Result != tt.wantResult || e.Details[audit.DetailAuditID] == "" {
				t.Fatalf("audit = %+v", e)
			}
			if tt.wantCode != 0 {
				if code(err) != tt.wantCode {
					t.Fatalf("code = %v (%v)", code(err), err)
				}
				if tt.enqErr == nil && fd.payload != nil {
					t.Fatal("enqueued despite invalid request")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.Msg.GetJobId() != "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee" || e.Details["job_id"] != res.Msg.GetJobId() {
				t.Fatalf("job = %s audit %+v", res.Msg.GetJobId(), e.Details)
			}
			p := fd.payload
			if p.Actor != "alice" || fd.by != userID || p.GracePeriodSeconds != tt.wantGrace || p.AuditID != e.Details[audit.DetailAuditID] ||
				p.DeleteEmptyDirData != tt.req.GetDeleteEmptydirData() {
				t.Fatalf("payload = %+v", p)
			}
		})
	}
}

func TestLabelsAndTaints(t *testing.T) {
	s, fn, _, fa, ctx := setup(t)
	_, err := s.SetNodeLabels(ctx, connect.NewRequest(&apiv1.SetK8SNodeLabelsRequest{ClusterId: clusterID.String(), Name: "n1",
		Set: map[string]string{"kubernetes.io/hostname": "x"}}))
	if code(err) != connect.CodeInvalidArgument || fa.last(t).Result != audit.ResultDenied {
		t.Fatalf("protected label: %v", err)
	}
	if _, err := s.SetNodeLabels(ctx, connect.NewRequest(&apiv1.SetK8SNodeLabelsRequest{ClusterId: clusterID.String(), Name: "n1",
		Set: map[string]string{"team": "a"}, Remove: []string{"old"}})); err != nil {
		t.Fatal(err)
	}
	if fn.labels.Set["team"] != "a" || fa.last(t).Action != nodes.ActionLabels || fa.last(t).Result != audit.ResultOK {
		t.Fatalf("labels = %+v", fn.labels)
	}
	_, err = s.SetNodeTaints(ctx, connect.NewRequest(&apiv1.SetK8SNodeTaintsRequest{ClusterId: clusterID.String(), Name: "n1",
		Taints: []*apiv1.K8SNodeTaintItem{{Key: "dedicated", Value: "db", Effect: "Bogus"}}}))
	if code(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad effect: %v", err)
	}
	if _, err := s.SetNodeTaints(ctx, connect.NewRequest(&apiv1.SetK8SNodeTaintsRequest{ClusterId: clusterID.String(), Name: "n1",
		Taints: []*apiv1.K8SNodeTaintItem{{Key: "dedicated", Value: "db", Effect: "NoSchedule"}}})); err != nil {
		t.Fatal(err)
	}
	if len(fn.taints) != 1 || fn.taints[0].Key != "dedicated" || fa.last(t).Action != nodes.ActionTaints {
		t.Fatalf("taints = %+v", fn.taints)
	}
}

func TestReads(t *testing.T) {
	s, fn, _, fa, ctx := setup(t)
	l, err := s.ListNodes(ctx, connect.NewRequest(&apiv1.ListK8SNodesRequest{ClusterId: clusterID.String()}))
	if err != nil {
		t.Fatal(err)
	}
	wantActor := nodes.Actor{Username: "alice", Role: "operator"}
	n := l.Msg.GetNodes()[0]
	if !l.Msg.GetReadonly() || n.GetName() != "n1" || !n.GetTaints()[0].GetProtected() || n.GetServer().GetCpuPercent() != 12 || fn.lastActor != wantActor {
		t.Fatalf("list = %+v actor = %+v", l.Msg, fn.lastActor)
	}
	fn.lastActor = nodes.Actor{}
	g, err := s.GetNode(ctx, connect.NewRequest(&apiv1.GetK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1"}))
	if err != nil || g.Msg.GetPods()[0].GetRestarts() != 3 || fn.lastActor != wantActor {
		t.Fatalf("get = %+v actor = %+v err = %v", g, fn.lastActor, err)
	}
	fn.err = nodes.ErrForbidden
	if _, err := s.ListNodes(ctx, connect.NewRequest(&apiv1.ListK8SNodesRequest{ClusterId: clusterID.String()})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("forbidden list code = %v", code(err))
	}
	if _, err := s.GetNode(ctx, connect.NewRequest(&apiv1.GetK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1"})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("forbidden get code = %v", code(err))
	}
	if _, err := s.ListNodes(context.Background(), connect.NewRequest(&apiv1.ListK8SNodesRequest{ClusterId: clusterID.String()})); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated list code = %v", code(err))
	}
	if _, err := s.GetNode(context.Background(), connect.NewRequest(&apiv1.GetK8SNodeRequest{ClusterId: clusterID.String(), Name: "n1"})); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated get code = %v", code(err))
	}
	fn.err = nodes.ErrClusterNotFound
	if _, err := s.ListNodes(ctx, connect.NewRequest(&apiv1.ListK8SNodesRequest{ClusterId: clusterID.String()})); code(err) != connect.CodeNotFound {
		t.Fatalf("code = %v", code(err))
	}
	if len(fa.entries) != 0 {
		t.Fatal("reads must not be audited")
	}
}
