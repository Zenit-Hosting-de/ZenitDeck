package playbooks

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
)

var update = flag.Bool("update", false, "update golden files")

type fakeTargets struct {
	clusters map[uuid.UUID][]sqlc.ListClusterMembersRow
	servers  map[uuid.UUID]sqlc.Server
	labels   map[uuid.UUID]string
}

func (f *fakeTargets) GetLogicalCluster(_ context.Context, id uuid.UUID) (sqlc.LogicalCluster, error) {
	if _, ok := f.clusters[id]; !ok {
		return sqlc.LogicalCluster{}, pgx.ErrNoRows
	}
	return sqlc.LogicalCluster{ID: id}, nil
}

func (f *fakeTargets) ListClusterMembers(_ context.Context, id uuid.UUID) ([]sqlc.ListClusterMembersRow, error) {
	return f.clusters[id], nil
}

func (f *fakeTargets) GetServersByIDs(_ context.Context, ids []uuid.UUID) ([]sqlc.GetServersByIDsRow, error) {
	var out []sqlc.GetServersByIDsRow
	for _, id := range ids {
		if s, ok := f.servers[id]; ok {
			out = append(out, sqlc.GetServersByIDsRow{ID: s.ID, Name: s.Name, Status: s.Status, MaintenanceUntil: s.MaintenanceUntil})
		}
	}
	return out, nil
}

func (f *fakeTargets) ListServersWithLabels(context.Context) ([]sqlc.ListServersWithLabelsRow, error) {
	var out []sqlc.ListServersWithLabelsRow
	for id, l := range f.labels {
		s := f.servers[id]
		out = append(out, sqlc.ListServersWithLabelsRow{ID: id, Name: s.Name, Labels: []byte(l)})
	}
	return out, nil
}

func (f *fakeTargets) GetServer(_ context.Context, id uuid.UUID) (sqlc.Server, error) {
	s, ok := f.servers[id]
	if !ok {
		return sqlc.Server{}, pgx.ErrNoRows
	}
	return s, nil
}

type fakeAnalyzer struct{}

func (fakeAnalyzer) Analyze(rs firewall.Ruleset, _ bool) []firewall.Warning {
	for _, r := range rs.Rules {
		if len(r.Sources) > 0 {
			return []firewall.Warning{{Severity: firewall.SeverityRestricted, Message: "SSH only reachable from the listed sources"}}
		}
	}
	return nil
}
func (fakeAnalyzer) KubernetesNode(context.Context, uuid.UUID) bool { return false }

var (
	idDeb    = uuid.MustParse("00000000-0000-0000-0000-00000000000a")
	idRocky  = uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	idNoInv  = uuid.MustParse("00000000-0000-0000-0000-00000000000c")
	idMaint  = uuid.MustParse("00000000-0000-0000-0000-00000000000d")
	cluster1 = uuid.MustParse("00000000-0000-0000-0000-0000000000c1")
	now      = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
)

func testTargets() *fakeTargets {
	later := now.Add(time.Hour)
	srv := func(id uuid.UUID, name, inv, status string, maint *time.Time) sqlc.Server {
		return sqlc.Server{ID: id, Name: name, Status: status, Inventory: []byte(inv), Capabilities: []byte(`{}`), MaintenanceUntil: maint}
	}
	f := &fakeTargets{servers: map[uuid.UUID]sqlc.Server{
		idDeb:   srv(idDeb, "deb-1", `{"osId":"debian","osVersion":"12","arch":"x86_64"}`, "online", nil),
		idRocky: srv(idRocky, "rocky-1", `{"osId":"rocky","osVersion":"9.4","arch":"x86_64"}`, "offline", nil),
		idNoInv: srv(idNoInv, "new-1", `{}`, "online", nil),
		idMaint: srv(idMaint, "maint-1", `{"osId":"ubuntu"}`, "online", &later),
	}, labels: map[uuid.UUID]string{idDeb: `{"env":"prod"}`, idRocky: `{"env":"prod"}`, idNoInv: `{"env":"dev"}`}}
	f.clusters = map[uuid.UUID][]sqlc.ListClusterMembersRow{cluster1: {
		{ServerID: idDeb, ServerName: "deb-1", Roles: []string{"web"}},
		{ServerID: idMaint, ServerName: "maint-1", Roles: []string{"db"}, MaintenanceUntil: &later},
	}}
	return f
}

func builtin(t *testing.T, name string) Definition {
	t.Helper()
	b, err := Builtins(lim())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range b {
		if p.Definition.Name == name {
			return p.Definition
		}
	}
	t.Fatalf("no builtin %s", name)
	return Definition{}
}

func planner() *Planner {
	return &Planner{Store: testTargets(), Firewall: fakeAnalyzer{}, Limits: lim(), MaxServers: 10, Now: func() time.Time { return now }}
}

// TestPlanGolden renders the built-in "Server härten" on four servers with
// different OS families, inventory and maintenance state.
func TestPlanGolden(t *testing.T) {
	tests := []struct {
		name, playbook, params string
		target                 rollout.Target
		maint                  bool
	}{
		{"server_haerten_servers", "server-haerten", `{"ssh_port":2222,"ssh_sources":["10.0.0.0/8"]}`,
			rollout.Target{ServerIDs: []uuid.UUID{idRocky, idDeb, idNoInv, idMaint}}, false},
		{"server_haerten_no_firewall_cluster", "server-haerten", `{"enable_firewall":false,"auto_updates":false}`,
			rollout.Target{ClusterID: &cluster1}, true},
		{"updates_labels", "sicherheitsupdates", `{"mode":"all"}`, rollout.Target{Labels: map[string]string{"env": "prod"}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vals, plan, err := planner().Build(context.Background(), builtin(t, tc.playbook), []byte(tc.params), tc.target, tc.maint)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := json.MarshalIndent(map[string]any{"params": vals, "plan": plan}, "", "  ")
			got = append(got, '\n')
			path := filepath.Join("testdata", tc.name+".golden.json")
			if *update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update)", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("plan differs from %s:\n%s", path, got)
			}
		})
	}
}

func TestPlanErrors(t *testing.T) {
	missing := uuid.MustParse("00000000-0000-0000-0000-0000000000ff")
	tests := []struct {
		name, params string
		target       rollout.Target
		wantErr      string
	}{
		{"bad param", `{"ssh_port":0}`, rollout.Target{ServerIDs: []uuid.UUID{idDeb}}, ">= 1"},
		{"bad list item", `{"ntp_servers":["bad host!"]}`, rollout.Target{ServerIDs: []uuid.UUID{idDeb}}, "does not match"},
		{"bad cidr rendered", `{"ssh_sources":["999.1.1.1"]}`, rollout.Target{ServerIDs: []uuid.UUID{idDeb}}, "sources"},
		{"no target", `{}`, rollout.Target{}, "exactly one target"},
		{"unknown server", `{}`, rollout.Target{ServerIDs: []uuid.UUID{missing}}, "not found"},
		{"unknown cluster", `{}`, rollout.Target{ClusterID: &missing}, "not found"},
		{"empty selector match", `{}`, rollout.Target{Labels: map[string]string{"env": "none"}}, "matches no server"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := planner().Build(context.Background(), builtin(t, "server-haerten"), []byte(tc.params), tc.target, false)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
