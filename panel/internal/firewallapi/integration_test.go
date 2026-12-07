package firewallapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "timescale/timescaledb:2.17.2-pg16",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("database container not available: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}
	return pool
}

// TestIntegrationFirewall runs templates CRUD, apply (through the job engine,
// reconnect and confirmation with a simulated agent), the one-apply-per-server
// rule, reverting a confirmed apply and the audit trail against PostgreSQL.
func TestIntegrationFirewall(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	log := quietLog()
	q := sqlc.New(pool)

	server := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'web-1', 'online')`, server); err != nil {
		t.Fatal(err)
	}
	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'operator')`, userID); err != nil {
		t.Fatal(err)
	}

	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval.Duration = 100 * time.Millisecond
	jcfg.WatchPollInterval.Duration = 100 * time.Millisecond
	engine, err := jobs.New(pool, jcfg, log)
	if err != nil {
		t.Fatal(err)
	}
	conns := updates.NewConnections()
	ag := &simAgent{server: server, connected: true, conns: conns}
	al := audit.New(pool, log)
	m, err := firewall.NewManager(testConfig(t), firewall.Deps{Store: q, Agent: ag, Jobs: engine, Conns: conns, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Register(engine); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(pool, m, q, al, log, Options{FreshMFAWindow: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = engine.Run(runCtx); close(done) }()
	t.Cleanup(func() { stop(); <-done })

	uctx := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})

	// Templates CRUD.
	web := protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP, sshRule(), &apiv1.FirewallRule{
		Direction: apiv1.FirewallDirection_FIREWALL_DIRECTION_IN, Action: apiv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT,
		Protocol: apiv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, Ports: []*apiv1.FirewallPortRange{{From: 80}, {From: 443}}, Comment: "http(s)"})
	ct, err := svc.CreateTemplate(uctx, connect.NewRequest(&apiv1.CreateFirewallTemplateRequest{Name: "webserver", Description: "HTTP + SSH", Ruleset: web}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateTemplate(uctx, connect.NewRequest(&apiv1.CreateFirewallTemplateRequest{Name: "webserver", Ruleset: web})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate template: %v", err)
	}
	tmp, err := svc.CreateTemplate(uctx, connect.NewRequest(&apiv1.CreateFirewallTemplateRequest{Name: "tmp", Ruleset: web}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateTemplate(uctx, connect.NewRequest(&apiv1.UpdateFirewallTemplateRequest{Id: tmp.Msg.GetTemplate().GetId(), Name: "tmp 2",
		Ruleset: protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_ACCEPT)})); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteTemplate(uctx, connect.NewRequest(&apiv1.DeleteFirewallTemplateRequest{Id: tmp.Msg.GetTemplate().GetId()})); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteTemplate(uctx, connect.NewRequest(&apiv1.DeleteFirewallTemplateRequest{Id: tmp.Msg.GetTemplate().GetId()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("delete twice: %v", err)
	}
	lt, err := svc.ListTemplates(uctx, connect.NewRequest(&apiv1.ListFirewallTemplatesRequest{}))
	if err != nil || len(lt.Msg.GetTemplates()) != 1 || lt.Msg.GetTemplates()[0].GetName() != "webserver" ||
		len(lt.Msg.GetTemplates()[0].GetRuleset().GetRules()) != 2 {
		t.Fatalf("templates %v %v", lt, err)
	}
	_ = ct

	// Apply the template: no warnings, confirmed after the reconnect.
	ar, err := svc.ApplyFirewall(uctx, connect.NewRequest(&apiv1.ApplyFirewallRequest{ServerId: server.String(), TemplateName: "webserver"}))
	if err != nil {
		t.Fatal(err)
	}
	first := waitApply(t, svc, ar.Msg.GetApplyId())
	if first.GetState() != apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_CONFIRMED || first.GetTemplateName() != "webserver" ||
		first.GetJobId() != ar.Msg.GetJobId() || first.GetRollbackAfterSeconds() != 60 {
		t.Fatalf("first apply %v", first)
	}
	if ag.active() == nil || len(ag.active().Rules) != 2 {
		t.Fatal("ruleset not active on the agent")
	}

	// GetFirewall shows the managed ruleset and the latest apply.
	gf, err := svc.GetFirewall(uctx, connect.NewRequest(&apiv1.GetFirewallRequest{ServerId: server.String()}))
	if err != nil || !gf.Msg.GetManaged() || gf.Msg.GetLatestApply().GetId() != first.GetId() || gf.Msg.GetRulesetHash() != first.GetRulesetHash() {
		t.Fatalf("get firewall %v %v", gf, err)
	}

	// A ruleset that locks out SSH needs force + name + fresh 2FA.
	lock := protoRuleset(apiv1.FirewallPolicy_FIREWALL_POLICY_DROP)
	if _, err := svc.ApplyFirewall(uctx, connect.NewRequest(&apiv1.ApplyFirewallRequest{ServerId: server.String(), Ruleset: lock})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("lockout without force: %v", err)
	}
	ar2, err := svc.ApplyFirewall(uctx, connect.NewRequest(&apiv1.ApplyFirewallRequest{ServerId: server.String(), Ruleset: lock,
		Force: true, ConfirmName: "web-1", RollbackAfterSeconds: 120, ExpectedCurrentHash: first.GetRulesetHash()}))
	if err != nil {
		t.Fatal(err)
	}
	if len(ar2.Msg.GetWarnings()) == 0 {
		t.Fatal("warnings not returned")
	}
	second := waitApply(t, svc, ar2.Msg.GetApplyId())
	if second.GetState() != apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_CONFIRMED || second.GetPreviousRuleset() == nil ||
		len(second.GetPreviousRuleset().GetRules()) != 2 || len(second.GetWarnings()) == 0 {
		t.Fatalf("second apply %v", second)
	}

	// Only one apply per server at a time.
	server2 := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'web-2', 'online')`, server2); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO firewall_applies (id, server_id, ruleset, ruleset_hash, rollback_after_seconds)
		VALUES ($1, $2, '{"input_policy":"accept","rules":[]}', 'x', 60)`, uuid.New(), server2); err != nil {
		t.Fatal(err)
	}
	_, err = svc.ApplyFirewall(uctx, connect.NewRequest(&apiv1.ApplyFirewallRequest{ServerId: server2.String(), TemplateName: "webserver"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "in progress") {
		t.Fatalf("concurrent apply: %v", err)
	}

	// Revert the latest confirmed apply: a new apply with the previous ruleset.
	list, err := svc.ListApplies(uctx, connect.NewRequest(&apiv1.ListFirewallAppliesRequest{ServerId: server.String()}))
	if err != nil {
		t.Fatal(err)
	}
	latest := list.Msg.GetApplies()[0]
	rb, err := svc.RollbackFirewall(uctx, connect.NewRequest(&apiv1.RollbackFirewallRequest{ServerId: server.String(), ApplyId: latest.GetId(),
		Force: true, ConfirmName: "web-1"}))
	if err != nil {
		t.Fatal(err)
	}
	rev := waitApply(t, svc, rb.Msg.GetRevertApplyId())
	if rev.GetState() != apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_CONFIRMED || rev.GetRevertsApplyId() != latest.GetId() {
		t.Fatalf("revert %v", rev)
	}
	// Reverting an older apply is refused.
	if _, err := svc.RollbackFirewall(uctx, connect.NewRequest(&apiv1.RollbackFirewallRequest{ServerId: server.String(), ApplyId: first.GetId()})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("revert old apply: %v", err)
	}

	// Audit: every write is recorded with the full ruleset and the chain is intact.
	rows, err := pool.Query(ctx, `SELECT action, result, details FROM audit_log WHERE action LIKE 'firewall.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for rows.Next() {
		var action, result string
		var details []byte
		if err := rows.Scan(&action, &result, &details); err != nil {
			t.Fatal(err)
		}
		counts[action+":"+result]++
		if action == "firewall.apply" && result == audit.ResultOK {
			var d map[string]json.RawMessage
			if err := json.Unmarshal(details, &d); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"ruleset", "previous_ruleset", "diff", "warnings", "apply_id", "job_id"} {
				if _, ok := d[k]; !ok {
					t.Errorf("apply audit lacks %q: %s", k, details)
				}
			}
		}
	}
	rows.Close()
	for _, k := range []string{"firewall.template.create:ok", "firewall.template.create:error", "firewall.template.update:ok",
		"firewall.template.delete:ok", "firewall.template.delete:error", "firewall.apply:ok", "firewall.apply:denied", "firewall.rollback:ok", "firewall.rollback:denied"} {
		if counts[k] == 0 {
			t.Errorf("no audit entry %s (have %v)", k, counts)
		}
	}
	if broken, err := al.Verify(ctx); err != nil || broken != 0 {
		t.Fatalf("audit chain broken at %d: %v", broken, err)
	}
}

func waitApply(t *testing.T, svc *Service, id string) *apiv1.FirewallApply {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, err := svc.GetApplyStatus(context.Background(), connect.NewRequest(&apiv1.GetApplyStatusRequest{ApplyId: id}))
		if err != nil {
			t.Fatal(err)
		}
		switch res.Msg.GetApply().GetState() {
		case apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_PLANNED, apiv1.FirewallApplyState_FIREWALL_APPLY_STATE_APPLIED:
		default:
			return res.Msg.GetApply()
		}
		if time.Now().After(deadline) {
			t.Fatalf("apply %s still %v", id, res.Msg.GetApply().GetState())
		}
		time.Sleep(50 * time.Millisecond)
	}
}
