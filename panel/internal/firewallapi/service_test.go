package firewallapi

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func TestPolicyCoversEveryProcedure(t *testing.T) {
	pol := Policy()
	methods := apiv1.File_zenitdeck_api_v1_firewall_proto.Services().ByName("FirewallService").Methods()
	if len(pol) != methods.Len() {
		t.Fatalf("policy has %d entries, service %d methods", len(pol), methods.Len())
	}
	for i := 0; i < methods.Len(); i++ {
		proc := "/zenitdeck.api.v1.FirewallService/" + string(methods.Get(i).Name())
		a, ok := pol[proc]
		if !ok {
			t.Errorf("%s missing in Policy", proc)
			continue
		}
		if a.Public || a.AllowPending {
			t.Errorf("%s must require a full session", proc)
		}
		write := strings.Contains(proc, "Apply") && !strings.Contains(proc, "Status") && !strings.Contains(proc, "ListApplies") ||
			strings.Contains(proc, "Rollback") || strings.Contains(proc, "Create") || strings.Contains(proc, "Update") || strings.Contains(proc, "Delete")
		want := auth.RoleReadonly
		if write {
			want = auth.RoleOperator
		}
		if a.MinRole != want {
			t.Errorf("%s: MinRole %v, want %v", proc, a.MinRole, want)
		}
	}
}

type noJobs struct{}

func (noJobs) Enqueue(context.Context, sqlc.DBTX, string, any, jobs.EnqueueOptions) (jobs.Record, error) {
	return jobs.Record{}, errors.New("no jobs")
}
func (noJobs) Cancel(context.Context, uuid.UUID, string) (jobs.Record, error) {
	return jobs.Record{}, nil
}

func newUnitService(t *testing.T) (*Service, *memStore, *memAudit, *simAgent, uuid.UUID) {
	t.Helper()
	st := newMemStore()
	server := uuid.New()
	st.servers[server] = sqlc.Server{ID: server, Name: "web-1"}
	ag := &simAgent{server: server, connected: true}
	m, err := firewall.NewManager(testConfig(t), firewall.Deps{Store: st, Agent: ag, Jobs: noJobs{}, Log: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	al := &memAudit{}
	svc, err := NewService(nil, m, st, al, quietLog(), Options{FreshMFAWindow: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	// The unit tests never reach the transaction; fail loudly if they do.
	svc.inTx = func(context.Context, func(pgx.Tx) error) error { return errors.New("unexpected transaction") }
	return svc, st, al, ag, server
}

func protoRuleset(policy apiv1.FirewallPolicy, rules ...*apiv1.FirewallRule) *apiv1.FirewallRuleset {
	return &apiv1.FirewallRuleset{InputPolicy: policy, Rules: rules}
}

func sshRule() *apiv1.FirewallRule {
	return &apiv1.FirewallRule{Direction: apiv1.FirewallDirection_FIREWALL_DIRECTION_IN, Action: apiv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT,
		Protocol: apiv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, Ports: []*apiv1.FirewallPortRange{{From: 22}}}
}

// TestApplyGating checks the validation and dangerous action rules that run
// before anything is stored, and that every refusal is audited.
func TestApplyGating(t *testing.T) {
	lockout := protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP) // blocks SSH
	fresh := auth.Principal{UserID: uuid.New(), Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()}
	stale := fresh
	stale.MFAAt = time.Now().Add(-time.Hour)
	tests := []struct {
		name       string
		p          auth.Principal
		req        func(server uuid.UUID) *apiv1.ApplyFirewallRequest
		offline    bool
		code       connect.Code
		auditRes   string
		wantDetail string
	}{
		{"invalid server id", fresh, func(uuid.UUID) *apiv1.ApplyFirewallRequest { return &apiv1.ApplyFirewallRequest{ServerId: "x"} },
			false, connect.CodeInvalidArgument, "", ""},
		{"unknown server", fresh, func(uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: uuid.NewString(), Ruleset: lockout}
		}, false, connect.CodeNotFound, audit.ResultError, ""},
		{"no ruleset", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String()}
		},
			false, connect.CodeInvalidArgument, audit.ResultError, ""},
		{"ruleset and template", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: lockout, TemplateName: "web"}
		}, false, connect.CodeInvalidArgument, audit.ResultError, ""},
		{"invalid rule", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			r := sshRule()
			r.Sources = []string{"10.0.0.1/8"}
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, r)}
		}, false, connect.CodeInvalidArgument, audit.ResultError, ""},
		{"unknown template", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), TemplateName: "web"}
		}, false, connect.CodeNotFound, audit.ResultError, ""},
		{"rollback too short", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, sshRule()), RollbackAfterSeconds: 5}
		}, false, connect.CodeInvalidArgument, audit.ResultError, ""},
		{"agent offline", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, sshRule())}
		}, true, connect.CodeFailedPrecondition, audit.ResultError, ""},
		{"warnings without force", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: lockout, ConfirmName: "web-1"}
		}, false, connect.CodeFailedPrecondition, audit.ResultDenied, "ruleset"},
		{"warnings wrong name", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: lockout, Force: true, ConfirmName: "web-2"}
		}, false, connect.CodeFailedPrecondition, audit.ResultDenied, "warnings"},
		{"warnings stale second factor", stale, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: lockout, Force: true, ConfirmName: "web-1"}
		}, false, connect.CodePermissionDenied, audit.ResultDenied, "diff"},
		{"expected hash mismatch", fresh, func(s uuid.UUID) *apiv1.ApplyFirewallRequest {
			return &apiv1.ApplyFirewallRequest{ServerId: s.String(), Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, sshRule()), ExpectedCurrentHash: "abc"}
		}, false, connect.CodeFailedPrecondition, audit.ResultDenied, "previous_ruleset"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, al, ag, server := newUnitService(t)
			ag.connected = !tc.offline
			ctx := auth.WithPrincipal(context.Background(), tc.p)
			_, err := svc.ApplyFirewall(ctx, connect.NewRequest(tc.req(server)))
			if connect.CodeOf(err) != tc.code {
				t.Fatalf("code %v (%v), want %v", connect.CodeOf(err), err, tc.code)
			}
			e := al.last()
			if e.Result != tc.auditRes {
				t.Fatalf("audit result %q, want %q (%+v)", e.Result, tc.auditRes, e)
			}
			if tc.auditRes != "" && (e.Action != "firewall.apply" || e.Actor != "alice") {
				t.Fatalf("audit entry %+v", e)
			}
			if tc.wantDetail != "" {
				if _, ok := e.Details[tc.wantDetail]; !ok {
					t.Fatalf("audit details lack %q: %v", tc.wantDetail, e.Details)
				}
			}
			if ag.applies != 0 {
				t.Fatal("agent received an apply")
			}
		})
	}
}

