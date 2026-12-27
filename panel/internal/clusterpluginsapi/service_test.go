package clusterpluginsapi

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

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/ceph"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	ct "github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools/clustertoolstest"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/hapatroni"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/haredis"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/plugins"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/proxmox"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

var (
	cephID    = uuid.MustParse("c0000000-0000-0000-0000-000000000001")
	patroniID = uuid.MustParse("c0000000-0000-0000-0000-000000000002")
	redisID   = uuid.MustParse("c0000000-0000-0000-0000-000000000003")
	pveID     = uuid.MustParse("c0000000-0000-0000-0000-000000000004")
	genericID = uuid.MustParse("c0000000-0000-0000-0000-000000000005")
	now       = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
)

type fakeLoader struct {
	clusters map[uuid.UUID]clustertypes.Cluster
}

func (f fakeLoader) LoadCluster(_ context.Context, id uuid.UUID) (clustertypes.Cluster, error) {
	c, ok := f.clusters[id]
	if !ok {
		return c, ErrClusterNotFound
	}
	return c, nil
}

func loader() fakeLoader {
	mk := func(id uuid.UUID, name, typ string, ms ...clustertypes.Member) clustertypes.Cluster {
		return clustertypes.Cluster{ID: id.String(), Name: name, Type: typ, Members: ms}
	}
	return fakeLoader{clusters: map[uuid.UUID]clustertypes.Cluster{
		cephID:    mk(cephID, "ceph-prod", ceph.Type, ct.Member(1, "ceph1", "mon", "osd")),
		patroniID: mk(patroniID, "pg-main", hapatroni.Type, ct.Member(1, "db1")),
		redisID:   mk(redisID, "cache", haredis.Type, ct.Member(1, "r1", "sentinel")),
		pveID:     mk(pveID, "pve", proxmox.Type, ct.Member(1, "pve1"), ct.Member(2, "pve2")),
		genericID: mk(genericID, "web", clustertypes.TypeGeneric, ct.Member(1, "web1")),
	}}
}

type fakePlugins struct {
	mu    sync.Mutex
	err   error
	calls []string
	meta  clustertools.RunMeta
}

func (f *fakePlugins) rec(s string, m clustertools.RunMeta) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
	f.meta = m
}

func (f *fakePlugins) Report(context.Context, clustertypes.Cluster) (clustertools.Report, error) {
	return clustertools.Report{}, f.err
}

func (f *fakePlugins) CephOsd(_ context.Context, _ clustertypes.Cluster, id uint32, op ceph.OsdOp, m clustertools.RunMeta) (ceph.OsdResult, error) {
	f.rec("ceph:"+string(op), m)
	return ceph.OsdResult{OSD: ceph.OSD{ID: id, Host: "ceph1"}, ServerID: ct.ID(1).String(), Output: "marked out osd.3"}, f.err
}

func (f *fakePlugins) PatroniSwitchover(_ context.Context, _ clustertypes.Cluster, cand string, fo bool, m clustertools.RunMeta) (hapatroni.SwitchoverResult, error) {
	f.rec("patroni:"+cand, m)
	return hapatroni.SwitchoverResult{Leader: "db1", Candidate: cand, ServerID: ct.ID(1).String()}, f.err
}

func (f *fakePlugins) RedisFailover(_ context.Context, _ clustertypes.Cluster, master string, m clustertools.RunMeta) (haredis.FailoverResult, error) {
	f.rec("redis:"+master, m)
	return haredis.FailoverResult{Master: master, ServerID: ct.ID(1).String()}, f.err
}

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
	ctxErr  error
	hasDL   bool
	dlLeft  time.Duration
}

func (f *fakeAudit) Write(ctx context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	f.ctxErr = ctx.Err()
	if dl, ok := ctx.Deadline(); ok {
		f.hasDL = true
		f.dlLeft = time.Until(dl)
	}
	return f.err
}

