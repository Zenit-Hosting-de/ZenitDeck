package playbooks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type failingAuditor struct {
	writeErr   error
	writeTxErr error
}

func (f failingAuditor) Write(context.Context, audit.Entry) error           { return f.writeErr }
func (f failingAuditor) WriteTx(context.Context, pgx.Tx, audit.Entry) error { return f.writeTxErr }

func TestDefinitionRejectsNULAndInvalidUTF8(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "pattern with NUL",
			raw:  `{"name":"p-nul","title":"T","parameters":[{"name":"u","type":"string","pattern":"a\u0000b"}],"steps":[{"id":"s1","name":"S","kind":"service","action":{"unit":"${u}","operation":"restart"}}]}`,
		},
		{
			name: "when fact with NUL",
			raw:  `{"name":"f-nul","title":"T","steps":[{"id":"s1","name":"S","kind":"service","when":{"facts":{"os_family":["debian\u0000"]}},"action":{"unit":"nginx.service","operation":"restart"}}]}`,
		},
		{
			name: "action value with NUL",
			raw:  `{"name":"a-nul","title":"T","steps":[{"id":"s1","name":"S","kind":"service","action":{"unit":"nginx\u0000.service","operation":"restart"}}]}`,
		},
		{
			name: "action key with NUL",
			raw:  `{"name":"k-nul","title":"T","steps":[{"id":"s1","name":"S","kind":"sysctl","action":{"values":{"vm.swap\u0000":"10"}}}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw), lim()); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestTruncateAndSanitize(t *testing.T) {
	got := truncate("ab\x00cd\xffef", 20)
	if strings.ContainsRune(got, 0) || !utf8.ValidString(got) || got != "abcd\uFFFDef" {
		t.Fatalf("truncate = %q", got)
	}
	cut := truncate("äöü", 3)
	if !utf8.ValidString(cut) || cut != "ä…" {
		t.Fatalf("truncate multibyte = %q", cut)
	}
	// FactsFrom strips NUL bytes.
	f := FactsFrom([]byte(`{"osId":"debian","osVersion":"12\u0000.1"}`), []byte(`{"packageManager":"apt\u0000"}`))
	if f["os_version"] != "12.1" || f["package_manager"] != "apt" {
		t.Fatalf("facts = %+v", f)
	}
	// Planner rejects NUL in target labels.
	p := &Planner{Limits: lim(), MaxServers: 10}
	d := Definition{Name: "x-test", Title: "T", Steps: []Step{{ID: "s1", Name: "S", Kind: KindService, Action: json.RawMessage(`{"unit":"a.service","operation":"restart"}`)}}}
	if _, _, err := p.Build(context.Background(), d, nil, rollout.Target{Labels: map[string]string{"env": "prod\x00"}}, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("NUL label: err = %v, want ErrInvalid", err)
	}
	// Executor resultJSON strips NUL bytes.
	x := &Executor{Limits: lim()}
	raw := x.resultJSON(testActionResultWithNUL())
	if strings.Contains(string(raw), `\u0000`) || strings.ContainsRune(string(raw), 0) {
		t.Fatalf("resultJSON kept NUL: %s", raw)
	}
}

func TestIntegrationAuditFailClosedAndRolloutLinkFailure(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srvID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status, inventory) VALUES ($1, 'web-1', 'online', '{"osId":"debian"}')`, srvID); err != nil {
		t.Fatal(err)
	}
	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'admin')`, userID); err != nil {
		t.Fatal(err)
	}
	actor := Actor{UserID: userID, Name: "alice\x00", IP: "192.0.2.1\x00"}
	allow := func(Requirement) error { return nil }
	def := `{"name":"fail-closed-pb","title":"FC","destructive":false,"steps":[{"id":"s1","name":"S","kind":"service","action":{"unit":"nginx.service","operation":"restart"}}]}`
	auditErr := errors.New("audit unavailable")

	// Failing WriteTx rolls back Create, Update, Delete, and Plan.
	ro := &fakeRollouts{x: &Executor{Store: sqlc.New(pool), Agents: &fakeAgent{connected: true}, Limits: lim(), ActionTimeout: time.Second}}
	svcFail, err := New(Deps{Pool: pool, Rollouts: ro, Audit: failingAuditor{writeErr: auditErr, writeTxErr: auditErr}, Log: log}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcFail.Create(ctx, actor, []byte(def)); !errors.Is(err, auditErr) {
		t.Fatalf("Create with failing audit: err = %v", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM playbooks WHERE name = 'fail-closed-pb'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("Create was not rolled back: count=%d err=%v", count, err)
	}

	// Create playbook with real auditor, then verify Update/Delete/Plan roll back on failing audit.
	svcOK, err := New(Deps{Pool: pool, Rollouts: ro, Audit: audit.New(pool, log), Log: log}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	pb, err := svcOK.Create(ctx, actor, []byte(def))
	if err != nil {
		t.Fatal(err)
	}
	if pb.CreatedBy != "alice" {
		t.Fatalf("created_by not sanitized: %q", pb.CreatedBy)
	}
	if _, err := svcFail.Update(ctx, actor, pb.ID, []byte(strings.Replace(def, `"FC"`, `"Changed"`, 1))); !errors.Is(err, auditErr) {
		t.Fatalf("Update with failing audit: err = %v", err)
	}
	if got, err := svcOK.Get(ctx, pb.ID); err != nil || got.Definition.Title != "FC" {
		t.Fatalf("Update was not rolled back: %+v %v", got, err)
	}
	if err := svcFail.Delete(ctx, actor, pb.ID); !errors.Is(err, auditErr) {
		t.Fatalf("Delete with failing audit: err = %v", err)
	}
	if _, err := svcOK.Get(ctx, pb.ID); err != nil {
		t.Fatalf("Delete was not rolled back: %v", err)
	}
	if _, err := svcFail.Plan(ctx, actor, pb.ID, nil, rollout.Target{ServerIDs: []uuid.UUID{srvID}}, false); !errors.Is(err, auditErr) {
		t.Fatalf("Plan with failing audit: err = %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM playbook_runs WHERE playbook_id = $1`, pb.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("Plan was not rolled back: count=%d err=%v", count, err)
	}

	// Run fails closed when audit Write fails.
	plan, err := svcOK.Plan(ctx, actor, pb.ID, nil, rollout.Target{ServerIDs: []uuid.UUID{srvID}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcFail.Run(ctx, actor, RunRequest{PlanID: plan.Row.ID, Authorize: allow}); !errors.Is(err, auditErr) {
		t.Fatalf("Run with failing audit: err = %v", err)
	}

	// If SetPlaybookRunRollout fails (e.g. unique index conflict on rollout_id),
	// the run row is marked failed rather than stuck in running.
	existingRun, err := svcOK.GetRun(ctx, plan.Row.ID)
	if err != nil || !existingRun.Row.RolloutID.Valid {
		t.Fatalf("expected linked rollout: %+v %v", existingRun, err)
	}
	plan2, err := svcOK.Plan(ctx, actor, pb.ID, nil, rollout.Target{ServerIDs: []uuid.UUID{srvID}}, false)
	if err != nil {
		t.Fatal(err)
	}
	dupRO := &fixedIDRollouts{id: existingRun.Row.RolloutID.UUID}
	svcDup, err := New(Deps{Pool: pool, Rollouts: dupRO, Audit: audit.New(pool, log), Log: log}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcDup.Run(ctx, actor, RunRequest{PlanID: plan2.Row.ID, Authorize: allow}); err == nil {
		t.Fatal("expected SetPlaybookRunRollout error")
	}
	got2, err := svcOK.GetRun(ctx, plan2.Row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Row.Status != RunFailed || !strings.Contains(got2.Row.Error, "failed to link rollout") {
		t.Fatalf("run after SetPlaybookRunRollout failure: status=%s err=%q", got2.Row.Status, got2.Row.Error)
	}

	// Non-destructive playbook does not require FreshMFA; destructive playbook does.
	plan3, err := svcOK.Plan(ctx, actor, pb.ID, nil, rollout.Target{ServerIDs: []uuid.UUID{srvID}}, false)
	if err != nil {
		t.Fatal(err)
	}
	var seen Requirement
	deny := func(r Requirement) error { seen = r; return ErrForbidden }
	if _, err := svcOK.Run(ctx, actor, RunRequest{PlanID: plan3.Row.ID, Authorize: deny}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v", err)
	}
	if seen.MinRole != auth.RoleOperator || seen.FreshMFA {
		t.Fatalf("non-destructive requirement = %+v", seen)
	}
}

type fixedIDRollouts struct{ id uuid.UUID }

func (f *fixedIDRollouts) StartPlaybook(context.Context, Actor, RolloutRequest) (uuid.UUID, error) {
	return f.id, nil
}
func (f *fixedIDRollouts) Get(_ context.Context, id uuid.UUID) (rollout.Rollout, error) {
	return rollout.Rollout{ID: id, Status: rollout.StatusRunning}, nil
}

func testActionResultWithNUL() *agentv1.ActionResult {
	return &agentv1.ActionResult{
		ActionId: "a1",
		Status:   agentv1.ResultStatus_RESULT_STATUS_ERROR,
		Error:    "boom\x00bad",
	}
}
