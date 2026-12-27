package backups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Run kinds (backup_runs.kind).
const (
	RunBackup      = "backup"
	RunRestore     = "restore"
	RunRestoreTest = "restore_test"
)

// Run statuses (backup_runs.status).
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCanceled  = "canceled"
)

// Triggers (backup_runs.trigger).
const (
	TriggerManual   = "manual"
	TriggerSchedule = "schedule"
)

// Job kinds of the job engine.
const (
	JobRun         = "backups.run"
	JobRestore     = "backups.restore"
	JobRestoreTest = "backups.restore_test"
)

func jobKindFor(runKind string) string {
	switch runKind {
	case RunRestore:
		return JobRestore
	case RunRestoreTest:
		return JobRestoreTest
	}
	return JobRun
}

// runKindFor maps a job kind back to its run kind.
func runKindFor(jobKind string) string {
	switch jobKind {
	case JobRestore:
		return RunRestore
	case JobRestoreTest:
		return RunRestoreTest
	}
	return RunBackup
}

// RunPayload is the payload of all job kinds: everything else is read from
// the run and job rows at execution time (no secrets in the job queue).
type RunPayload struct {
	RunID uuid.UUID `json:"run_id"`
}

// DatabaseRestore restores a database source of a snapshot into
// TargetName (connection settings and password of the job's source).
type DatabaseRestore struct {
	SourceLabel string `json:"source_label"`
	TargetName  string `json:"target_name"`
	Create      bool   `json:"create,omitempty"`
}

// RestoreParams are the parameters of a restore run (backup_runs.params;
// no secrets).
type RestoreParams struct {
	TargetPath   string            `json:"target_path,omitempty"`
	Overwrite    bool              `json:"overwrite,omitempty"`
	SourceLabels []string          `json:"source_labels,omitempty"`
	Databases    []DatabaseRestore `json:"databases,omitempty"`
}

// RestoreInput requests a restore.
type RestoreInput struct {
	JobID      uuid.UUID
	ServerID   uuid.UUID // required for cluster jobs
	SnapshotID string
	RestoreParams
}

// Check is one entry of backup_runs.checks.
type Check struct {
	Label   string `json:"label"`
	OK      bool   `json:"ok"`
	Files   uint64 `json:"files,omitempty"`
	Bytes   uint64 `json:"bytes,omitempty"`
	Message string `json:"message,omitempty"`
}

// RunFilter filters ListRuns.
type RunFilter struct {
	JobID    uuid.UUID
	ServerID uuid.UUID
	Kind     string
	BeforeID uuid.UUID
	Limit    int
}

