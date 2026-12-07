package playbooks

import (
	"slices"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
)

func TestRequirementFor(t *testing.T) {
	tests := []struct {
		name  string
		kinds []ActionKind
		role  auth.Role
		fresh bool
		why   []ActionKind
	}{
		{"none", nil, auth.RoleOperator, false, nil},
		{"operator kinds", []ActionKind{KindPackages, KindPackageUpgrade, KindService, KindSysctl, KindTimeSync, KindSSHKeys, KindFirewall},
			auth.RoleOperator, false, nil},
		{"user", []ActionKind{KindService, KindUser}, auth.RoleAdmin, true, []ActionKind{KindUser}},
		{"sudo", []ActionKind{KindSudo}, auth.RoleAdmin, true, []ActionKind{KindSudo}},
		{"user and sudo twice", []ActionKind{KindUser, KindSudo, KindUser}, auth.RoleAdmin, true, []ActionKind{KindUser, KindSudo}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := RequirementFor(tc.kinds)
			if r.MinRole != tc.role || r.FreshMFA != tc.fresh || !slices.Equal(r.Kinds, tc.why) {
				t.Fatalf("got %+v", r)
			}
		})
	}
}

func TestPlanKindsSkipsSkippedSteps(t *testing.T) {
	p := Plan{Servers: []PlannedServer{
		{ServerName: "a", Steps: []PlannedStep{{Kind: KindService}, {Kind: KindUser, Skipped: true}}},
		{ServerName: "b", Skipped: true, Steps: []PlannedStep{{Kind: KindSudo}}},
		{ServerName: "c", Steps: []PlannedStep{{Kind: KindService}, {Kind: KindSSHKeys}}},
	}}
	if got := p.kinds(); !slices.Equal(got, []ActionKind{KindService, KindSSHKeys}) {
		t.Fatalf("kinds %v", got)
	}
	p.Servers[0].Steps[1].Skipped = false
	if r := RequirementFor(p.kinds()); r.MinRole != auth.RoleAdmin || !r.FreshMFA {
		t.Fatalf("user step not counted: %+v", r)
	}
}