func (f *fakeAudit) last(t *testing.T) audit.Entry {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.entries) == 0 {
		t.Fatal("no audit entry")
	}
	return f.entries[len(f.entries)-1]
}

func newService(t *testing.T, p Plugins, a Auditor) *Service {
	t.Helper()
	s, err := New(Deps{Clusters: loader(), Plugins: p, Audit: a, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		FreshMFAWindow: 10 * time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func as(role auth.Role, mfaAge time.Duration) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.MustParse("dddddddd-dddd-dddd-dddd-dddddddddddd"),
		Username: "alice", Role: role, MFA: true, MFAAt: now.Add(-mfaAge)})
}

func code(err error) connect.Code {
	if err == nil {
		return 0
	}
	return connect.CodeOf(err)
}

func TestPolicyCoversServiceAndRoles(t *testing.T) {
	pol := Policy()
	sd := apiv1.File_zenitdeck_api_v1_clusterplugins_proto.Services().ByName("ClusterPluginService")
	for i := 0; i < sd.Methods().Len(); i++ {
		proc := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(i).Name())
		if _, ok := pol[proc]; !ok {
			t.Errorf("no policy entry for %s", proc)
		}
	}
	if len(pol) != sd.Methods().Len() {
		t.Errorf("policy has %d entries for %d methods", len(pol), sd.Methods().Len())
	}
	tests := []struct {
		method string
		role   auth.Role
		ok     bool
	}{
		{"GetPluginStatus", auth.RoleReadonly, true},
		{"CephOsdAction", auth.RoleReadonly, false},
		{"CephOsdAction", auth.RoleOperator, true},
		{"PatroniSwitchover", auth.RoleReadonly, false},
		{"PatroniSwitchover", auth.RoleOperator, true},
		{"RedisFailover", auth.RoleReadonly, false},
		{"RedisFailover", auth.RoleAdmin, true},
	}
	for _, tt := range tests {
		acc, known := pol["/zenitdeck.api.v1.ClusterPluginService/"+tt.method]
		err := auth.Decide(acc, known, &auth.Principal{Role: tt.role, MFA: true})
		if (err == nil) != tt.ok {
			t.Errorf("%s as %s: %v", tt.method, tt.role, err)
		}
	}
}

