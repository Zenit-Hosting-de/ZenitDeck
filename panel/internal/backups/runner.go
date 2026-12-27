package backups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Registrar registers job kinds (*jobs.Engine).
type Registrar interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

var _ Registrar = (*jobs.Engine)(nil)

// RegisterJobs registers JobRun, JobRestore and JobRestoreTest. Runs use
// the lease policy "fail": a backup or restore is never repeated
// automatically after a panel crash (FailStaleBackupRuns marks the run).
func (s *Service) RegisterJobs(reg Registrar) error {
	c := s.cfg
	for _, k := range []struct {
		kind    string
		timeout time.Duration
	}{
		{JobRun, c.BackupTimeout.Duration + c.PruneTimeout.Duration + c.ActionTimeout.Duration},
		{JobRestore, c.RestoreTimeout.Duration + c.ActionTimeout.Duration},
		{JobRestoreTest, c.RestoreTestTimeout.Duration + 2*c.ActionTimeout.Duration},
	} {
		if err := reg.Register(k.kind, s.handle, jobs.KindOptions{MaxAttempts: 1, Timeout: k.timeout, OnLeaseExpiry: jobs.LeaseFail}); err != nil {
			return err
		}
	}
	return nil
}

// RunResult is the stored result of the job kinds.
type RunResult struct {
	RunID  uuid.UUID `json:"run_id"`
	Status string    `json:"status"`
}

func (s *Service) handle(ctx context.Context, j *jobs.Job) (any, error) {
	var p RunPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	status, deleted, err := s.execute(ctx, p.RunID, "job:"+j.ID.String(), j.Progress)
	if deleted {
		// The run row is gone (job deleted); the queue kind tells its kind.
		s.m.runFinished(runKindFor(j.Kind), StatusCanceled)
	}
	if err != nil {
		return nil, err
	}
	return RunResult{RunID: p.RunID, Status: status}, nil
}

// Execute runs a queued run synchronously and stores its outcome. It
// returns the final status; the error is non-nil when the run failed or was
// canceled.
func (s *Service) Execute(ctx context.Context, runID uuid.UUID, auditID string, progress func(string, int)) (string, error) {
	status, _, err := s.execute(ctx, runID, auditID, progress)
	return status, err
}

func (s *Service) execute(ctx context.Context, runID uuid.UUID, auditID string, progress func(string, int)) (string, bool, error) {
	if progress == nil {
		progress = func(string, int) {}
	}
	run, err := s.q.GetBackupRun(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return StatusCanceled, true, nil // job deleted with its runs
	}
	if err != nil {
		return "", false, err
	}
	if n, err := s.q.StartBackupRun(ctx, runID); err != nil {
		return "", false, err
	} else if n == 0 {
		return run.Status, false, nil // already finished
	}
	job, err := s.q.GetBackupJob(ctx, run.JobID)
	if err != nil {
		st, ferr := s.finishFailed(ctx, run, "", fmt.Errorf("load job: %w", err))
		return st, false, ferr
	}
	if !run.ServerID.Valid {
		st, ferr := s.finishFailed(ctx, run, job.Name, errors.New("the server was deleted"))
		return st, false, ferr
	}
	call := Call{ServerID: run.ServerID.UUID, RequestedBy: run.RequestedBy, AuditID: auditID}
	switch run.Kind {
	case RunBackup:
		st, rerr := s.execBackup(ctx, run, job, call, progress)
		return st, false, rerr
	case RunRestore:
		st, rerr := s.execRestore(ctx, run, job, call, progress)
		return st, false, rerr
	case RunRestoreTest:
		st, rerr := s.execRestoreTest(ctx, run, job, call, progress)
		return st, false, rerr
	}
	st, ferr := s.finishFailed(ctx, run, job.Name, fmt.Errorf("unknown run kind %q", run.Kind))
	return st, false, ferr
}

type finish struct {
	snapshot, engine    string
	files, bytes, store uint64
	warnings            []string
	checks              []Check
}

func clampInt64(v uint64) int64 {
	if v > 1<<62 {
		return 1 << 62
	}
	return int64(v)
}

