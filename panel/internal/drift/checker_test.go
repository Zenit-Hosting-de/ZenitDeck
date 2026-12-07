package drift

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeStore struct {
	mu      sync.Mutex
	items   []sqlc.ClusterConfigItem
	members []sqlc.ListClusterMembersRow
	reports map[[2]uuid.UUID]sqlc.UpsertDriftReportParams
}

func (f *fakeStore) GetLogicalCluster(context.Context, uuid.UUID) (sqlc.LogicalCluster, error) {
	return sqlc.LogicalCluster{}, nil
}
func (f *fakeStore) ListConfigItems(context.Context, uuid.UUID) ([]sqlc.ClusterConfigItem, error) {
	return f.items, nil
}
func (f *fakeStore) ListClusterMembers(context.Context, uuid.UUID) ([]sqlc.ListClusterMembersRow, error) {
	return f.members, nil
}
func (f *fakeStore) UpsertDriftReport(_ context.Context, p sqlc.UpsertDriftReportParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports[[2]uuid.UUID{p.ItemID, p.ServerID}] = p
	return nil
}
func (f *fakeStore) DeleteDriftReportsOfNonMembers(context.Context, uuid.UUID) (int64, error) {
	return 0, nil
}

// fakeHost simulates the configuration state of servers.
type fakeHost struct {
	mu        sync.Mutex
	connected map[uuid.UUID]bool
	sysctl    map[uuid.UUID]map[string]string
	pkgs      map[uuid.UUID]map[string]string
	applied   int
	failApply bool
}

func (f *fakeHost) IsConnected(id uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[id]
}

func (f *fakeHost) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected[r.AgentID] {
		return nil, gateway.ErrNotConnected
	}
	e := &agentv1.ActionEnvelope{}
	r.Set(e)
	ok := func(res *agentv1.ActionResult) *agentv1.ActionResult {
		res.Status = agentv1.ResultStatus_RESULT_STATUS_OK
		return res
	}
	switch {
	case e.GetSysctl().GetGet() != nil:
		vals := map[string]string{}
		for _, k := range e.GetSysctl().GetGet().GetKeys() {
			if v, ok := f.sysctl[r.AgentID][k]; ok {
				vals[k] = v
			}
		}
		return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_SysctlValues{SysctlValues: &agentv1.SysctlValues{Values: vals}}}), nil
	case e.GetSysctl().GetApply() != nil:
		f.applied++
		if f.failApply {
			return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "permission denied"}, nil
		}
		for k, v := range e.GetSysctl().GetApply().GetValues() {
			f.sysctl[r.AgentID][k] = v
		}
		return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_SysctlValues{SysctlValues: &agentv1.SysctlValues{}}}), nil
	case e.GetPackageState().GetQuery() != nil:
		vals := map[string]string{}
		for _, n := range e.GetPackageState().GetQuery().GetNames() {
			vals[n] = f.pkgs[r.AgentID][n]
		}
		return ok(&agentv1.ActionResult{Result: &agentv1.ActionResult_PackageStates{PackageStates: &agentv1.PackageStates{InstalledVersions: vals}}}), nil
	}
	return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "unsupported"}, nil
}

type nopOut struct {
	mu   sync.Mutex
	logs []string
}

func (o *nopOut) Progress(string, int) {}
func (o *nopOut) Log(m string) {
	o.mu.Lock()
	o.logs = append(o.logs, m)
	o.mu.Unlock()
}