func TestCephOsdAction(t *testing.T) {
	tests := []struct {
		name    string
		ctx     context.Context
		cluster uuid.UUID
		op      apiv1.CephOsdOp
		confirm string
		pluginE error
		code    connect.Code
		result  string
		called  string
	}{
		{"out", as(auth.RoleOperator, time.Hour), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_OUT, "", nil, 0, audit.ResultOK, "ceph:out"},
		{"in", as(auth.RoleOperator, time.Hour), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_IN, "", nil, 0, audit.ResultOK, "ceph:in"},
		{"unspecified op", as(auth.RoleOperator, 0), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_UNSPECIFIED, "", nil, connect.CodeInvalidArgument, audit.ResultDenied, ""},
		{"wrong type", as(auth.RoleOperator, 0), patroniID, apiv1.CephOsdOp_CEPH_OSD_OP_OUT, "", nil, connect.CodeFailedPrecondition, audit.ResultDenied, ""},
		{"unknown cluster", as(auth.RoleOperator, 0), uuid.New(), apiv1.CephOsdOp_CEPH_OSD_OP_OUT, "", nil, connect.CodeNotFound, audit.ResultDenied, ""},
		{"purge as operator", as(auth.RoleOperator, 0), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_PURGE, "osd.3", nil, connect.CodePermissionDenied, audit.ResultDenied, ""},
		{"purge wrong confirm", as(auth.RoleAdmin, 0), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_PURGE, "osd.4", nil, connect.CodeFailedPrecondition, audit.ResultDenied, ""},
		{"purge stale mfa", as(auth.RoleAdmin, 11*time.Minute), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_PURGE, "osd.3", nil, connect.CodePermissionDenied, audit.ResultDenied, ""},
		{"purge", as(auth.RoleAdmin, time.Minute), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_PURGE, "osd.3", nil, 0, audit.ResultOK, "ceph:purge"},
		{"purge unsafe", as(auth.RoleAdmin, time.Minute), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_PURGE, "osd.3",
			errors.Join(clustertools.ErrPrecondition, errors.New("not safe")), connect.CodeFailedPrecondition, audit.ResultDenied, "ceph:purge"},
		{"agent error", as(auth.RoleOperator, 0), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_OUT, "",
			&clustertools.ActionError{Msg: "ceph: timed out"}, connect.CodeAborted, audit.ResultError, "ceph:out"},
		{"not connected", as(auth.RoleOperator, 0), cephID, apiv1.CephOsdOp_CEPH_OSD_OP_OUT, "",
			clustertools.ErrNotConnected, connect.CodeUnavailable, audit.ResultError, "ceph:out"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp, fa := &fakePlugins{err: tt.pluginE}, &fakeAudit{}
			s := newService(t, fp, fa)
			res, err := s.CephOsdAction(tt.ctx, connect.NewRequest(&apiv1.CephOsdActionRequest{ClusterId: tt.cluster.String(), OsdId: 3, Op: tt.op,
				ConfirmName: tt.confirm}))
			if code(err) != tt.code {
				t.Fatalf("code %v, want %v (%v)", code(err), tt.code, err)
			}
			e := fa.last(t)
			if e.Result != tt.result || e.Actor != "alice" || e.TargetKind != TargetKind || !strings.HasSuffix(e.TargetID, "/osd.3") {
				t.Fatalf("audit %+v", e)
			}
			got := strings.Join(fp.calls, ",")
			if got != tt.called {
				t.Fatalf("calls %q, want %q", got, tt.called)
			}
			if tt.called != "" && (fp.meta.AuditID != e.Details[audit.DetailAuditID] || fp.meta.RequestedBy != "alice") {
				t.Fatalf("meta %+v", fp.meta)
			}
			if err == nil && (res.Msg.GetAuditId() != e.Details[audit.DetailAuditID] || !strings.Contains(res.Msg.GetMessage(), "osd.3")) {
				t.Fatalf("response %+v", res.Msg)
			}
		})
	}
}