func (s *Service) store(ctx context.Context, run sqlc.BackupRun, status string, f finish, runErr error) error {
	warnings := make([]string, 0, len(f.warnings))
	for _, w := range f.warnings {
		warnings = append(warnings, textutil.Clean(w, 2000))
	}
	checks := make([]Check, 0, len(f.checks))
	for _, c := range f.checks {
		c.Label = textutil.Clean(c.Label, 128)
		c.Message = textutil.Clean(c.Message, 2000)
		checks = append(checks, c)
	}
	w, _ := json.Marshal(warnings)
	c, _ := json.Marshal(checks)
	msg := ""
	if runErr != nil {
		msg = errorMessage(runErr)
	}
	if f.snapshot == "" {
		f.snapshot = run.SnapshotID
	}
	f.snapshot = textutil.Clean(f.snapshot, 128)
	s.m.runFinished(run.Kind, status)
	return s.q.FinishBackupRun(context.WithoutCancel(ctx), sqlc.FinishBackupRunParams{ID: run.ID, Status: status, SnapshotID: f.snapshot,
		Engine: textutil.Clean(f.engine, 64), Files: clampInt64(f.files), Bytes: clampInt64(f.bytes), StoredBytes: clampInt64(f.store),
		Warnings: w, Checks: c, Error: msg})
}

func (s *Service) publish(run sqlc.BackupRun, jobName, kind, msg string) {
	if s.pub == nil || !run.ServerID.Valid {
		return
	}
	s.pub.Publish(run.ServerID.UUID, kind, textutil.Clean(msg, 2000), map[string]string{
		"job_id": run.JobID.String(), "job_name": textutil.Clean(jobName, 256), "run_id": run.ID.String(),
		"server_name": textutil.Clean(run.ServerName, 256), "trigger": textutil.Clean(run.Trigger, 64),
		"snapshot_id": textutil.Clean(run.SnapshotID, 128),
	})
}

func eventKind(runKind string) string {
	switch runKind {
	case RunRestore:
		return EventRestoreFailed
	case RunRestoreTest:
		return EventRestoreTestFailed
	}
	return EventBackupFailed
}

func isCanceled(ctx context.Context, err error) bool {
	cause := context.Cause(ctx)
	if errors.Is(cause, jobs.ErrShutdown) || errors.Is(cause, jobs.ErrLeaseLost) {
		return false
	}
	return errors.Is(cause, jobs.ErrCanceled) || errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled)
}

func (s *Service) finishFailedWith(ctx context.Context, run sqlc.BackupRun, jobName string, f finish, runErr error) (string, error) {
	if isCanceled(ctx, runErr) {
		if err := s.store(ctx, run, StatusCanceled, f, runErr); err != nil {
			s.log.Error("backups: store canceled run", "run", run.ID, "err", err)
		}
		return StatusCanceled, runErr
	}
	if err := s.store(ctx, run, StatusFailed, f, runErr); err != nil {
		s.log.Error("backups: store run", "run", run.ID, "err", err)
	}
	s.publish(run, jobName, eventKind(run.Kind), fmt.Sprintf("%s of %s on %s failed: %s", strings.ReplaceAll(run.Kind, "_", " "),
		jobName, run.ServerName, errorMessage(runErr)))
	return StatusFailed, runErr
}

func (s *Service) finishFailed(ctx context.Context, run sqlc.BackupRun, jobName string, runErr error) (string, error) {
	return s.finishFailedWith(ctx, run, jobName, finish{}, runErr)
}

