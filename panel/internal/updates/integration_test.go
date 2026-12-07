package updates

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
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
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
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}
	return pool
}

// TestIntegrationInstallEndToEnd runs InstallUpdates through the real job
// engine, store and audit log with a fake agent, and follows it with WatchJob.
func TestIntegrationInstallEndToEnd(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	log := quietLog()
	q := sqlc.New(pool)

	srv := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status, inventory) VALUES ($1, 'web-1', 'online', $2)`,
		srv, inventoryJSON(time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'admin')`, userID); err != nil {
		t.Fatal(err)
	}

	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval.Duration = 200 * time.Millisecond
	jcfg.WatchPollInterval.Duration = 200 * time.Millisecond
	engine, err := jobs.New(pool, jcfg, log)
	if err != nil {
		t.Fatal(err)
	}
	agent := newFakeAgent()
	agent.setConnected(srv, true)
	router := NewProgressRouter()
	agent.router = router
	agent.progress = []*agentv1.ActionProgress{{Message: "Unpacking openssl", Percent: 50}}
	agent.respond = standardResponder(false, &agentv1.UpgradeReport{Upgraded: []string{"openssl"}})
	al := audit.New(pool, log)

	runner, err := NewRunner(RunnerDeps{Store: q, Agents: agent, Jobs: engine, Audit: al, Progress: router, Log: log}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Register(engine); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(pool, q, engine, agent, al, log, DefaultConfig(), ServiceOptions{FreshMFAWindow: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = engine.Run(runCtx); close(done) }()
	t.Cleanup(func() { stop(); <-done })

	uctx := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})

	// Refresh first: cached state appears in ListUpdates.
	rr, err := svc.RefreshUpdates(uctx, connect.NewRequest(&apiv1.RefreshUpdatesRequest{ServerId: srv.String()}))
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, svc, rr.Msg.GetJobId())
	lu, err := svc.ListUpdates(uctx, connect.NewRequest(&apiv1.ListUpdatesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if s := lu.Msg.GetServers(); len(s) != 1 || s[0].GetTotalCount() != 2 || s[0].GetSecurityCount() != 1 || s[0].GetManager() != "apt" ||
		s[0].GetUpdates()[0].GetName() != "openssl" || s[0].GetRefreshedAt() == nil {
		t.Fatalf("list updates = %v", s)
	}

	// Install with watch.
	ir, err := svc.InstallUpdates(uctx, connect.NewRequest(&apiv1.InstallUpdatesRequest{
		ServerId: srv.String(), Mode: apiv1.InstallMode_INSTALL_MODE_SECURITY, RebootPolicy: apiv1.RebootPolicy_REBOOT_POLICY_NEVER,
	}))
	if err != nil {
		t.Fatal(err)
	}
	var events []*apiv1.JobEvent
	wctx, wcancel := context.WithTimeout(ctx, 20*time.Second)
	defer wcancel()
	if err := svc.watchJob(wctx, &apiv1.WatchJobRequest{JobId: ir.Msg.GetJobId()}, func(ev *apiv1.JobEvent) error {
		events = append(events, ev)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	final := events[len(events)-1]
	if final.GetState() != apiv1.JobState_JOB_STATE_SUCCEEDED || final.GetResultJson() == "" {
		t.Fatalf("final event = %v", final)
	}
	sawProgress := false
	for _, ev := range events {
		if ev.GetMessage() == "Unpacking openssl" && ev.GetPercent() == 40 {
			sawProgress = true
		}
	}
	if !sawProgress {
		t.Fatalf("agent progress missing in %v", events)
	}
	lu, err = svc.ListUpdates(uctx, connect.NewRequest(&apiv1.ListUpdatesRequest{ServerIds: []string{srv.String()}, SummaryOnly: true}))
	if err != nil {
		t.Fatal(err)
	}
	if l := lu.Msg.GetServers()[0].GetLastUpgrade(); l.GetJobId() != ir.Msg.GetJobId() || l.GetUpgradedCount() != 1 ||
		l.GetStatus() != apiv1.UpgradeStatus_UPGRADE_STATUS_SUCCEEDED || l.GetRequestedBy() != "alice" {
		t.Fatalf("last upgrade = %v", l)
	}
	jl, err := svc.ListJobs(uctx, connect.NewRequest(&apiv1.ListJobsRequest{ServerId: srv.String(), PageSize: 1}))
	if err != nil || len(jl.Msg.GetJobs()) != 1 || jl.Msg.GetJobs()[0].GetId() != ir.Msg.GetJobId() || jl.Msg.GetNextPageToken() == "" {
		t.Fatalf("list jobs = %v, %v", jl, err)
	}
	jl2, err := svc.ListJobs(uctx, connect.NewRequest(&apiv1.ListJobsRequest{ServerId: srv.String(), PageToken: jl.Msg.GetNextPageToken()}))
	if err != nil || len(jl2.Msg.GetJobs()) != 1 || jl2.Msg.GetJobs()[0].GetId() != rr.Msg.GetJobId() || jl2.Msg.GetNextPageToken() != "" {
		t.Fatalf("list jobs page 2 = %v, %v", jl2, err)
	}

	// Scheduled install, then cancel it.
	sr, err := svc.InstallUpdates(uctx, connect.NewRequest(&apiv1.InstallUpdatesRequest{
		ServerId: srv.String(), Mode: apiv1.InstallMode_INSTALL_MODE_ALL, RebootPolicy: apiv1.RebootPolicy_REBOOT_POLICY_NEVER,
		ScheduleAt: timestampIn(time.Hour),
	}))
	if err != nil {
		t.Fatal(err)
	}
	cr, err := svc.CancelJob(uctx, connect.NewRequest(&apiv1.CancelJobRequest{JobId: sr.Msg.GetJobId()}))
	if err != nil || cr.Msg.GetJob().GetState() != apiv1.JobState_JOB_STATE_CANCELED {
		t.Fatalf("cancel = %v, %v", cr, err)
	}

	// Audit chain contains the API calls and job outcomes and is intact.
	var actions []string
	rows, err := pool.Query(ctx, `SELECT action || ':' || result FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, a)
	}
	want := []string{"updates.refresh:ok", "updates.install:ok", "updates.install.finished:ok", "updates.install:ok", "job.cancel:ok"}
	if len(actions) != len(want) {
		t.Fatalf("audit = %v, want %v", actions, want)
	}
	for i := range want {
		if actions[i] != want[i] {
			t.Fatalf("audit = %v, want %v", actions, want)
		}
	}
	if broken, err := al.Verify(ctx); err != nil || broken != 0 {
		t.Fatalf("audit chain broken at %d: %v", broken, err)
	}
}

// TestIntegrationShutdownDuringJob shuts the job engine down while an
// install (lease policy fail) or refresh (lease policy requeue) job waits for
// its agent action. As in App.Serve, the agent connections are closed only
// after the engine stopped: the jobs end as "outcome unknown" or are released
// to the queue, never with "agent disconnected".
func TestIntegrationShutdownDuringJob(t *testing.T) {
	pool := startDB(t)
	log := quietLog()
	q := sqlc.New(pool)
	tests := []struct {
		name      string
		kind      string
		payload   func(uuid.UUID) any
		wantState jobs.State
		wantError string
		wantEvent string
	}{
		{name: "install fails as outcome unknown", kind: KindInstall,
			payload: func(id uuid.UUID) any {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootNever, RequestedBy: "alice"}
			},
			wantState: jobs.StateFailed, wantError: jobs.ShutdownOutcomeUnknown, wantEvent: jobs.ShutdownOutcomeUnknown},
		{name: "refresh is released", kind: KindRefresh,
			payload:   func(id uuid.UUID) any { return RefreshPayload{ServerID: id} },
			wantState: jobs.StateQueued, wantEvent: jobs.ShutdownReleased},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			srv := uuid.New()
			if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status, inventory) VALUES ($1, $2, 'online', $3)`,
				srv, "srv-"+srv.String()[:8], inventoryJSON(time.Now().Add(-time.Hour))); err != nil {
				t.Fatal(err)
			}
			jcfg := jobs.DefaultConfig()
			jcfg.PollInterval.Duration = 100 * time.Millisecond
			jcfg.ShutdownGrace.Duration = 300 * time.Millisecond
			jcfg.NotifyChannel = "jobs_" + strings.ReplaceAll(srv.String()[:8], "-", "")
			engine, err := jobs.New(pool, jcfg, log)
			if err != nil {
				t.Fatal(err)
			}
			agent := newFakeAgent()
			agent.setConnected(srv, true)
			started := make(chan struct{}, 1)
			gatewayClosed := make(chan struct{})
			agent.respondCtx = func(ctx context.Context, _ uuid.UUID, _ *agentv1.PackageAction) (*agentv1.ActionResult, error) {
				started <- struct{}{}
				select { // the agent keeps working; the panel stops waiting
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-gatewayClosed:
					return nil, gateway.ErrDisconnected
				}
			}
			runner, err := NewRunner(RunnerDeps{Store: q, Agents: agent, Jobs: engine, Audit: audit.New(pool, log), Log: log}, DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			if err := runner.Register(engine); err != nil {
				t.Fatal(err)
			}
			rec, err := engine.Enqueue(ctx, pool, tt.kind, tt.payload(srv), jobs.EnqueueOptions{TargetKind: "server", TargetID: srv.String()})
			if err != nil {
				t.Fatal(err)
			}
			runCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { _ = engine.Run(runCtx); close(done) }()
			select {
			case <-started:
			case <-time.After(20 * time.Second):
				t.Fatal("job did not start")
			}
			stop()
			select { // App.Serve: drain the engine, then close the agent connections
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("engine did not stop")
			}
			close(gatewayClosed)

			got, err := engine.Get(ctx, rec.ID)
			if err != nil {
				t.Fatal(err)
			}
			if jobs.State(got.State) != tt.wantState || got.Error != tt.wantError {
				t.Fatalf("job state %q error %q, want %q %q", got.State, got.Error, tt.wantState, tt.wantError)
			}
			evs, err := engine.Events(ctx, rec.ID, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			if last := evs[len(evs)-1]; last.Message != tt.wantEvent {
				t.Fatalf("last event %q, want %q", last.Message, tt.wantEvent)
			}
			for _, ev := range evs {
				if strings.Contains(ev.Message, "disconnected") {
					t.Fatalf("event %q", ev.Message)
				}
			}
			if tt.kind == KindInstall {
				row, err := q.GetServerUpdates(ctx, srv)
				if err != nil {
					t.Fatal(err)
				}
				var lu lastUpgrade
				if err := json.Unmarshal(row.LastUpgrade, &lu); err != nil || lu.Status != StatusUnknown || lu.Error != jobs.ShutdownOutcomeUnknown {
					t.Fatalf("last upgrade %s (%v)", row.LastUpgrade, err)
				}
			}
		})
	}
}

func waitJob(t *testing.T, svc *Service, id string) *apiv1.Job {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		r, err := svc.GetJob(context.Background(), connect.NewRequest(&apiv1.GetJobRequest{JobId: id}))
		if err != nil {
			t.Fatal(err)
		}
		switch r.Msg.GetJob().GetState() {
		case apiv1.JobState_JOB_STATE_SUCCEEDED:
			return r.Msg.GetJob()
		case apiv1.JobState_JOB_STATE_FAILED, apiv1.JobState_JOB_STATE_CANCELED:
			t.Fatalf("job %s: %v", id, r.Msg.GetJob())
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", id)
	return nil
}

func timestampIn(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(time.Now().Add(d)) }