func TestPatroniAndRedis(t *testing.T) {
	op := as(auth.RoleOperator, time.Hour)
	tests := []struct {
		name   string
		call   func(s *Service) error
		code   connect.Code
		action string
		result string
		called string
	}{
		{"switchover", func(s *Service) error {
			_, err := s.PatroniSwitchover(op, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: patroniID.String(), Candidate: "db2", ConfirmName: "pg-main"}))
			return err
		}, 0, ActionSwitchover, audit.ResultOK, "patroni:db2"},
		{"failover", func(s *Service) error {
			_, err := s.PatroniSwitchover(op, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: patroniID.String(), Candidate: "db2",
				ConfirmName: "pg-main", Failover: true}))
			return err
		}, 0, ActionFailover, audit.ResultOK, "patroni:db2"},
		{"switchover wrong confirm", func(s *Service) error {
			_, err := s.PatroniSwitchover(op, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: patroniID.String(), ConfirmName: "pg"}))
			return err
		}, connect.CodeFailedPrecondition, ActionSwitchover, audit.ResultDenied, ""},
		{"switchover wrong type", func(s *Service) error {
			_, err := s.PatroniSwitchover(op, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: redisID.String(), ConfirmName: "cache"}))
			return err
		}, connect.CodeFailedPrecondition, ActionSwitchover, audit.ResultDenied, ""},
		{"switchover bad id", func(s *Service) error {
			_, err := s.PatroniSwitchover(op, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: "x"}))
			return err
		}, connect.CodeInvalidArgument, ActionSwitchover, audit.ResultDenied, ""},
		{"redis failover", func(s *Service) error {
			_, err := s.RedisFailover(op, connect.NewRequest(&apiv1.RedisFailoverRequest{ClusterId: redisID.String(), MasterName: "cache", ConfirmName: "cache"}))
			return err
		}, 0, ActionRedis, audit.ResultOK, "redis:cache"},
		{"redis no master", func(s *Service) error {
			_, err := s.RedisFailover(op, connect.NewRequest(&apiv1.RedisFailoverRequest{ClusterId: redisID.String(), ConfirmName: "cache"}))
			return err
		}, connect.CodeInvalidArgument, ActionRedis, audit.ResultDenied, ""},
		{"redis wrong confirm", func(s *Service) error {
			_, err := s.RedisFailover(op, connect.NewRequest(&apiv1.RedisFailoverRequest{ClusterId: redisID.String(), MasterName: "cache", ConfirmName: "x"}))
			return err
		}, connect.CodeFailedPrecondition, ActionRedis, audit.ResultDenied, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp, fa := &fakePlugins{}, &fakeAudit{}
			err := tt.call(newService(t, fp, fa))
			if code(err) != tt.code {
				t.Fatalf("code %v, want %v (%v)", code(err), tt.code, err)
			}
			e := fa.last(t)
			if e.Action != tt.action || e.Result != tt.result {
				t.Fatalf("audit %+v", e)
			}
			if got := strings.Join(fp.calls, ","); got != tt.called {
				t.Fatalf("calls %q, want %q", got, tt.called)
			}
		})
	}
	// Audit failure after a successful action is reported.
	s := newService(t, &fakePlugins{}, &fakeAudit{err: errors.New("db down")})
	_, err := s.RedisFailover(op, connect.NewRequest(&apiv1.RedisFailoverRequest{ClusterId: redisID.String(), MasterName: "cache", ConfirmName: "cache"}))
	if code(err) != connect.CodeInternal {
		t.Fatalf("audit failure: %v", err)
	}
}

func TestGetPluginStatus(t *testing.T) {
	f := ct.NewFake()
	f.Set(uuid.Nil, "pve_status", &agentv1.ActionResult{Result: &agentv1.ActionResult_PveClusterStatus{PveClusterStatus: &agentv1.PveClusterStatus{
		Clustered: true, ClusterName: "pve", Quorate: true, ExpectedVotes: 2, TotalVotes: 1, Quorum: 2,
		Nodes: []*agentv1.PveNode{{NodeId: 1, Name: "pve1", Online: true, Votes: 1, Address: "10.0.0.1"}, {NodeId: 2, Name: "pve2", Votes: 1}}}}})
	pl, err := plugins.New(clustertools.DefaultConfig(), f)
	if err != nil {
		t.Fatal(err)
	}
	s := newService(t, pl, &fakeAudit{})
	ro := as(auth.RoleReadonly, time.Hour)
	res, err := s.GetPluginStatus(ro, connect.NewRequest(&apiv1.GetPluginStatusRequest{ClusterId: pveID.String()}))
	if err != nil {
		t.Fatal(err)
	}
	st := res.Msg.GetStatus()
	if st.GetState() != apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_DEGRADED || st.GetClusterType() != proxmox.Type || st.GetObservedAt() == nil {
		t.Fatalf("status %+v", st)
	}
	if len(st.GetMembers()) != 2 || st.GetMembers()[1].GetHealthy() || st.GetMembers()[1].GetServerName() != "pve2" {
		t.Fatalf("members %+v", st.GetMembers())
	}
	pve := st.GetPve()
	if pve == nil || len(pve.GetNodes()) != 2 || pve.GetNodes()[0].GetServerId() != ct.ID(1).String() || pve.GetNodes()[0].GetIp() != "10.0.0.1" {
		t.Fatalf("pve %+v", pve)
	}
	for _, tt := range []struct {
		id   string
		code connect.Code
	}{{genericID.String(), connect.CodeFailedPrecondition}, {uuid.NewString(), connect.CodeNotFound}, {"", connect.CodeInvalidArgument}} {
		if _, err := s.GetPluginStatus(ro, connect.NewRequest(&apiv1.GetPluginStatusRequest{ClusterId: tt.id})); code(err) != tt.code {
			t.Errorf("%s: %v", tt.id, err)
		}
	}
}