func (s *Service) execBackup(ctx context.Context, run sqlc.BackupRun, job sqlc.BackupJob, call Call, progress func(string, int)) (string, error) {
	repo, err := s.repository(ctx, job, call.ServerID)
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	if repo.Engine == agentv1.BackupEngine_BACKUP_ENGINE_AUTO {
		repo.Engine = engineProto(job.Engine)
	}
	sources, _, err := s.sourcesProto(job)
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	snap, err := uuid.NewV7()
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	progress(fmt.Sprintf("backup of %s on %s (%d sources)", job.Name, run.ServerName, len(sources)), 5)
	actx, cancel := context.WithTimeout(ctx, s.cfg.BackupTimeout.Duration)
	res, err := s.agent.Do(actx, call, &agentv1.BackupAction{Op: &agentv1.BackupAction_Run{Run: &agentv1.RunBackup{
		Repository: repo, Sources: sources, SnapshotId: snap.String()}}})
	cancel()
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	r := res.GetBackupRun()
	eng := engineName(r.GetEngine())
	f := finish{snapshot: r.GetSnapshotId(), engine: eng, files: r.GetFiles(), bytes: r.GetBytes(), store: r.GetStoredBytes(),
		warnings: r.GetWarnings()}
	for _, sr := range r.GetSources() {
		f.checks = append(f.checks, Check{Label: sr.GetLabel(), OK: sr.GetError() == "", Files: sr.GetFiles(), Bytes: sr.GetBytes(), Message: sr.GetError()})
	}
	if f.snapshot == "" {
		f.snapshot = snap.String()
	}
	if eng != "" {
		if err := s.q.SetBackupRepositoryEngine(ctx, sqlc.SetBackupRepositoryEngineParams{JobID: job.ID, ServerID: call.ServerID, Engine: eng}); err != nil {
			s.log.Warn("backups: store repository engine", "job", job.ID, "err", err)
		}
		repo.Engine = r.GetEngine()
	}
	at := s.now().UTC()
	if t := r.GetFinishedAt(); t != nil {
		at = t.AsTime()
	}
	if err := s.q.SetBackupRepositorySnapshot(ctx, sqlc.SetBackupRepositorySnapshotParams{JobID: job.ID, ServerID: call.ServerID,
		LastSnapshotID: f.snapshot, LastSnapshotAt: &at}); err != nil {
		s.log.Warn("backups: store last snapshot", "job", job.ID, "err", err)
	}
	progress(fmt.Sprintf("snapshot %s: %d files, %d bytes", f.snapshot, f.files, f.bytes), 80)
	var ret Retention
	if len(job.Retention) > 0 {
		_ = json.Unmarshal(job.Retention, &ret)
	}
	if !ret.Empty() {
		pctx, cancel := context.WithTimeout(ctx, s.cfg.PruneTimeout.Duration)
		pres, err := s.agent.Do(pctx, call, &agentv1.BackupAction{Op: &agentv1.BackupAction_Prune{Prune: &agentv1.PruneBackups{
			Repository: repo, Retention: ret.Proto()}}})
		cancel()
		if err != nil {
			f.warnings = append(f.warnings, "retention: "+errorMessage(err))
		} else if n := len(pres.GetBackupPrune().GetRemoved()); n > 0 {
			progress(fmt.Sprintf("retention removed %d snapshot(s)", n), 95)
		}
	}
	if err := s.store(ctx, run, StatusSucceeded, f, nil); err != nil {
		return "", err
	}
	progress("backup finished", 100)
	return StatusSucceeded, nil
}

// latestSnapshot returns the newest snapshot id of a repository.
func (s *Service) latestSnapshot(ctx context.Context, call Call, repo *agentv1.BackupRepository) (string, error) {
	actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration)
	defer cancel()
	res, err := s.agent.Do(actx, call, &agentv1.BackupAction{Op: &agentv1.BackupAction_ListSnapshots{
		ListSnapshots: &agentv1.ListBackupSnapshots{Repository: repo, Limit: 1}}})
	if err != nil {
		return "", err
	}
	snaps := res.GetBackupSnapshots().GetSnapshots()
	if len(snaps) == 0 {
		return "", errors.New("the repository has no snapshots")
	}
	return snaps[0].GetId(), nil
}