func newChecker(t *testing.T, st Store, a Agent) *Checker {
	t.Helper()
	c, err := NewChecker(st, a, DefaultRegistry(), DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCheck(t *testing.T) {
	cluster := uuid.New()
	web1, web2, db, off := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sysItem := sqlc.ClusterConfigItem{ID: uuid.New(), ClusterID: cluster, Name: "fwd", Kind: "sysctl", Version: 2,
		Spec: json.RawMessage(`{"values":{"net.ipv4.ip_forward":"1"}}`)}
	pkgItem := sqlc.ClusterConfigItem{ID: uuid.New(), ClusterID: cluster, Name: "db tools", Kind: "packages", Version: 1,
		Spec: json.RawMessage(`{"installed":["pgcli"]}`), Roles: []string{"db"}}
	st := &fakeStore{
		items: []sqlc.ClusterConfigItem{sysItem, pkgItem},
		members: []sqlc.ListClusterMembersRow{
			{ServerID: web1, ServerName: "web1", Roles: []string{"web"}},
			{ServerID: web2, ServerName: "web2", Roles: []string{"web"}},
			{ServerID: db, ServerName: "db", Roles: []string{"db"}},
			{ServerID: off, ServerName: "off"},
		},
		reports: map[[2]uuid.UUID]sqlc.UpsertDriftReportParams{},
	}
	host := &fakeHost{
		connected: map[uuid.UUID]bool{web1: true, web2: true, db: true},
		sysctl: map[uuid.UUID]map[string]string{
			web1: {"net.ipv4.ip_forward": "1"}, web2: {"net.ipv4.ip_forward": "0"}, db: {"net.ipv4.ip_forward": "1"},
		},
		pkgs: map[uuid.UUID]map[string]string{db: {}},
	}
	c := newChecker(t, st, host)
	met := telemetry.New()
	c.SetMetrics(met)
	out := &nopOut{}
	res, err := c.Check(context.Background(), CheckPayload{ClusterID: cluster}, "alice", "job:x", out)
	if err != nil {
		t.Fatal(err)
	}
	// sysctl on 4 members + packages on db.
	want := CheckResult{Checked: 5, InSync: 2, OutOfSync: 2, Errors: 1}
	if res != want {
		t.Fatalf("result = %+v, want %+v", res, want)
	}
	for result, n := range map[string]float64{telemetry.DriftClean: 2, telemetry.DriftDrift: 2, telemetry.DriftError: 1} {
		if got := testutil.ToFloat64(met.DriftChecks.WithLabelValues(result)); got != n {
			t.Fatalf("drift_checks_total{result=%q} = %v, want %v", result, got, n)
		}
	}
	tests := []struct {
		item, server uuid.UUID
		inSync       bool
		errPart      string
	}{
		{sysItem.ID, web1, true, ""},
		{sysItem.ID, web2, false, ""},
		{sysItem.ID, off, false, "not connected"},
		{pkgItem.ID, db, false, ""},
	}
	for _, tt := range tests {
		r, ok := st.reports[[2]uuid.UUID{tt.item, tt.server}]
		if !ok {
			t.Fatalf("no report for %v/%v", tt.item, tt.server)
		}
		if r.InSync != tt.inSync || !strings.Contains(r.Error, tt.errPart) || (tt.errPart == "" && r.Error != "") {
			t.Errorf("report %v/%v = %+v", tt.item, tt.server, r)
		}
	}
	if _, ok := st.reports[[2]uuid.UUID{pkgItem.ID, web1}]; ok {
		t.Fatal("role restricted item checked on a non-matching member")
	}
	if r := st.reports[[2]uuid.UUID{sysItem.ID, web2}]; r.ItemVersion != 2 || !strings.Contains(string(r.Diff), `"actual":"0"`) {
		t.Fatalf("diff report = %+v / %s", r, r.Diff)
	}

	// Restricted check.
	st.reports = map[[2]uuid.UUID]sqlc.UpsertDriftReportParams{}
	res, err = c.Check(context.Background(), CheckPayload{ClusterID: cluster, ItemIDs: []uuid.UUID{sysItem.ID}, ServerIDs: []uuid.UUID{web1}}, "alice", "", out)
	if err != nil || res.Checked != 1 || len(st.reports) != 1 {
		t.Fatalf("restricted check = %+v, %v, %d reports", res, err, len(st.reports))
	}
}

func TestReconcileItem(t *testing.T) {
	cluster, srv := uuid.New(), uuid.New()
	item := Item{ID: uuid.New(), Name: "fwd", Kind: "sysctl", Version: 1, Spec: json.RawMessage(`{"values":{"net.ipv4.ip_forward":"1"}}`)}
	tests := []struct {
		name        string
		start       string
		failApply   bool
		wantChanged bool
		wantErr     string
		wantApplied int
	}{
		{"in sync: nothing applied", "1", false, false, "", 0},
		{"drifted: applied and verified", "0", false, true, "", 1},
		{"apply fails", "0", true, false, "permission denied", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &fakeStore{reports: map[[2]uuid.UUID]sqlc.UpsertDriftReportParams{}}
			host := &fakeHost{connected: map[uuid.UUID]bool{srv: true}, failApply: tt.failApply,
				sysctl: map[uuid.UUID]map[string]string{srv: {"net.ipv4.ip_forward": tt.start}}}
			c := newChecker(t, st, host)
			res, err := c.ReconcileItem(context.Background(), cluster, srv, item, "alice", "")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || res.Error == "" {
					t.Fatalf("err = %v, res = %+v", err, res)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if host.applied != tt.wantApplied {
				t.Fatalf("applied %d times", host.applied)
			}
			if tt.wantErr == "" && res.Changed != tt.wantChanged {
				t.Fatalf("changed = %v", res.Changed)
			}
			r := st.reports[[2]uuid.UUID{item.ID, srv}]
			if r.InSync != (tt.wantErr == "") {
				t.Fatalf("report in_sync = %v", r.InSync)
			}
		})
	}
}
