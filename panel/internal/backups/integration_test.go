package backups

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/testpg"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// startDB starts a migrated database for this test (testpg; skips without Docker).
func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return testpg.Pool(t, testpg.AllowOutOfOrder())
}

// fakeAgent records actions and answers them.
type fakeAgent struct {
	mu      sync.Mutex
	calls   []*agentv1.BackupAction
	servers []uuid.UUID
	snaps   []string
	failRun error
	onRun   func()
	testOK  bool
}

func (f *fakeAgent) Do(_ context.Context, c Call, a *agentv1.BackupAction) (*agentv1.ActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, a)
	f.servers = append(f.servers, c.ServerID)
	res := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
	switch op := a.GetOp().(type) {
	case *agentv1.BackupAction_Run:
		if f.onRun != nil {
			f.onRun()
		}
		if f.failRun != nil {
			return nil, f.failRun
		}
		id := op.Run.GetSnapshotId()
		f.snaps = append(f.snaps, id)
		res.Result = &agentv1.ActionResult_BackupRun{BackupRun: &agentv1.BackupRunResult{SnapshotId: id,
			Engine: agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN, Files: 3, Bytes: 100, StoredBytes: 60, FinishedAt: timestamppb.Now()}}
	case *agentv1.BackupAction_ListSnapshots:
		var list []*agentv1.BackupSnapshot
		for i := len(f.snaps) - 1; i >= 0; i-- {
			list = append(list, &agentv1.BackupSnapshot{Id: f.snaps[i]})
		}
		res.Result = &agentv1.ActionResult_BackupSnapshots{BackupSnapshots: &agentv1.BackupSnapshotList{Snapshots: list}}
	case *agentv1.BackupAction_Prune:
		res.Result = &agentv1.ActionResult_BackupPrune{BackupPrune: &agentv1.BackupPruneResult{}}
	case *agentv1.BackupAction_RestoreTest:
		res.Result = &agentv1.ActionResult_BackupRestoreTest{BackupRestoreTest: &agentv1.BackupRestoreTestResult{
			SnapshotId: op.RestoreTest.GetSnapshotId(), Ok: f.testOK,
			Checks: []*agentv1.BackupCheck{{Label: "pg", Ok: f.testOK, Message: "checksum mismatch"}}}}
	case *agentv1.BackupAction_Restore:
		res.Result = &agentv1.ActionResult_BackupRestore{BackupRestore: &agentv1.BackupRestoreResult{SnapshotId: op.Restore.GetSnapshotId(), Files: 3}}
	}
	return res, nil
}

func (f *fakeAgent) last() *agentv1.BackupAction {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

type event struct {
	server        uuid.UUID
	kind, message string
	attrs         map[string]string
}

type fakePublisher struct {
	mu     sync.Mutex
	events []event
}

func (p *fakePublisher) Publish(server uuid.UUID, kind, msg string, attrs map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event{server, kind, msg, attrs})
}