func (s *Service) execRestoreTest(ctx context.Context, run sqlc.BackupRun, job sqlc.BackupJob, call Call, progress func(string, int)) (string, error) {
	repo, err := s.repository(ctx, job, call.ServerID)
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	if repo.Engine == agentv1.BackupEngine_BACKUP_ENGINE_AUTO {
		return s.finishFailed(ctx, run, job.Name, errors.New("no backup has been made on this server yet"))
	}
	snap := run.SnapshotID
	if snap == "" {
		if snap, err = s.latestSnapshot(ctx, call, repo); err != nil {
			return s.finishFailed(ctx, run, job.Name, err)
		}
		run.SnapshotID = snap
	}
	_, dbs, err := s.sourcesProto(job)
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	var restores []*agentv1.BackupDatabaseRestore
	if s.cfg.RestoreTestDatabases {
		for _, label := range sortedKeys(dbs) {
			restores = append(restores, &agentv1.BackupDatabaseRestore{SourceLabel: label, Target: dbs[label].Proto()})
		}
	}
	progress(fmt.Sprintf("restore test of snapshot %s on %s", snap, run.ServerName), 5)
	actx, cancel := context.WithTimeout(ctx, s.cfg.RestoreTestTimeout.Duration)
	res, err := s.agent.Do(actx, call, &agentv1.BackupAction{Op: &agentv1.BackupAction_RestoreTest{RestoreTest: &agentv1.BackupRestoreTest{
		Repository: repo, SnapshotId: snap, Databases: restores}}})
	cancel()
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	r := res.GetBackupRestoreTest()
	f := finish{snapshot: snap, engine: engineName(repo.Engine), files: r.GetFilesVerified(), bytes: r.GetBytesVerified()}
	var failed []string
	for _, c := range r.GetChecks() {
		f.checks = append(f.checks, Check{Label: c.GetLabel(), OK: c.GetOk(), Files: c.GetFiles(), Bytes: c.GetBytes(), Message: c.GetMessage()})
		if !c.GetOk() {
			failed = append(failed, c.GetLabel())
		}
	}
	if !r.GetOk() {
		msg := "restore test failed"
		if len(failed) > 0 {
			msg += ": " + strings.Join(failed, ", ")
		}
		return s.finishFailedWith(ctx, run, job.Name, f, errors.New(msg))
	}
	if err := s.store(ctx, run, StatusSucceeded, f, nil); err != nil {
		return "", err
	}
	progress("restore test passed", 100)
	return StatusSucceeded, nil
}

func (s *Service) execRestore(ctx context.Context, run sqlc.BackupRun, job sqlc.BackupJob, call Call, progress func(string, int)) (string, error) {
	var p RestoreParams
	if err := json.Unmarshal(run.Params, &p); err != nil {
		return s.finishFailed(ctx, run, job.Name, fmt.Errorf("decode restore parameters: %w", err))
	}
	repo, err := s.repository(ctx, job, call.ServerID)
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	if repo.Engine == agentv1.BackupEngine_BACKUP_ENGINE_AUTO {
		return s.finishFailed(ctx, run, job.Name, errors.New("no backup has been made on this server yet"))
	}
	_, dbs, err := s.sourcesProto(job)
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	req := &agentv1.RestoreBackup{Repository: repo, SnapshotId: run.SnapshotID, TargetPath: p.TargetPath, Overwrite: p.Overwrite,
		SourceLabels: p.SourceLabels}
	for _, d := range p.Databases {
		src, ok := dbs[d.SourceLabel]
		if !ok {
			return s.finishFailed(ctx, run, job.Name, fmt.Errorf("database source %q no longer exists in the job", d.SourceLabel))
		}
		t := src
		t.Name = d.TargetName
		req.Databases = append(req.Databases, &agentv1.BackupDatabaseRestore{SourceLabel: d.SourceLabel, Target: t.Proto(), Create: d.Create})
	}
	progress(fmt.Sprintf("restore of snapshot %s on %s", run.SnapshotID, run.ServerName), 5)
	actx, cancel := context.WithTimeout(ctx, s.cfg.RestoreTimeout.Duration)
	res, err := s.agent.Do(actx, call, &agentv1.BackupAction{Op: &agentv1.BackupAction_Restore{Restore: req}})
	cancel()
	if err != nil {
		return s.finishFailed(ctx, run, job.Name, err)
	}
	r := res.GetBackupRestore()
	f := finish{snapshot: run.SnapshotID, engine: engineName(repo.Engine), files: r.GetFiles(), bytes: r.GetBytes(), warnings: r.GetWarnings()}
	for _, d := range r.GetDatabases() {
		f.checks = append(f.checks, Check{Label: d, OK: true, Message: "database restored"})
	}
	if err := s.store(ctx, run, StatusSucceeded, f, nil); err != nil {
		return "", err
	}
	progress("restore finished", 100)
	return StatusSucceeded, nil
}

func sortedKeys(m map[string]DatabaseSource) []string {
	set := make(map[string]bool, len(m))
	for k := range m {
		set[k] = true
	}
	return sortedLabels(set)
}