func TestConvertDetails(t *testing.T) {
	c := clustertypes.Cluster{ID: "c", Name: "n", Type: "x", Members: []clustertypes.Member{ct.Member(1, "a")}}
	tests := []struct {
		detail any
		check  func(*apiv1.PluginStatus) bool
	}{
		{&ceph.Detail{Health: "HEALTH_OK", OSDs: []ceph.OSD{{ID: 3, Name: "osd.3", Up: true}}, PGStates: []ceph.PGState{{State: "active+clean", Count: 5}}},
			func(s *apiv1.PluginStatus) bool {
				return s.GetCeph().GetOsds()[0].GetName() == "osd.3" && s.GetCeph().GetPgStates()[0].GetCount() == 5
			}},
		{&hapatroni.Detail{Leader: "db1", Members: []hapatroni.Member{{Name: "db1", LagBytes: -1}}},
			func(s *apiv1.PluginStatus) bool { return s.GetPatroni().GetMembers()[0].GetLagBytes() == -1 }},
		{&haredis.Detail{Masters: []haredis.Master{{Name: "m", Flags: []string{"master"}, OK: true}}},
			func(s *apiv1.PluginStatus) bool { return s.GetRedis().GetMasters()[0].GetOk() }},
	}
	for i, tt := range tests {
		s := reportToProto(c, clustertools.Report{Status: clustertypes.Status{State: clustertypes.StateUnknown}, Detail: tt.detail})
		if !tt.check(s) || s.GetState() != apiv1.PluginHealthState_PLUGIN_HEALTH_STATE_UNKNOWN {
			t.Errorf("case %d: %+v", i, s)
		}
	}
}

type fakeQueries struct{ err error }

func (f fakeQueries) GetLogicalCluster(_ context.Context, id uuid.UUID) (sqlc.LogicalCluster, error) {
	if f.err != nil {
		return sqlc.LogicalCluster{}, f.err
	}
	return sqlc.LogicalCluster{ID: id, Name: "ceph", Type: "ceph", Config: []byte(`{}`)}, nil
}

func (f fakeQueries) ListClusterMembers(_ context.Context, id uuid.UUID) ([]sqlc.ListClusterMembersRow, error) {
	until := now.Add(time.Hour)
	return []sqlc.ListClusterMembersRow{{ClusterID: id, ServerID: ct.ID(1), ServerName: "a", Roles: []string{"mon"}},
		{ClusterID: id, ServerID: ct.ID(2), ServerName: "b", MaintenanceUntil: &until}}, nil
}

type conns map[uuid.UUID]bool

func (c conns) IsConnected(id uuid.UUID) bool { return c[id] }