func TestIntegrationBackups(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	kek, err := crypto.NewKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	jc := jobs.DefaultConfig()
	eng, err := jobs.New(pool, jc, log)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	agent := &fakeAgent{testOK: true}
	pub := &fakePublisher{}
	now := time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	svc, err := New(cfg, Options{DB: pool, Sealer: crypto.NewSealer(kek), Agent: agent, Queue: eng, Publisher: pub, Now: clock, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterJobs(eng); err != nil {
		t.Fatal(err)
	}

	// Servers and a logical cluster with two members (one with role "db").
	srv1, srv2 := uuid.New(), uuid.New()
	cluster := uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO servers (id, name) VALUES ($1, 'web-1'), ($2, 'web-2')`, []any{srv1, srv2}},
		{`INSERT INTO logical_clusters (id, name) VALUES ($1, 'shop')`, []any{cluster}},
		{`INSERT INTO logical_cluster_members (cluster_id, server_id, roles) VALUES ($1, $2, '{db}'), ($1, $3, '{}')`, []any{cluster, srv1, srv2}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	admin := Actor{Name: "admin", IsAdmin: true, FreshMFA: true}

	// Targets: credentials are sealed, never returned.
	const secret = "TOP-SECRET-KEY-123"
	tgt, err := svc.CreateTarget(ctx, TargetInput{Name: "minio", Endpoint: "https://s3.example.com/", Bucket: "zenit-backups",
		AccessKeyID: "AKIAEXAMPLE1234", SecretAccessKey: secret}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.CredsEnc != nil || tgt.AccessKeyHint != "AKIA…1234" || tgt.Endpoint != "https://s3.example.com" {
		t.Fatalf("target = %+v", tgt)
	}
	var stored []byte
	if err := pool.QueryRow(ctx, `SELECT creds_enc FROM backup_targets WHERE id = $1`, tgt.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte(secret)) || bytes.Contains(stored, []byte("AKIAEXAMPLE1234")) {
		t.Fatal("credentials stored in plain text")
	}
	if _, err := svc.CreateTarget(ctx, TargetInput{Name: "minio", Endpoint: "https://x.example.com", Bucket: "abc",
		AccessKeyID: "abcd", SecretAccessKey: "x"}, admin); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate target: %v", err)
	}
	// Update without credentials keeps them; outdated version conflicts.
	upd, err := svc.UpdateTarget(ctx, tgt.ID, tgt.Version, TargetInput{Name: "minio", Endpoint: "https://s3.example.com",
		Bucket: "zenit-backups", Prefix: "prod"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if upd.AccessKeyHint != tgt.AccessKeyHint || upd.Version != 2 {
		t.Fatalf("update = %+v", upd)
	}
	if _, err := svc.UpdateTarget(ctx, tgt.ID, 1, TargetInput{Name: "minio", Endpoint: "https://s3.example.com", Bucket: "zenit-backups"}, admin); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}

	// Jobs.
	const dbPassword = "db-pass-456"
	in := JobInput{Name: "web1-files", Enabled: true, TargetID: tgt.ID, ServerID: srv1, Schedule: "0 3 * * *", Timezone: "UTC",
		Retention: Retention{KeepLast: 3}, RestoreTestEnabled: true, RestoreTestSchedule: "0 5 * * 0",
		Sources: []Source{
			{Label: "dir:/srv/app", Directory: &DirectorySource{Path: "/srv/app", Exclude: []string{"cache/*"}}},
			{Label: "pg", Database: &DatabaseSource{Kind: DBPostgres, Name: "app", Username: "backup", Password: dbPassword}},
		}}
	if _, err := svc.CreateJob(ctx, JobInput{Name: "x", TargetID: tgt.ID, ServerID: srv1, Schedule: "* * * * *", Sources: in.Sources}, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("too frequent schedule: %v", err)
	}
	job, err := svc.CreateJob(ctx, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	if job.NextRunAt == nil || !job.NextRunAt.Equal(time.Date(2026, 5, 5, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("next run = %v", job.NextRunAt)
	}
	if !job.PasswordSet["pg"] || job.SourceList[1].Database.Password != "" || job.KeyEnc != nil || job.TargetName != "minio" || job.ServerName != "web-1" {
		t.Fatalf("job = %+v", job)
	}
	var sources, secrets []byte
	if err := pool.QueryRow(ctx, `SELECT sources::text::bytea, db_secrets_enc FROM backup_jobs WHERE id = $1`, job.ID).Scan(&sources, &secrets); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sources, []byte(dbPassword)) || bytes.Contains(secrets, []byte(dbPassword)) {
		t.Fatal("database password stored in plain text")
	}
	if err := svc.DeleteTarget(ctx, tgt.ID); !errors.Is(err, ErrInUse) {
		t.Fatalf("delete used target: %v", err)
	}

	// Update with an empty password keeps the stored one.
	in2 := in
	in2.Sources = []Source{in.Sources[0], {Label: "pg", Database: &DatabaseSource{Kind: DBPostgres, Name: "app", Username: "backup"}}}
	job, err = svc.UpdateJob(ctx, job.ID, job.Version, in2, admin)
	if err != nil {
		t.Fatal(err)
	}
	if !job.PasswordSet["pg"] {
		t.Fatal("password dropped on update")
	}
	// Pointing the stored password at another host or database name needs
	// admin+fresh MFA and the password again.
	operator := Actor{Name: "op"}
	inName := in
	inName.Sources = []Source{in.Sources[0], {Label: "pg", Database: &DatabaseSource{Kind: DBPostgres, Name: "other", Username: "backup"}}}
	if _, err := svc.UpdateJob(ctx, job.ID, job.Version, inName, operator); !errors.Is(err, ErrForbidden) {
		t.Fatalf("operator db name change: %v", err)
	}
	if _, err := svc.UpdateJob(ctx, job.ID, job.Version, inName, Actor{Name: "admin", IsAdmin: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("admin without fresh MFA db name change: %v", err)
	}
	if _, err := svc.UpdateJob(ctx, job.ID, job.Version, inName, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("db name change without password: %v", err)
	}
	in3 := in
	in3.Sources = []Source{in.Sources[0], {Label: "pg", Database: &DatabaseSource{Kind: DBPostgres, Name: "app", Host: "attacker.example", Username: "backup"}}}
	if _, err := svc.UpdateJob(ctx, job.ID, job.Version, in3, operator); !errors.Is(err, ErrForbidden) {
		t.Fatalf("operator host change: %v", err)
	}
	if _, err := svc.UpdateJob(ctx, job.ID, job.Version, in3, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("host change without password: %v", err)
	}

	// Manual backup: queued, then executed with the fake agent.
	runs, err := svc.RunJob(ctx, job.ID, admin)
	if err != nil || len(runs) != 1 {
		t.Fatalf("RunJob: %v %v", runs, err)
	}
	if _, err := svc.RunJob(ctx, job.ID, admin); !errors.Is(err, ErrBusy) {
		t.Fatalf("second RunJob: %v", err)
	}
	var payload []byte
	if err := pool.QueryRow(ctx, `SELECT payload::text::bytea FROM jobs WHERE id = $1`, runs[0].JobQueueID.UUID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, []byte(dbPassword)) || bytes.Contains(payload, []byte(secret)) || !bytes.Contains(payload, []byte(runs[0].ID.String())) {
		t.Fatalf("job payload = %s", payload)
	}
	status, err := svc.Execute(ctx, runs[0].ID, "job:test", nil)
	if err != nil || status != StatusSucceeded {
		t.Fatalf("Execute: %s %v", status, err)
	}
	run := agent.calls[0].GetRun()
	if run == nil || run.GetRepository().GetS3().GetSecretAccessKey() != secret || len(run.GetRepository().GetEncryption().GetKey()) != 32 ||
		run.GetRepository().GetJobId() != RepoID(job.ID, srv1).String() || run.GetRepository().GetS3().GetPrefix() != "prod" {
		t.Fatalf("run action = %v", run)
	}
	if pw := run.GetSources()[1].GetDatabase().GetPassword(); pw != dbPassword {
		t.Fatalf("database password not passed to the agent: %q", pw)
	}
	if agent.last().GetPrune() == nil || agent.last().GetPrune().GetRepository().GetEngine() != agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN {
		t.Fatalf("no prune with the resolved engine: %v", agent.last())
	}
	got, err := svc.GetRun(ctx, runs[0].ID)
	if err != nil || got.Status != StatusSucceeded || got.Engine != EngineBuiltin || got.Files != 3 || got.SnapshotID == "" {
		t.Fatalf("run = %+v %v", got, err)
	}

	// Snapshots, restore test, restore.
	snaps, err := svc.ListSnapshots(ctx, job.ID, uuid.Nil, 0, admin)
	if err != nil || len(snaps.Items) != 1 {
		t.Fatalf("snapshots = %+v %v", snaps, err)
	}
	tests, err := svc.RunRestoreTest(ctx, job.ID, uuid.Nil, "", admin)
	if err != nil {
		t.Fatal(err)
	}
	agent.testOK = false
	if _, err := svc.Execute(ctx, tests[0].ID, "", nil); err == nil {
		t.Fatal("failed restore test reported success")
	}
	if len(pub.events) != 1 || pub.events[0].kind != EventRestoreTestFailed || pub.events[0].server != srv1 || pub.events[0].attrs["job_name"] != "web1-files" {
		t.Fatalf("events = %+v", pub.events)
	}
	if rt := agent.last().GetRestoreTest(); rt.GetSnapshotId() != got.SnapshotID || len(rt.GetDatabases()) != 1 {
		t.Fatalf("restore test action = %v", rt)
	}
	if _, err := svc.Restore(ctx, RestoreInput{JobID: job.ID, SnapshotID: got.SnapshotID, RestoreParams: RestoreParams{TargetPath: "/var/restore/a",
		Databases: []DatabaseRestore{{SourceLabel: "pg", TargetName: "app_copy", Create: true}}}}, admin); err != nil {
		t.Fatal(err)
	}
	rr, _ := svc.ListRuns(ctx, RunFilter{JobID: job.ID, Kind: RunRestore})
	if len(rr) != 1 || strings.Contains(string(rr[0].Params), dbPassword) {
		t.Fatalf("restore runs = %+v", rr)
	}
	// Operator cannot redirect a queued restore by changing job DB settings/password.
	inRedirect := in
	inRedirect.Sources = []Source{in.Sources[0], {Label: "pg", Database: &DatabaseSource{Kind: DBPostgres, Name: "app", Host: "evil.example", Username: "backup", Password: "x"}}}
	if _, err := svc.UpdateJob(ctx, job.ID, job.Version, inRedirect, operator); !errors.Is(err, ErrForbidden) {
		t.Fatalf("operator redirecting queued restore: %v", err)
	}
	if _, err := svc.Execute(ctx, rr[0].ID, "", nil); err != nil {
		t.Fatal(err)
	}
	if r := agent.last().GetRestore(); r.GetDatabases()[0].GetTarget().GetName() != "app_copy" || r.GetDatabases()[0].GetTarget().GetPassword() != dbPassword {
		t.Fatalf("restore action = %v", r)
	}

	// Cluster job with role filter; scheduler queues due runs and fails
	// backups are published.
	cj, err := svc.CreateJob(ctx, JobInput{Name: "shop-db", Enabled: true, TargetID: tgt.ID, ClusterID: cluster, ClusterRole: "db",
		Schedule: "*/30 * * * *", Sources: []Source{{Label: "d", Directory: &DirectorySource{Path: "/srv"}}}}, admin)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	res, err := svc.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// web1-files (03:00) is not due; shop-db runs on the member with role db.
	if res.Backups != 1 || res.RestoreTests != 0 {
		t.Fatalf("tick = %+v", res)
	}
	cruns, _ := svc.ListRuns(ctx, RunFilter{JobID: cj.ID})
	if len(cruns) != 1 || cruns[0].ServerID.UUID != srv1 || cruns[0].Trigger != TriggerSchedule {
		t.Fatalf("cluster runs = %+v", cruns)
	}
	cjob, _ := svc.GetJob(ctx, cj.ID)
	if cjob.NextRunAt == nil || !cjob.NextRunAt.After(now) {
		t.Fatalf("next run not advanced: %v", cjob.NextRunAt)
	}
	agent.failRun = errors.New("rejected by agent: s3 unreachable")
	if _, err := svc.Execute(ctx, cruns[0].ID, "", nil); err == nil {
		t.Fatal("failed backup reported success")
	}
	if e := pub.events[len(pub.events)-1]; e.kind != EventBackupFailed || !strings.Contains(e.message, "s3 unreachable") {
		t.Fatalf("event = %+v", e)
	}
	// Execute above bypassed jobs.Engine, so release the dedupe key before queueing the next run.
	if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'failed', finished_at = now() WHERE id = $1`, cruns[0].JobQueueID.UUID); err != nil {
		t.Fatal(err)
	}
	// Canceled run records StatusCanceled and emits no failure alert.
	eventsBeforeCancel := len(pub.events)
	cancelRuns, err := svc.RunJob(ctx, cj.ID, admin)
	if err != nil || len(cancelRuns) != 1 {
		t.Fatalf("RunJob for cancel: %v %v", cancelRuns, err)
	}
	agent.failRun = context.Canceled
	cctx, cancel := context.WithCancel(ctx)
	agent.onRun = cancel
	st, err := svc.Execute(cctx, cancelRuns[0].ID, "", nil)
	agent.onRun = nil
	agent.failRun = nil
	cancel()
	if st != StatusCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Execute = %q, %v", st, err)
	}
	canceledRun, err := svc.GetRun(ctx, cancelRuns[0].ID)
	if err != nil || canceledRun.Status != StatusCanceled {
		t.Fatalf("canceled run = %+v %v", canceledRun, err)
	}
	if len(pub.events) != eventsBeforeCancel {
		t.Fatalf("canceled run emitted alert: %+v", pub.events[eventsBeforeCancel:])
	}
	if _, err := svc.ListSnapshots(ctx, cj.ID, uuid.Nil, 0, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cluster snapshots without server: %v", err)
	}
	if _, err := svc.ListSnapshots(ctx, cj.ID, srv2, 0, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("server outside the role: %v", err)
	}

	// Jobs listed per server include cluster jobs.
	list, err := svc.ListJobs(ctx, srv1, uuid.Nil)
	if err != nil || len(list) != 2 || list[1].LastRun == nil {
		t.Fatalf("jobs of server = %d %v", len(list), err)
	}
	if err := svc.DeleteJob(ctx, cj.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteJob(ctx, cj.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
}

// failingQueue fails Enqueue for one backup job id (TargetID) and passes
// everything else to the engine.
type failingQueue struct {
	Enqueuer
	failFor string
}

func (f *failingQueue) Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error) {
	if o.TargetID == f.failFor {
		return jobs.Record{}, errors.New("enqueue: simulated failure")
	}
	return f.Enqueuer.Enqueue(ctx, db, kind, payload, o)
}

// TestIntegrationSchedulerIsolation: one job failing in a scheduler tick
// neither blocks the other due jobs nor stays due forever, and the metrics
// count the tick, the job error and the overdue jobs.
func TestIntegrationSchedulerIsolation(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	kek, err := crypto.NewKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	eng, err := jobs.New(pool, jobs.DefaultConfig(), log)
	if err != nil {
		t.Fatal(err)
	}
	queue := &failingQueue{Enqueuer: eng}
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	metrics := NewMetrics()
	svc, err := New(DefaultConfig(), Options{DB: pool, Sealer: crypto.NewSealer(kek), Agent: &fakeAgent{testOK: true}, Queue: queue,
		Metrics: metrics, Now: clock, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterJobs(eng); err != nil {
		t.Fatal(err)
	}
	srv := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name) VALUES ($1, 'web-1')`, srv); err != nil {
		t.Fatal(err)
	}
	admin := Actor{Name: "admin"}
	tgt, err := svc.CreateTarget(ctx, TargetInput{Name: "minio", Endpoint: "https://s3.example.com", Bucket: "zenit-backups",
		AccessKeyID: "AKIAEXAMPLE1234", SecretAccessKey: "secret"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(name string) Job {
		t.Helper()
		j, err := svc.CreateJob(ctx, JobInput{Name: name, Enabled: true, TargetID: tgt.ID, ServerID: srv, Schedule: "0 * * * *",
			Timezone: "UTC", Sources: []Source{{Label: "d", Directory: &DirectorySource{Path: "/srv"}}}}, admin)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	bad, good := mk("broken"), mk("healthy")
	queue.failFor = bad.ID.String()

	// Both jobs are due (and never succeeded since creation).
	now = now.Add(3 * time.Hour)
	if n, err := svc.OverdueJobs(ctx); err != nil || n != 2 {
		t.Fatalf("overdue = %d, %v", n, err)
	}
	res, err := svc.Tick(ctx)
	if err != nil {
		t.Fatalf("tick failed for the whole batch: %v", err)
	}
	if res.Backups != 1 || res.Failed != 1 {
		t.Fatalf("tick = %+v", res)
	}
	goodRuns, _ := svc.ListRuns(ctx, RunFilter{JobID: good.ID})
	badRuns, _ := svc.ListRuns(ctx, RunFilter{JobID: bad.ID})
	if len(goodRuns) != 1 || len(badRuns) != 0 {
		t.Fatalf("runs: healthy %d, broken %d", len(goodRuns), len(badRuns))
	}
	for _, j := range []Job{bad, good} {
		got, err := svc.GetJob(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.NextRunAt == nil || !got.NextRunAt.After(now) {
			t.Fatalf("%s: next run not advanced: %v", j.Name, got.NextRunAt)
		}
	}
	if v := testutil.ToFloat64(metrics.jobErrors.WithLabelValues(RunBackup)); v != 1 {
		t.Fatalf("job errors = %v", v)
	}
	if v := testutil.ToFloat64(metrics.ticks.WithLabelValues(TickOK)); v != 1 {
		t.Fatalf("ok ticks = %v", v)
	}

	// The healthy job's run succeeds: only the broken job stays overdue.
	if _, err := svc.Execute(ctx, goodRuns[0].ID, "", nil); err != nil {
		t.Fatal(err)
	}
	if v := testutil.ToFloat64(metrics.runsFinished.WithLabelValues(RunBackup, StatusSucceeded)); v != 1 {
		t.Fatalf("succeeded runs = %v", v)
	}
	// finished_at and created_at are database times: back-date the broken
	// job's creation and look from a little later than the success.
	if _, err := pool.Exec(ctx, `UPDATE backup_jobs SET created_at = now() - interval '1 day' WHERE id = $1`, bad.ID); err != nil {
		t.Fatal(err)
	}
	now = time.Now().UTC().Add(time.Minute)
	if n, err := svc.OverdueJobs(ctx); err != nil || n != 1 {
		t.Fatalf("overdue after success = %d, %v", n, err)
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(svc.OverdueCollector(5 * time.Second))
	if err := testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP zenitdeck_backup_jobs_overdue Enabled scheduled backup jobs whose last successful backup is older than backups.overdue_factor times their schedule interval.
# TYPE zenitdeck_backup_jobs_overdue gauge
zenitdeck_backup_jobs_overdue 1
`)); err != nil {
		t.Fatal(err)
	}
}
