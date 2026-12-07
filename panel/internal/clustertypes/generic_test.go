package clustertypes

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func m(id string, online, maint bool, alerts, drift int) Member {
	return Member{ServerID: id, Facts: ServerFacts{Name: id, Online: online, InMaintenance: maint, AlertsFiring: alerts, DriftedItems: drift}}
}

func TestGenericStatus(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		members []Member
		want    State
		reason  string
	}{
		{"empty", "", nil, StateEmpty, "no members"},
		{"healthy", "", []Member{m("a", true, false, 0, 0), m("b", true, false, 0, 0)}, StateHealthy, ""},
		{"one of four offline degraded", "", []Member{m("a", true, false, 0, 0), m("b", true, false, 0, 0),
			m("c", true, false, 0, 0), m("d", false, false, 0, 0)}, StateDegraded, "1 of 4 active members offline"},
		{"half offline critical (default 50%)", "", []Member{m("a", true, false, 0, 0), m("b", false, false, 0, 0)}, StateCritical, "1 of 2"},
		{"threshold 0: only all offline is critical", `{"critical_offline_percent":0}`,
			[]Member{m("a", true, false, 0, 0), m("b", false, false, 0, 0)}, StateDegraded, "1 of 2"},
		{"all offline critical", `{"critical_offline_percent":0}`, []Member{m("a", false, false, 0, 0)}, StateCritical, "no active member"},
		{"offline in maintenance does not count", "", []Member{m("a", true, false, 0, 0), m("b", false, true, 0, 0)}, StateHealthy, "1 members in maintenance"},
		{"all in maintenance", "", []Member{m("a", false, true, 0, 0)}, StateDegraded, "all members are in maintenance"},
		{"alerts degrade", "", []Member{m("a", true, false, 2, 0)}, StateDegraded, "2 alerts firing"},
		{"alerts ignored by config", `{"alerts_degrade":false}`, []Member{m("a", true, false, 2, 0)}, StateHealthy, ""},
		{"drift degrades", "", []Member{m("a", true, false, 0, 3)}, StateDegraded, "configuration drift on 1 members"},
		{"drift ignored by config", `{"drift_degrades":false}`, []Member{m("a", true, false, 0, 3)}, StateHealthy, ""},
		{"invalid config", `{"x":1}`, []Member{m("a", true, false, 0, 0)}, StateUnknown, "invalid cluster configuration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := Generic{}.Status(context.Background(), Cluster{Config: json.RawMessage(tt.config), Members: tt.members})
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tt.want {
				t.Fatalf("state = %s (%v), want %s", st.State, st.Reasons, tt.want)
			}
			if tt.reason != "" && !strings.Contains(strings.Join(st.Reasons, "|"), tt.reason) {
				t.Fatalf("reasons = %v, want %q", st.Reasons, tt.reason)
			}
		})
	}
}

func TestGenericConfig(t *testing.T) {
	tests := []struct {
		in, want, err string
	}{
		{"", "{}", ""},
		{"{}", "{}", ""},
		{`{"critical_offline_percent":30,"drift_degrades":false}`, `{"critical_offline_percent":30,"drift_degrades":false}`, ""},
		{`{"critical_offline_percent":101}`, "", "between 0 and 100"},
		{`{"unknown":1}`, "", "unknown field"},
		{`[]`, "", "invalid"},
	}
	for _, tt := range tests {
		got, err := Generic{}.ValidateConfig(json.RawMessage(tt.in))
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%q: err = %v", tt.in, err)
			}
			continue
		}
		if err != nil || string(got) != tt.want {
			t.Errorf("%q: got %s, %v", tt.in, got, err)
		}
	}
	var schema map[string]any
	if err := json.Unmarshal(Generic{}.ConfigSchema(), &schema); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeRoles(t *testing.T) {
	tests := []struct {
		in   []string
		want []string
		err  bool
	}{
		{nil, []string{}, false},
		{[]string{"web", "db", "web"}, []string{"db", "web"}, false},
		{[]string{"Web"}, nil, true},
		{[]string{"a b"}, nil, true},
		{[]string{""}, nil, true},
		{make([]string, 17), nil, true},
	}
	for _, tt := range tests {
		got, err := NormalizeRoles(tt.in)
		if (err != nil) != tt.err || (!tt.err && !reflect.DeepEqual(got, tt.want)) {
			t.Errorf("NormalizeRoles(%v) = %v, %v", tt.in, got, err)
		}
	}
}

func TestGenericPlans(t *testing.T) {
	g := Generic{}
	ctx := context.Background()
	plan, err := g.PlanCreate(ctx, Spec{Name: "web"}, []Member{m("a", true, false, 0, 0), m("b", false, false, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Steps) != 3 || plan.Steps[0].Internal.Op != "create_cluster" || plan.Steps[2].Internal.Op != "add_member" ||
		plan.Steps[1].Action != nil || plan.Steps[1].Target.Kind != TargetPanel || len(plan.Warnings) != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if _, err := g.PlanCreate(ctx, Spec{Name: "x"}, []Member{m("a", true, false, 0, 0), m("a", true, false, 0, 0)}); err == nil {
		t.Fatal("duplicate member accepted")
	}
	bad := m("a", true, false, 0, 0)
	bad.Roles = []string{"BAD"}
	if _, err := g.PlanJoin(ctx, Cluster{Name: "x"}, []Member{bad}); err == nil {
		t.Fatal("invalid role accepted")
	}
	rm, err := g.PlanRemove(ctx, Cluster{Name: "x", Members: []Member{m("a", true, false, 0, 0)}}, []Member{m("a", true, false, 0, 0)})
	if err != nil || len(rm.Steps) != 1 || rm.Steps[0].Internal.Op != "remove_member" || len(rm.Warnings) != 1 {
		t.Fatalf("remove plan = %+v, %v", rm, err)
	}
	for _, f := range []func() error{
		func() error { _, err := g.PlanUpgrade(ctx, Cluster{}, "v2", RolloutStrategy{}); return err },
		func() error { _, err := g.PlanBackup(ctx, Cluster{}, BackupTarget{}); return err },
		func() error { _, err := g.PlanRestore(ctx, Cluster{}, BackupRef{}); return err },
	} {
		if err := f(); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestRegistry(t *testing.T) {
	r := DefaultRegistry()
	p, ok := r.Get(TypeGeneric)
	if !ok || p.Type() != "generic" {
		t.Fatal("generic missing")
	}
	if err := r.Register(Generic{}); err == nil {
		t.Fatal("duplicate accepted")
	}
	if got := p.Capabilities().List(); !reflect.DeepEqual(got, []string{"create", "join", "remove", "status", "drift", "shared_members"}) {
		t.Fatalf("capabilities = %v", got)
	}
	if len(r.Providers()) != 1 {
		t.Fatal("providers")
	}
}