func TestDBLoader(t *testing.T) {
	l := DBLoader{Q: fakeQueries{}, Agents: conns{ct.ID(1): true}, Now: func() time.Time { return now }}
	c, err := l.LoadCluster(context.Background(), cephID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Type != "ceph" || len(c.Members) != 2 || !c.Members[0].Facts.Online || c.Members[1].Facts.Online || !c.Members[1].Facts.InMaintenance ||
		c.Members[0].Roles[0] != "mon" {
		t.Fatalf("%+v", c)
	}
	if _, err := (DBLoader{Q: fakeQueries{err: pgx.ErrNoRows}, Agents: conns{}}).LoadCluster(context.Background(), cephID); !errors.Is(err, ErrClusterNotFound) {
		t.Fatalf("not found: %v", err)
	}
}

func withToken(ctx context.Context, dangerous bool) context.Context {
	return auth.WithAPIToken(ctx, auth.APITokenInfo{ID: uuid.New(), Dangerous: dangerous})
}

func TestCephOsdPurgeAPIToken(t *testing.T) {
	req := func() *connect.Request[apiv1.CephOsdActionRequest] {
		return connect.NewRequest(&apiv1.CephOsdActionRequest{ClusterId: cephID.String(), OsdId: 3, Op: apiv1.CephOsdOp_CEPH_OSD_OP_PURGE, ConfirmName: "osd.3"})
	}
	// Non-dangerous token must be rejected even if MFAAt looks fresh.
	fp, fa := &fakePlugins{}, &fakeAudit{}
	s := newService(t, fp, fa)
	if _, err := s.CephOsdAction(withToken(as(auth.RoleAdmin, 0), false), req()); code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), auth.FreshMFAMessage) {
		t.Fatalf("non-dangerous token: %v", err)
	}
	if len(fp.calls) != 0 || fa.last(t).Result != audit.ResultDenied {
		t.Fatalf("calls=%v audit=%+v", fp.calls, fa.last(t))
	}
	// Dangerous token with fresh MFA is allowed.
	if _, err := s.CephOsdAction(withToken(as(auth.RoleAdmin, 0), true), req()); err != nil {
		t.Fatalf("dangerous token: %v", err)
	}
	if len(fp.calls) != 1 || fa.last(t).Result != audit.ResultOK {
		t.Fatalf("calls=%v audit=%+v", fp.calls, fa.last(t))
	}
}