func TestPlanFirewall(t *testing.T) {
	svc, _, _, _, server := newUnitService(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Username: "carol", Role: auth.RoleReadonly})
	res, err := svc.PlanFirewall(ctx, connect.NewRequest(&apiv1.PlanFirewallRequest{ServerId: server.String(),
		Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP)}))
	if err != nil {
		t.Fatal(err)
	}
	m := res.Msg
	if !m.GetRequiresConfirmation() || len(m.GetWarnings()) != 1 || m.GetWarnings()[0].GetCode() != "ssh_blocked" ||
		m.GetWarnings()[0].GetSeverity() != apiv1.FirewallWarningSeverity_FIREWALL_WARNING_SEVERITY_BLOCKED {
		t.Fatalf("warnings %v", m.GetWarnings())
	}
	if !m.GetCurrentKnown() || m.GetBackend() != "nftables" || m.GetRulesetHash() == "" || m.GetDiff().GetUnchanged() {
		t.Fatalf("plan %v", m)
	}
	res, err = svc.PlanFirewall(ctx, connect.NewRequest(&apiv1.PlanFirewallRequest{ServerId: server.String(),
		Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, sshRule())}))
	if err != nil || res.Msg.GetRequiresConfirmation() || len(res.Msg.GetRuleset().GetRules()[0].GetId()) == 0 {
		t.Fatalf("plan with ssh: %v %v", err, res)
	}
}

func TestRulesetProtoRoundTrip(t *testing.T) {
	in := &apiv1.FirewallRuleset{InputPolicy: apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, ForwardPolicy: apiv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT,
		Rules: []*apiv1.FirewallRule{{Id: "ssh", Direction: apiv1.FirewallDirection_FIREWALL_DIRECTION_IN, Action: apiv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT,
			Protocol: apiv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, Ports: []*apiv1.FirewallPortRange{{From: 22}, {From: 2379, To: 2380}},
			Sources: []string{"10.0.0.0/8"}, Interface: "eth0", Comment: "admins", Log: true},
			{Id: "out", Direction: apiv1.FirewallDirection_FIREWALL_DIRECTION_OUT, Action: apiv1.FirewallVerdict_FIREWALL_VERDICT_REJECT,
				Protocol: apiv1.FirewallProtocol_FIREWALL_PROTOCOL_ICMP, Destinations: []string{"2001:db8::1"}}}}
	rs, err := rulesetFromProto(in)
	if err != nil {
		t.Fatal(err)
	}
	n, err := firewall.Normalize(rs, firewall.DefaultConfig().Limits())
	if err != nil {
		t.Fatal(err)
	}
	back, err := rulesetFromProto(rulesetToProto(&n))
	if err != nil {
		t.Fatal(err)
	}
	if !back.Equal(n) {
		t.Fatalf("round trip:\n%s\n%s", n.JSON(), back.JSON())
	}
	bad := []*apiv1.FirewallRuleset{
		nil,
		{InputPolicy: 9},
		{InputPolicy: apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, Rules: []*apiv1.FirewallRule{{}}},
		{InputPolicy: apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, Rules: []*apiv1.FirewallRule{{Direction: 1, Action: 1, Protocol: 1, Ports: []*apiv1.FirewallPortRange{{From: 70000}}}}},
	}
	for i, b := range bad {
		if _, err := rulesetFromProto(b); err == nil {
			t.Errorf("bad ruleset %d accepted", i)
		}
	}
}

