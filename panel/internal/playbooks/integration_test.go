package playbooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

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
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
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

// fakeRollouts runs the per server executor synchronously instead of a
// staged rollout.
type fakeRollouts struct {
	x       *Executor
	reqs    []RolloutRequest
	status  rollout.Status
	failErr error
}

func (f *fakeRollouts) StartPlaybook(ctx context.Context, a Actor, r RolloutRequest) (uuid.UUID, error) {
	if f.failErr != nil {
		return uuid.Nil, f.failErr
	}
	f.reqs = append(f.reqs, r)
	f.status = rollout.StatusSucceeded
	for _, id := range r.ServerIDs {
		if _, err := f.x.RunServer(ctx, ServerPayload{RunID: r.RunID, ServerID: id, RequestedBy: a.Name}, nil); err != nil {
			f.status = rollout.StatusFailed
		}
	}
	return uuid.New(), nil
}

func (f *fakeRollouts) Get(_ context.Context, id uuid.UUID) (rollout.Rollout, error) {
	return rollout.Rollout{ID: id, Status: f.status}, nil
}

func TestIntegrationPlaybooks(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	deb, rocky := uuid.New(), uuid.New()
	for _, s := range []struct {
		id        uuid.UUID
		name, inv string
	}{{deb, "deb-1", `{"osId":"debian","osVersion":"12"}`}, {rocky, "rocky-1", `{"osId":"rocky"}`}} {
		if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status, inventory) VALUES ($1, $2, 'online', $3)`, s.id, s.name, s.inv); err != nil {
			t.Fatal(err)
		}
	}
	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'admin')`, userID); err != nil {
		t.Fatal(err)
	}
	actor := Actor{UserID: userID, Name: "alice", IP: "192.0.2.1"}
	allow := func(Requirement) error { return nil }
	agent := &fakeAgent{connected: true, fail: map[string]string{"b.service": "unit b failed"}}
	x := &Executor{Store: q, Agents: agent, Limits: lim(), ActionTimeout: time.Second}
	ro := &fakeRollouts{x: x}
	svc, err := New(Deps{Pool: pool, Rollouts: ro, Audit: audit.New(pool, log), Log: log}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	def := `{"name":"restart-web","title":"Web neu starten","destructive":true,
	  "parameters":[{"name":"unit","type":"string","default":"a.service","pattern":"[a-z.-]+"}],
	  "steps":[
	    {"id":"debian-only","name":"Debian","kind":"service","when":{"facts":{"os_family":["debian"]}},"action":{"unit":"${unit}","operation":"restart"}},
	    {"id":"b","name":"B","kind":"service","continue_on_error":true,"action":{"unit":"b.service","operation":"restart"}},
	    {"id":"sysctl","name":"Sysctl","kind":"sysctl","action":{"values":{"vm.swappiness":"10"}}}
	  ]}`

	// CRUD.
	if _, err := svc.Create(ctx, actor, []byte(strings.Replace(def, "restart-web", "server-haerten", 1))); !errors.Is(err, ErrConflict) {
		t.Fatalf("builtin name: %v", err)
	}
	if _, err := svc.Create(ctx, actor, []byte(`{"name":"x"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid: %v", err)
	}
	pb, err := svc.Create(ctx, actor, []byte(def))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, actor, []byte(def)); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	pb, err = svc.Update(ctx, actor, pb.ID, []byte(strings.Replace(def, "Web neu starten", "Web-Neustart", 1)))
	if err != nil || pb.Definition.Title != "Web-Neustart" {
		t.Fatalf("update: %v %q", err, pb.Definition.Title)
	}
	if _, err := svc.Update(ctx, actor, BuiltinID("server-haerten"), []byte(def)); !errors.Is(err, ErrConflict) {
		t.Fatalf("update builtin: %v", err)
	}
	list, err := svc.List(ctx)
	if err != nil || len(list) != 4 {
		t.Fatalf("list: %v %d", err, len(list))
	}

	// Plan + run.
	plan, err := svc.Plan(ctx, actor, pb.ID, []byte(`{}`), rollout.Target{ServerIDs: []uuid.UUID{deb, rocky}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Plan.RunServers()) != 2 || !plan.Plan.Servers[1].Steps[0].Skipped {
		t.Fatalf("plan: %+v", plan.Plan)
	}
	if _, err := svc.Run(ctx, actor, RunRequest{PlanID: plan.Row.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("destructive without confirm: %v", err)
	}
	ro.failErr = rollout.ErrConflict
	if _, err := svc.Run(ctx, actor, RunRequest{PlanID: plan.Row.ID, ConfirmName: "restart-web", Authorize: allow}); !errors.Is(err, rollout.ErrConflict) {
		t.Fatalf("rollout conflict: %v", err)
	}
	if r, _ := svc.GetRun(ctx, plan.Row.ID); r.Row.Status != RunPlanned || len(r.Steps) != 0 {
		t.Fatalf("not reverted: %s %d", r.Row.Status, len(r.Steps))
	}
	ro.failErr = nil
	if _, err := svc.Run(ctx, actor, RunRequest{PlanID: plan.Row.ID, ConfirmName: "restart-web", Authorize: nil}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("run without authorization check: %v", err)
	}
	var seen Requirement
	deny := func(r Requirement) error { seen = r; return fmt.Errorf("%w: no", ErrForbidden) }
	if _, err := svc.Run(ctx, actor, RunRequest{PlanID: plan.Row.ID, ConfirmName: "restart-web", Authorize: deny}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("denied run: %v", err)
	}
	if seen.MinRole != auth.RoleOperator || seen.FreshMFA {
		t.Fatalf("requirement of service/sysctl steps: %+v", seen)
	}
	if r, _ := svc.GetRun(ctx, plan.Row.ID); r.Row.Status != RunPlanned || len(r.Steps) != 0 {
		t.Fatalf("denied run changed the plan: %s %d", r.Row.Status, len(r.Steps))
	}
	rid, err := svc.Run(ctx, actor, RunRequest{PlanID: plan.Row.ID, ConfirmName: "restart-web", Authorize: allow})
	if err != nil || rid == uuid.Nil {
		t.Fatal(err)
	}
	if _, err := svc.Run(ctx, actor, RunRequest{PlanID: plan.Row.ID, ConfirmName: "restart-web", Authorize: allow}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second run: %v", err)
	}
	run, err := svc.GetRun(ctx, plan.Row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Row.Status != RunSucceeded || !run.Row.RolloutID.Valid || len(run.Steps) != 6 {
		t.Fatalf("run: %s %v %d", run.Row.Status, run.Row.RolloutID, len(run.Steps))
	}
	got := map[string]string{}
	for _, s := range run.Steps {
		got[s.ServerName+"/"+s.StepID] = s.Status
	}
	want := map[string]string{
		"deb-1/debian-only": StepSucceeded, "deb-1/b": StepFailedIgnored, "deb-1/sysctl": StepSucceeded,
		"rocky-1/debian-only": StepSkipped, "rocky-1/b": StepFailedIgnored, "rocky-1/sysctl": StepSucceeded,
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %s, want %s (all: %v)", k, got[k], v, got)
		}
	}
	runs, err := svc.ListRuns(ctx, pb.ID, 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("list runs: %v %d", err, len(runs))
	}

	// Expiry.
	plan2, err := svc.Plan(ctx, actor, pb.ID, nil, rollout.Target{ServerIDs: []uuid.UUID{deb}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playbook_runs SET expires_at = now() - interval '1 hour' WHERE id = $1`, plan2.Row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Run(ctx, actor, RunRequest{PlanID: plan2.Row.ID, ConfirmName: "restart-web", Authorize: allow}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired: %v", err)
	}
	if err := svc.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := q.GetPlaybookRun(ctx, plan2.Row.ID); r.Status != RunExpired {
		t.Fatalf("status %s, want expired", r.Status)
	}

	// Delete keeps the history.
	if err := svc.Delete(ctx, actor, pb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetRun(ctx, plan.Row.ID); err != nil {
		t.Fatalf("history gone: %v", err)
	}

	// Audit trail with results.
	rows, err := pool.Query(ctx, `SELECT action, result FROM audit_log WHERE action LIKE 'playbook.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var trail []string
	for rows.Next() {
		var a, r string
		if err := rows.Scan(&a, &r); err != nil {
			t.Fatal(err)
		}
		trail = append(trail, a+":"+r)
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	wantTrail := "playbook.create:denied,playbook.create:denied,playbook.create:ok,playbook.create:denied,playbook.update:ok," +
		"playbook.update:denied,playbook.plan:ok,playbook.run:denied,playbook.run:denied,playbook.run:denied,playbook.run:denied,playbook.run:ok,playbook.run:denied," +
		"playbook.plan:ok,playbook.run:denied,playbook.delete:ok"
	if strings.Join(trail, ",") != wantTrail {
		t.Fatalf("audit trail:\n%s\nwant\n%s", strings.Join(trail, ","), wantTrail)
	}
}