func TestServiceSecurityAndFailClosedAudit(t *testing.T) {
	ro := as(auth.RoleReadonly, 0)
	op := as(auth.RoleOperator, time.Hour)

	t.Run("readonly denied in handler", func(t *testing.T) {
		fp, fa := &fakePlugins{}, &fakeAudit{}
		s := newService(t, fp, fa)
		if _, err := s.CephOsdAction(ro, connect.NewRequest(&apiv1.CephOsdActionRequest{ClusterId: cephID.String(), OsdId: 1, Op: apiv1.CephOsdOp_CEPH_OSD_OP_OUT})); code(err) != connect.CodePermissionDenied {
			t.Fatalf("ceph: %v", err)
		}
		if _, err := s.PatroniSwitchover(ro, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: patroniID.String(), ConfirmName: "pg-main"})); code(err) != connect.CodePermissionDenied {
			t.Fatalf("patroni: %v", err)
		}
		if _, err := s.RedisFailover(ro, connect.NewRequest(&apiv1.RedisFailoverRequest{ClusterId: redisID.String(), MasterName: "cache", ConfirmName: "cache"})); code(err) != connect.CodePermissionDenied {
			t.Fatalf("redis: %v", err)
		}
		if len(fp.calls) != 0 || len(fa.entries) != 3 {
			t.Fatalf("calls=%v audits=%d", fp.calls, len(fa.entries))
		}
	})

	t.Run("NUL bytes rejected and sanitized in audit", func(t *testing.T) {
		fp, fa := &fakePlugins{}, &fakeAudit{}
		s := newService(t, fp, fa)
		calls := []struct {
			name string
			fn   func() error
		}{
			{"ceph cluster", func() error {
				_, err := s.CephOsdAction(op, connect.NewRequest(&apiv1.CephOsdActionRequest{ClusterId: cephID.String() + "\x00", OsdId: 1, Op: apiv1.CephOsdOp_CEPH_OSD_OP_OUT}))
				return err
			}},
			{"ceph confirm", func() error {
				_, err := s.CephOsdAction(op, connect.NewRequest(&apiv1.CephOsdActionRequest{ClusterId: cephID.String(), OsdId: 1, Op: apiv1.CephOsdOp_CEPH_OSD_OP_OUT, ConfirmName: "osd.1\x00"}))
				return err
			}},
			{"patroni candidate", func() error {
				_, err := s.PatroniSwitchover(op, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: patroniID.String(), Candidate: "db2\x00", ConfirmName: "pg-main"}))
				return err
			}},
			{"redis master", func() error {
				_, err := s.RedisFailover(op, connect.NewRequest(&apiv1.RedisFailoverRequest{ClusterId: redisID.String(), MasterName: "cache\x00", ConfirmName: "cache"}))
				return err
			}},
		}
		for _, tc := range calls {
			if err := tc.fn(); code(err) != connect.CodeInvalidArgument {
				t.Errorf("%s: got %v, want InvalidArgument", tc.name, err)
			}
			e := fa.last(t)
			if strings.ContainsRune(e.TargetID, 0) || strings.ContainsRune(e.Error, 0) {
				t.Errorf("%s: NUL byte leaked into audit entry %+v", tc.name, e)
			}
		}
		if len(fp.calls) != 0 {
			t.Fatalf("unexpected plugin calls: %v", fp.calls)
		}
	})

	t.Run("non-canonical cluster uuid rejected", func(t *testing.T) {
		s := newService(t, &fakePlugins{}, &fakeAudit{})
		if _, err := s.GetPluginStatus(ro, connect.NewRequest(&apiv1.GetPluginStatusRequest{ClusterId: "{" + cephID.String() + "}"})); code(err) != connect.CodeInvalidArgument {
			t.Fatalf("got %v, want InvalidArgument", err)
		}
	})

	t.Run("fail closed on audit error with canceled ctx", func(t *testing.T) {
		cctx, cancel := context.WithCancel(op)
		cancel()

		// Denied path (s.fail) must return CodeInternal when audit fails,
		// and must write using a non-canceled ctx with ~5s timeout.
		fa := &fakeAudit{err: errors.New("audit down")}
		s := newService(t, &fakePlugins{}, fa)
		_, err := s.PatroniSwitchover(cctx, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: "bad"}))
		if code(err) != connect.CodeInternal {
			t.Fatalf("s.fail audit error: got %v, want Internal", err)
		}
		if fa.ctxErr != nil || !fa.hasDL || fa.dlLeft <= 0 || fa.dlLeft > 6*time.Second {
			t.Fatalf("audit ctx: err=%v hasDL=%v left=%v", fa.ctxErr, fa.hasDL, fa.dlLeft)
		}

		// Success path (s.ok) must also use WithoutCancel + timeout and fail closed.
		fa = &fakeAudit{err: errors.New("audit down")}
		s = newService(t, &fakePlugins{}, fa)
		_, err = s.CephOsdAction(cctx, connect.NewRequest(&apiv1.CephOsdActionRequest{ClusterId: cephID.String(), OsdId: 1, Op: apiv1.CephOsdOp_CEPH_OSD_OP_OUT}))
		if code(err) != connect.CodeInternal {
			t.Fatalf("s.ok ceph audit error: got %v, want Internal", err)
		}
		if fa.ctxErr != nil || !fa.hasDL || fa.dlLeft <= 0 || fa.dlLeft > 6*time.Second {
			t.Fatalf("s.ok audit ctx: err=%v hasDL=%v left=%v", fa.ctxErr, fa.hasDL, fa.dlLeft)
		}

		fa = &fakeAudit{err: errors.New("audit down")}
		s = newService(t, &fakePlugins{}, fa)
		_, err = s.PatroniSwitchover(cctx, connect.NewRequest(&apiv1.PatroniSwitchoverRequest{ClusterId: patroniID.String(), Candidate: "db2", ConfirmName: "pg-main"}))
		if code(err) != connect.CodeInternal {
			t.Fatalf("s.ok patroni audit error: got %v, want Internal", err)
		}
	})
}