func TestHardeningAndConcurrency(t *testing.T) {
	// Constructor rejects missing collaborators or non-positive FreshMFAWindow.
	if _, err := NewService(nil, nil, nil, nil, quietLog(), Options{FreshMFAWindow: time.Minute}); err == nil {
		t.Fatal("missing collaborators must error")
	}

	svc, st, al, ag, server := newUnitService(t)
	if _, err := NewService(nil, svc.m, st, al, quietLog(), Options{FreshMFAWindow: 0}); err == nil {
		t.Fatal("non-positive FreshMFAWindow must error")
	}
	// nil pool fails cleanly instead of panicking if inTx is invoked.
	nilPoolSvc, err := NewService(nil, svc.m, st, al, quietLog(), Options{FreshMFAWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := nilPoolSvc.inTx(context.Background(), func(pgx.Tx) error { return nil }); err == nil {
		t.Fatal("nil pool inTx must error")
	}

	// RBAC defense-in-depth: readonly denied on all mutating procedures.
	roCtx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "ro", Role: auth.RoleReadonly})
	lockout := protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP)
	if _, err := svc.ApplyFirewall(roCtx, connect.NewRequest(&apiv1.ApplyFirewallRequest{ServerId: server.String(), Ruleset: lockout})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly apply: %v", err)
	}
	if _, err := svc.RollbackFirewall(roCtx, connect.NewRequest(&apiv1.RollbackFirewallRequest{ServerId: server.String(), ApplyId: uuid.NewString()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly rollback: %v", err)
	}
	if _, err := svc.CreateTemplate(roCtx, connect.NewRequest(&apiv1.CreateFirewallTemplateRequest{Name: "t", Ruleset: lockout})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly create template: %v", err)
	}
	if _, err := svc.UpdateTemplate(roCtx, connect.NewRequest(&apiv1.UpdateFirewallTemplateRequest{Id: uuid.NewString(), Name: "t", Ruleset: lockout})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly update template: %v", err)
	}
	if _, err := svc.DeleteTemplate(roCtx, connect.NewRequest(&apiv1.DeleteFirewallTemplateRequest{Id: uuid.NewString()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("readonly delete template: %v", err)
	}
	if e := al.last(); e.Result != audit.ResultDenied {
		t.Fatalf("expected denied audit entry, got %+v", e)
	}

	// Non-dangerous API token refused on forced apply with lockout warnings even with fresh MFAAt.
	freshOp := auth.Principal{UserID: uuid.New(), Username: "op", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()}
	tokCtx := auth.WithAPIToken(auth.WithPrincipal(context.Background(), freshOp), auth.APITokenInfo{Dangerous: false})
	if _, err := svc.ApplyFirewall(tokCtx, connect.NewRequest(&apiv1.ApplyFirewallRequest{
		ServerId: server.String(), Ruleset: lockout, Force: true, ConfirmName: "web-1",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("non-dangerous token allowed: %v", err)
	}

	// Empty server name fails closed on forced apply with lockout warnings.
	emptySrv := uuid.New()
	st.mu.Lock()
	st.servers[emptySrv] = sqlc.Server{ID: emptySrv, Name: ""}
	st.mu.Unlock()
	opCtx := auth.WithPrincipal(context.Background(), freshOp)
	if _, err := svc.ApplyFirewall(opCtx, connect.NewRequest(&apiv1.ApplyFirewallRequest{
		ServerId: emptySrv.String(), Ruleset: lockout, Force: true, ConfirmName: "",
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("empty server name must fail closed: %v", err)
	}
	if ag.applies != 0 {
		t.Fatal("agent received unexpected apply")
	}

	// ListApplies rejects limit > 200.
	if _, err := svc.ListApplies(roCtx, connect.NewRequest(&apiv1.ListFirewallAppliesRequest{ServerId: server.String(), Limit: 201})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("limit 201: %v", err)
	}

	// Concurrent plans and gated applies under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := svc.PlanFirewall(roCtx, connect.NewRequest(&apiv1.PlanFirewallRequest{
					ServerId: server.String(), Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, sshRule()),
				})); err != nil {
					t.Errorf("PlanFirewall: %v", err)
				}
				if _, err := svc.ApplyFirewall(roCtx, connect.NewRequest(&apiv1.ApplyFirewallRequest{
					ServerId: server.String(), Ruleset: lockout,
				})); connect.CodeOf(err) != connect.CodePermissionDenied {
					t.Errorf("ApplyFirewall readonly: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