// ListRuns returns runs, newest first.
func (s *Service) ListRuns(ctx context.Context, f RunFilter) ([]sqlc.ListBackupRunsRow, error) {
	if f.Kind != "" && f.Kind != RunBackup && f.Kind != RunRestore && f.Kind != RunRestoreTest {
		return nil, invalidf("invalid run kind")
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	return s.q.ListBackupRuns(ctx, sqlc.ListBackupRunsParams{JobID: nullUUID(f.JobID), ServerID: nullUUID(f.ServerID),
		Kind: pgtype.Text{String: f.Kind, Valid: f.Kind != ""}, BeforeID: nullUUID(f.BeforeID), MaxRows: int32(f.Limit)})
}

// GetRun returns one run.
func (s *Service) GetRun(ctx context.Context, id uuid.UUID) (sqlc.BackupRun, error) {
	r, err := s.q.GetBackupRun(ctx, id)
	return r, notFound(err, "backup run")
}

// queueRun creates a run and its queue job in tx. It returns ErrBusy when a
// run of the kind is active for the job and server.
func (s *Service) queueRun(ctx context.Context, tx sqlc.DBTX, j sqlc.BackupJob, srv jobServer, kind, trigger, snapshot string,
	params any, a Actor) (sqlc.BackupRun, error) {
	q := sqlc.New(tx)
	n, err := q.CountActiveBackupRuns(ctx, sqlc.CountActiveBackupRunsParams{JobID: j.ID, ServerID: nullUUID(srv.ID), Kind: kind})
	if err != nil {
		return sqlc.BackupRun{}, err
	}
	if n > 0 {
		return sqlc.BackupRun{}, fmt.Errorf("%w (%s on %s)", ErrBusy, kind, srv.Name)
	}
	runID, err := uuid.NewV7()
	if err != nil {
		return sqlc.BackupRun{}, err
	}
	queueID, err := uuid.NewV7()
	if err != nil {
		return sqlc.BackupRun{}, err
	}
	if _, err := s.queue.Enqueue(ctx, tx, jobKindFor(kind), RunPayload{RunID: runID}, jobs.EnqueueOptions{
		DedupeKey: fmt.Sprintf("%s:%s:%s", jobKindFor(kind), j.ID, srv.ID), CreatedBy: a.name(), CreatedByID: a.ID,
		TargetKind: "backup_job", TargetID: j.ID.String(), ID: queueID,
	}); err != nil {
		var dup *jobs.DuplicateError
		if errors.As(err, &dup) {
			return sqlc.BackupRun{}, fmt.Errorf("%w (%s on %s)", ErrBusy, kind, srv.Name)
		}
		return sqlc.BackupRun{}, err
	}
	pj := []byte("{}")
	if params != nil {
		if pj, err = json.Marshal(params); err != nil {
			return sqlc.BackupRun{}, err
		}
	}
	run, err := q.CreateBackupRun(ctx, sqlc.CreateBackupRunParams{ID: runID, JobID: j.ID, ServerID: nullUUID(srv.ID), ServerName: textutil.Clean(srv.Name, 256),
		Kind: kind, Trigger: trigger, SnapshotID: snapshot, Params: pj, RequestedBy: a.name()})
	if err != nil {
		return sqlc.BackupRun{}, err
	}
	if err := q.SetBackupRunQueueJob(ctx, sqlc.SetBackupRunQueueJobParams{ID: runID, JobQueueID: nullUUID(queueID)}); err != nil {
		return sqlc.BackupRun{}, err
	}
	run.JobQueueID = nullUUID(queueID)
	return run, nil
}

// queueForServers queues one run per server; busy servers are skipped. It
// returns ErrBusy when every server is busy.
func (s *Service) queueForServers(ctx context.Context, tx sqlc.DBTX, j sqlc.BackupJob, servers []jobServer, kind, trigger, snapshot string,
	a Actor) ([]sqlc.BackupRun, error) {
	var out []sqlc.BackupRun
	var busy error
	for _, srv := range servers {
		r, err := s.queueRun(ctx, tx, j, srv, kind, trigger, snapshot, nil, a)
		if errors.Is(err, ErrBusy) {
			busy = err
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		if busy != nil {
			return nil, busy
		}
		return nil, invalidf("the job has no servers (empty logical cluster or no member with the role)")
	}
	return out, nil
}

func (s *Service) withTx(ctx context.Context, fn func(tx sqlc.DBTX, q *sqlc.Queries) error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(tx, s.q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RunJob queues a manual backup of a job (one run per server).
func (s *Service) RunJob(ctx context.Context, jobID uuid.UUID, a Actor) ([]sqlc.BackupRun, error) {
	var out []sqlc.BackupRun
	err := s.withTx(ctx, func(tx sqlc.DBTX, q *sqlc.Queries) error {
		j, err := q.GetBackupJobForUpdate(ctx, jobID)
		if err != nil {
			return notFound(err, "backup job")
		}
		servers, err := s.jobServers(ctx, q, j)
		if err != nil {
			return err
		}
		out, err = s.queueForServers(ctx, tx, j, servers, RunBackup, TriggerManual, "", a)
		return err
	})
	return out, err
}

// selectServers returns the servers of a job, or only serverID (which must
// belong to the job) when set.
func (s *Service) selectServers(ctx context.Context, q *sqlc.Queries, j sqlc.BackupJob, serverID uuid.UUID) ([]jobServer, error) {
	servers, err := s.jobServers(ctx, q, j)
	if err != nil {
		return nil, err
	}
	if serverID == uuid.Nil {
		return servers, nil
	}
	for _, srv := range servers {
		if srv.ID == serverID {
			return []jobServer{srv}, nil
		}
	}
	return nil, invalidf("the server does not belong to the job")
}

// RunRestoreTest queues restore tests (snapshot "" = newest snapshot).
func (s *Service) RunRestoreTest(ctx context.Context, jobID, serverID uuid.UUID, snapshot string, a Actor) ([]sqlc.BackupRun, error) {
	if snapshot != "" && !ValidSnapshotID(snapshot) {
		return nil, invalidf("invalid snapshot id")
	}
	var out []sqlc.BackupRun
	err := s.withTx(ctx, func(tx sqlc.DBTX, q *sqlc.Queries) error {
		j, err := q.GetBackupJobForUpdate(ctx, jobID)
		if err != nil {
			return notFound(err, "backup job")
		}
		servers, err := s.selectServers(ctx, q, j, serverID)
		if err != nil {
			return err
		}
		out, err = s.queueForServers(ctx, tx, j, servers, RunRestoreTest, TriggerManual, snapshot, a)
		return err
	})
	return out, err
}

// ValidateRestore checks restore parameters against the job.
func ValidateRestore(j Job, p RestoreParams) error {
	if p.TargetPath == "" && len(p.Databases) == 0 {
		return invalidf("nothing to restore: set a target path or databases")
	}
	if p.TargetPath != "" {
		if len(p.TargetPath) > 4096 || hasControl(p.TargetPath) || !filepath.IsAbs(p.TargetPath) ||
			filepath.Clean(p.TargetPath) != p.TargetPath || p.TargetPath == "/" {
			return invalidf("target path must be a clean absolute path (not /)")
		}
	} else if len(p.SourceLabels) > 0 {
		return invalidf("source labels need a target path")
	}
	src := map[string]Source{}
	for _, s := range j.SourceList {
		src[s.Label] = s
	}
	seen := map[string]bool{}
	for _, l := range p.SourceLabels {
		s, ok := src[l]
		if !ok || s.Directory == nil {
			return invalidf("%q is not a directory source of the job", l)
		}
		if seen[l] {
			return invalidf("duplicate source label %q", l)
		}
		seen[l] = true
	}
	if p.TargetPath != "" && len(p.SourceLabels) == 0 {
		hasDir := false
		for _, s := range j.SourceList {
			hasDir = hasDir || s.Directory != nil
		}
		if !hasDir {
			return invalidf("the job has no directory sources; target path not applicable")
		}
	}
	targets := map[string]bool{}
	for _, d := range p.Databases {
		s, ok := src[d.SourceLabel]
		if !ok || s.Database == nil {
			return invalidf("%q is not a database source of the job", d.SourceLabel)
		}
		if seen["db:"+d.SourceLabel] {
			return invalidf("duplicate database %q", d.SourceLabel)
		}
		seen["db:"+d.SourceLabel] = true
		t := *s.Database
		t.Name = d.TargetName
		if err := ValidateDatabase(t, d.Create); err != nil {
			return err
		}
		key := s.Database.Kind + "|" + s.Database.Host + "|" + d.TargetName
		if targets[key] {
			return invalidf("two databases restore into %q", d.TargetName)
		}
		targets[key] = true
	}
	return nil
}

// Restore queues a restore of a snapshot on one server of the job. The
// caller enforces the confirmation (job name) and a fresh MFA.
func (s *Service) Restore(ctx context.Context, in RestoreInput, a Actor) (sqlc.BackupRun, error) {
	if !ValidSnapshotID(in.SnapshotID) {
		return sqlc.BackupRun{}, invalidf("invalid snapshot id")
	}
	job, err := s.GetJob(ctx, in.JobID)
	if err != nil {
		return sqlc.BackupRun{}, err
	}
	if err := ValidateRestore(job, in.RestoreParams); err != nil {
		return sqlc.BackupRun{}, err
	}
	var out sqlc.BackupRun
	err = s.withTx(ctx, func(tx sqlc.DBTX, q *sqlc.Queries) error {
		j, err := q.GetBackupJobForUpdate(ctx, in.JobID)
		if err != nil {
			return notFound(err, "backup job")
		}
		if in.ServerID == uuid.Nil && j.ClusterID.Valid {
			return invalidf("server is required for cluster jobs")
		}
		servers, err := s.selectServers(ctx, q, j, in.ServerID)
		if err != nil {
			return err
		}
		out, err = s.queueRun(ctx, tx, j, servers[0], RunRestore, TriggerManual, in.SnapshotID, in.RestoreParams, a)
		return err
	})
	return out, err
}

// Snapshots is the result of ListSnapshots.
type Snapshots struct {
	ServerID   uuid.UUID
	ServerName string
	Items      []*agentv1.BackupSnapshot
	Truncated  bool
}

// ListSnapshots lists the snapshots of a job on one server (serverID may be
// Nil for single-server jobs).
func (s *Service) ListSnapshots(ctx context.Context, jobID, serverID uuid.UUID, limit int, a Actor) (Snapshots, error) {
	j, err := s.q.GetBackupJob(ctx, jobID)
	if err != nil {
		return Snapshots{}, notFound(err, "backup job")
	}
	if serverID == uuid.Nil && j.ClusterID.Valid {
		return Snapshots{}, invalidf("server is required for cluster jobs")
	}
	servers, err := s.selectServers(ctx, s.q, j, serverID)
	if err != nil {
		return Snapshots{}, err
	}
	srv := servers[0]
	out := Snapshots{ServerID: srv.ID, ServerName: srv.Name}
	if limit <= 0 || limit > s.cfg.SnapshotListLimit {
		limit = s.cfg.SnapshotListLimit
	}
	repo, err := s.repository(ctx, j, srv.ID)
	if err != nil {
		return out, err
	}
	if repo.GetEngine() == agentv1.BackupEngine_BACKUP_ENGINE_AUTO {
		return out, nil // no backup yet
	}
	actx, cancel := context.WithTimeout(ctx, s.cfg.ActionTimeout.Duration)
	defer cancel()
	res, err := s.agent.Do(actx, Call{ServerID: srv.ID, RequestedBy: a.name()}, &agentv1.BackupAction{Op: &agentv1.BackupAction_ListSnapshots{
		ListSnapshots: &agentv1.ListBackupSnapshots{Repository: repo, Limit: uint32(limit)}}})
	if err != nil {
		return out, err
	}
	out.Items = res.GetBackupSnapshots().GetSnapshots()
	out.Truncated = res.GetBackupSnapshots().GetTruncated()
	return out, nil
}

// repository builds the agent repository of a job on a server (with
// credentials and key). Engine AUTO means no backup was made yet.
func (s *Service) repository(ctx context.Context, j sqlc.BackupJob, serverID uuid.UUID) (*agentv1.BackupRepository, error) {
	t, err := s.q.GetBackupTarget(ctx, j.TargetID)
	if err != nil {
		return nil, notFound(err, "backup target")
	}
	creds, err := s.targetCreds(t)
	if err != nil {
		return nil, err
	}
	key, err := s.jobKey(j)
	if err != nil {
		return nil, err
	}
	rr, err := s.q.UpsertBackupRepository(ctx, sqlc.UpsertBackupRepositoryParams{JobID: j.ID, ServerID: serverID, RepoID: RepoID(j.ID, serverID)})
	if err != nil {
		return nil, err
	}
	return &agentv1.BackupRepository{
		JobId: rr.RepoID.String(),
		S3: &agentv1.BackupS3Target{Endpoint: t.Endpoint, Bucket: t.Bucket, Prefix: t.Prefix, Region: t.Region,
			AccessKeyId: creds.AccessKeyID, SecretAccessKey: creds.SecretAccessKey, PathStyle: t.PathStyle},
		Encryption: &agentv1.BackupEncryption{Key: key},
		Engine:     engineProto(rr.Engine),
	}, nil
}

// sourcesProto builds the agent sources (with passwords).
func (s *Service) sourcesProto(j sqlc.BackupJob) ([]*agentv1.BackupSource, map[string]DatabaseSource, error) {
	job, err := decodeJob(j, nil)
	if err != nil {
		return nil, nil, err
	}
	pw, err := s.openSecrets(j)
	if err != nil {
		return nil, nil, err
	}
	dbs := map[string]DatabaseSource{}
	out := make([]*agentv1.BackupSource, 0, len(job.SourceList))
	for _, src := range job.SourceList {
		bs := &agentv1.BackupSource{Label: src.Label}
		switch {
		case src.Directory != nil:
			bs.Source = &agentv1.BackupSource_Directory{Directory: &agentv1.BackupDirectorySource{Path: src.Directory.Path,
				Include: src.Directory.Include, Exclude: src.Directory.Exclude}}
		case src.Database != nil:
			d := *src.Database
			d.Password = pw[src.Label]
			dbs[src.Label] = d
			bs.Source = &agentv1.BackupSource_Database{Database: d.Proto()}
		default:
			continue
		}
		out = append(out, bs)
	}
	return out, dbs, nil
}

// ErrorMessage returns a run error for storage (bounded).
func errorMessage(err error) string {
	return truncate(strings.TrimSpace(err.Error()), 2000)
}
