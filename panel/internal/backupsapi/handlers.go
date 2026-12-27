package backupsapi

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/velero"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

func errMissing(what string) error { return fmt.Errorf("%s is required", what) }

// ---------------------------------------------------------------- targets

// ListTargets implements BackupServiceHandler.
func (s *Service) ListTargets(ctx context.Context, _ *connect.Request[apiv1.ListBackupTargetsRequest]) (*connect.Response[apiv1.ListBackupTargetsResponse], error) {
	ts, err := s.o.Backups.ListTargets(ctx)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListBackupTargetsResponse{}
	for _, t := range ts {
		out.Targets = append(out.Targets, targetToProto(t))
	}
	return connect.NewResponse(out), nil
}

// targetDetails are the audit details of a target change (no secrets).
func targetDetails(in backups.TargetInput) map[string]any {
	d := map[string]any{"name": in.Name, "endpoint": in.Endpoint, "bucket": in.Bucket, "prefix": in.Prefix, "region": in.Region,
		"path_style": in.PathStyle, "credentials_changed": in.AccessKeyID != "" || in.SecretAccessKey != ""}
	if in.AccessKeyID != "" {
		d["access_key_hint"] = backups.AccessKeyHint(in.AccessKeyID)
	}
	return d
}

// CreateTarget implements BackupServiceHandler.
func (s *Service) CreateTarget(ctx context.Context, req *connect.Request[apiv1.CreateBackupTargetRequest]) (*connect.Response[apiv1.BackupTarget], error) {
	m := req.Msg
	in := backups.TargetInput{Name: m.GetName(), Endpoint: m.GetEndpoint(), Bucket: m.GetBucket(), Prefix: m.GetPrefix(),
		Region: m.GetRegion(), PathStyle: m.GetPathStyle(), AccessKeyID: m.GetAccessKeyId(), SecretAccessKey: m.GetSecretAccessKey()}
	e := actorEntry(ctx, "backup.target.create", "backup_target", "")
	e.Details = targetDetails(in)
	t, err := s.o.Backups.CreateTarget(ctx, in, s.actor(ctx))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.TargetID = t.ID.String()
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(targetToProto(t)), nil
}

// UpdateTarget implements BackupServiceHandler.
func (s *Service) UpdateTarget(ctx context.Context, req *connect.Request[apiv1.UpdateBackupTargetRequest]) (*connect.Response[apiv1.BackupTarget], error) {
	m := req.Msg
	e := actorEntry(ctx, "backup.target.update", "backup_target", m.GetId())
	id, err := parseID(m.GetId(), "target id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	in := backups.TargetInput{Name: m.GetName(), Endpoint: m.GetEndpoint(), Bucket: m.GetBucket(), Prefix: m.GetPrefix(),
		Region: m.GetRegion(), PathStyle: m.GetPathStyle(), AccessKeyID: m.GetAccessKeyId(), SecretAccessKey: m.GetSecretAccessKey()}
	e.Details = targetDetails(in)
	t, err := s.o.Backups.UpdateTarget(ctx, id, m.GetVersion(), in, s.actor(ctx))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(targetToProto(t)), nil
}

// DeleteTarget implements BackupServiceHandler.
func (s *Service) DeleteTarget(ctx context.Context, req *connect.Request[apiv1.DeleteBackupTargetRequest]) (*connect.Response[apiv1.DeleteBackupTargetResponse], error) {
	e := actorEntry(ctx, "backup.target.delete", "backup_target", req.Msg.GetId())
	id, err := parseID(req.Msg.GetId(), "target id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	t, err := s.o.Backups.GetTarget(ctx, id)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["name"] = t.Name
	if err := confirm(req.Msg.GetConfirmName(), t.Name); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.o.Backups.DeleteTarget(ctx, id); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DeleteBackupTargetResponse{}), nil
}

// ------------------------------------------------------------------- jobs

// jobDetails are the audit details of a job change (no passwords).
func jobDetails(in backups.JobInput) map[string]any {
	var dirs, dbs, withPw []string
	for _, src := range in.Sources {
		switch {
		case src.Directory != nil:
			dirs = append(dirs, src.Directory.Path)
		case src.Database != nil:
			dbs = append(dbs, src.Database.Kind+":"+src.Database.Name)
			if src.Database.Password != "" {
				withPw = append(withPw, src.Label)
			}
		}
	}
	sort.Strings(withPw)
	d := map[string]any{"name": in.Name, "enabled": in.Enabled, "target_id": in.TargetID.String(), "engine": in.Engine,
		"schedule": in.Schedule, "timezone": in.Timezone, "directories": dirs, "databases": dbs, "passwords_set": withPw,
		"retention": in.Retention, "restore_test_enabled": in.RestoreTestEnabled, "restore_test_schedule": in.RestoreTestSchedule}
	if in.ServerID != uuid.Nil {
		d["server_id"] = in.ServerID.String()
	}
	if in.ClusterID != uuid.Nil {
		d["cluster_id"] = in.ClusterID.String()
		d["cluster_role"] = in.ClusterRole
	}
	return d
}

// ListJobs implements BackupServiceHandler.
func (s *Service) ListJobs(ctx context.Context, req *connect.Request[apiv1.ListBackupJobsRequest]) (*connect.Response[apiv1.ListBackupJobsResponse], error) {
	srv, err := parseOptionalID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	cl, err := parseOptionalID(req.Msg.GetClusterId(), "cluster id")
	if err != nil {
		return nil, err
	}
	js, err := s.o.Backups.ListJobs(ctx, srv, cl)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListBackupJobsResponse{}
	for _, j := range js {
		out.Jobs = append(out.Jobs, jobToProto(j))
	}
	return connect.NewResponse(out), nil
}

// CreateJob implements BackupServiceHandler.
func (s *Service) CreateJob(ctx context.Context, req *connect.Request[apiv1.CreateBackupJobRequest]) (*connect.Response[apiv1.BackupJob], error) {
	e := actorEntry(ctx, "backup.job.create", "backup_job", "")
	in, err := jobInput(req.Msg.GetJob())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details = jobDetails(in)
	j, err := s.o.Backups.CreateJob(ctx, in, s.actor(ctx))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.TargetID = j.ID.String()
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(jobToProto(j)), nil
}

// UpdateJob implements BackupServiceHandler.
func (s *Service) UpdateJob(ctx context.Context, req *connect.Request[apiv1.UpdateBackupJobRequest]) (*connect.Response[apiv1.BackupJob], error) {
	e := actorEntry(ctx, "backup.job.update", "backup_job", req.Msg.GetId())
	id, err := parseID(req.Msg.GetId(), "job id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	in, err := jobInput(req.Msg.GetJob())
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details = jobDetails(in)
	j, err := s.o.Backups.UpdateJob(ctx, id, req.Msg.GetVersion(), in, s.actor(ctx))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(jobToProto(j)), nil
}

func (s *Service) job(ctx context.Context, raw string, e *audit.Entry) (backups.Job, error) {
	id, err := parseID(raw, "job id")
	if err != nil {
		return backups.Job{}, err
	}
	j, err := s.o.Backups.GetJob(ctx, id)
	if err != nil {
		return backups.Job{}, err
	}
	e.Details["job"] = j.Name
	return j, nil
}

// DeleteJob implements BackupServiceHandler.
func (s *Service) DeleteJob(ctx context.Context, req *connect.Request[apiv1.DeleteBackupJobRequest]) (*connect.Response[apiv1.DeleteBackupJobResponse], error) {
	e := actorEntry(ctx, "backup.job.delete", "backup_job", req.Msg.GetId())
	j, err := s.job(ctx, req.Msg.GetId(), &e)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := confirm(req.Msg.GetConfirmName(), j.Name); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	// Deleting a job destroys its sealed encryption key: every snapshot in
	// the bucket becomes unreadable (dangerous action, SECURITY.md 4.6).
	if err := s.requireFreshMFA(ctx); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.o.Backups.DeleteJob(ctx, j.ID); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DeleteBackupJobResponse{}), nil
}

func runIDs(runs []sqlc.BackupRun) []string {
	out := make([]string, 0, len(runs))
	for _, r := range runs {
		out = append(out, r.ID.String())
	}
	return out
}

// RunJob implements BackupServiceHandler.
func (s *Service) RunJob(ctx context.Context, req *connect.Request[apiv1.RunBackupJobRequest]) (*connect.Response[apiv1.RunBackupJobResponse], error) {
	e := actorEntry(ctx, "backup.job.run", "backup_job", req.Msg.GetId())
	j, err := s.job(ctx, req.Msg.GetId(), &e)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	runs, err := s.o.Backups.RunJob(ctx, j.ID, s.actor(ctx))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["runs"] = runIDs(runs)
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	out := &apiv1.RunBackupJobResponse{}
	for _, r := range runs {
		out.Runs = append(out.Runs, runToProto(r, j.Name))
	}
	return connect.NewResponse(out), nil
}

// ListRuns implements BackupServiceHandler.
func (s *Service) ListRuns(ctx context.Context, req *connect.Request[apiv1.ListBackupRunsRequest]) (*connect.Response[apiv1.ListBackupRunsResponse], error) {
	m := req.Msg
	f := backups.RunFilter{Kind: runKindName(m.GetKind()), Limit: int(m.GetLimit())}
	var err error
	if f.JobID, err = parseOptionalID(m.GetJobId(), "job id"); err != nil {
		return nil, err
	}
	if f.ServerID, err = parseOptionalID(m.GetServerId(), "server id"); err != nil {
		return nil, err
	}
	if f.BeforeID, err = parseOptionalID(m.GetBeforeId(), "before id"); err != nil {
		return nil, err
	}
	rows, err := s.o.Backups.ListRuns(ctx, f)
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListBackupRunsResponse{}
	for _, r := range rows {
		out.Runs = append(out.Runs, runRowToProto(r))
	}
	return connect.NewResponse(out), nil
}

// ListSnapshots implements BackupServiceHandler (asks the agent).
func (s *Service) ListSnapshots(ctx context.Context, req *connect.Request[apiv1.ListBackupSnapshotsRequest]) (*connect.Response[apiv1.ListBackupSnapshotsResponse], error) {
	job, err := parseID(req.Msg.GetJobId(), "job id")
	if err != nil {
		return nil, err
	}
	srv, err := parseOptionalID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	snaps, err := s.o.Backups.ListSnapshots(ctx, job, srv, int(req.Msg.GetLimit()), s.actor(ctx))
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListBackupSnapshotsResponse{Truncated: snaps.Truncated}
	for _, sn := range snaps.Items {
		out.Snapshots = append(out.Snapshots, snapshotToProto(sn))
	}
	return connect.NewResponse(out), nil
}

// Restore implements BackupServiceHandler: confirm_name must equal the job
// name and a fresh second factor is required.
func (s *Service) Restore(ctx context.Context, req *connect.Request[apiv1.RestoreBackupRequest]) (*connect.Response[apiv1.RestoreBackupResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "backup.restore", "backup_job", m.GetJobId())
	e.Details["snapshot_id"] = m.GetSnapshotId()
	e.Details["target_path"] = m.GetTargetPath()
	e.Details["overwrite"] = m.GetOverwrite()
	e.Details["source_labels"] = m.GetSourceLabels()
	in := backups.RestoreInput{SnapshotID: m.GetSnapshotId(), RestoreParams: backups.RestoreParams{TargetPath: m.GetTargetPath(),
		Overwrite: m.GetOverwrite(), SourceLabels: m.GetSourceLabels()}}
	var dbs []string
	for _, d := range m.GetDatabases() {
		in.Databases = append(in.Databases, backups.DatabaseRestore{SourceLabel: d.GetSourceLabel(), TargetName: d.GetTargetName(), Create: d.GetCreate()})
		dbs = append(dbs, d.GetSourceLabel()+"->"+d.GetTargetName())
	}
	e.Details["databases"] = dbs
	j, err := s.job(ctx, m.GetJobId(), &e)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := confirm(m.GetConfirmName(), j.Name); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.requireFreshMFA(ctx); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	in.JobID = j.ID
	if in.ServerID, err = parseOptionalID(m.GetServerId(), "server id"); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if in.ServerID != uuid.Nil {
		e.Details["server_id"] = in.ServerID.String()
	}
	run, err := s.o.Backups.Restore(ctx, in, s.actor(ctx))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["run"] = run.ID.String()
	e.Details["server_id"] = idStr(run.ServerID)
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RestoreBackupResponse{Run: runToProto(run, j.Name)}), nil
}

// RunRestoreTest implements BackupServiceHandler.
func (s *Service) RunRestoreTest(ctx context.Context, req *connect.Request[apiv1.RunBackupRestoreTestRequest]) (*connect.Response[apiv1.RunBackupRestoreTestResponse], error) {
	m := req.Msg
	e := actorEntry(ctx, "backup.restore_test", "backup_job", m.GetJobId())
	e.Details["snapshot_id"] = m.GetSnapshotId()
	j, err := s.job(ctx, m.GetJobId(), &e)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	srv, err := parseOptionalID(m.GetServerId(), "server id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	runs, err := s.o.Backups.RunRestoreTest(ctx, j.ID, srv, m.GetSnapshotId(), s.actor(ctx))
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["runs"] = runIDs(runs)
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	out := &apiv1.RunBackupRestoreTestResponse{}
	for _, r := range runs {
		out.Runs = append(out.Runs, runToProto(r, j.Name))
	}
	return connect.NewResponse(out), nil
}

// ----------------------------------------------------------------- velero

// VeleroHandler implements VeleroServiceHandler (a separate type because
// both services have a Restore method).
type VeleroHandler struct{ s *Service }

var _ apiv1connect.VeleroServiceHandler = VeleroHandler{}

// Velero returns the VeleroServiceHandler.
func (s *Service) Velero() VeleroHandler { return VeleroHandler{s: s} }

func (h VeleroHandler) velero() (Velero, error) {
	s := h.s
	if s.o.Velero == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("velero integration is not available"))
	}
	return s.o.Velero, nil
}

// ListBackups implements VeleroServiceHandler.
func (h VeleroHandler) ListBackups(ctx context.Context, req *connect.Request[apiv1.ListVeleroBackupsRequest]) (*connect.Response[apiv1.ListVeleroBackupsResponse], error) {
	s := h.s
	v, err := h.velero()
	if err != nil {
		return nil, err
	}
	cl, err := parseID(req.Msg.GetClusterId(), "cluster id")
	if err != nil {
		return nil, err
	}
	list, installed, err := v.ListBackups(ctx, cl, veleroActor(ctx))
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListVeleroBackupsResponse{Installed: installed, Namespace: v.Namespace()}
	for _, b := range list {
		out.Backups = append(out.Backups, veleroBackupToProto(b))
	}
	return connect.NewResponse(out), nil
}

// ListSchedules implements VeleroServiceHandler.
func (h VeleroHandler) ListSchedules(ctx context.Context, req *connect.Request[apiv1.ListVeleroSchedulesRequest]) (*connect.Response[apiv1.ListVeleroSchedulesResponse], error) {
	s := h.s
	v, err := h.velero()
	if err != nil {
		return nil, err
	}
	cl, err := parseID(req.Msg.GetClusterId(), "cluster id")
	if err != nil {
		return nil, err
	}
	list, installed, err := v.ListSchedules(ctx, cl, veleroActor(ctx))
	if err != nil {
		return nil, s.toConnect(err)
	}
	out := &apiv1.ListVeleroSchedulesResponse{Installed: installed, Namespace: v.Namespace()}
	for _, sc := range list {
		out.Schedules = append(out.Schedules, veleroScheduleToProto(sc))
	}
	return connect.NewResponse(out), nil
}

// CreateBackup implements VeleroServiceHandler.
func (h VeleroHandler) CreateBackup(ctx context.Context, req *connect.Request[apiv1.CreateVeleroBackupRequest]) (*connect.Response[apiv1.CreateVeleroBackupResponse], error) {
	s := h.s
	m := req.Msg
	e := actorEntry(ctx, "velero.backup.create", "k8s_cluster", m.GetClusterId())
	in := velero.BackupInput{Name: m.GetName(), IncludedNamespaces: m.GetIncludedNamespaces(), ExcludedNamespaces: m.GetExcludedNamespaces(),
		TTLHours: m.GetTtlHours(), StorageLocation: m.GetStorageLocation(), SnapshotVolumes: m.GetSnapshotVolumes()}
	e.Details = map[string]any{"name": in.Name, "included_namespaces": in.IncludedNamespaces, "excluded_namespaces": in.ExcludedNamespaces,
		"ttl_hours": in.TTLHours, "storage_location": in.StorageLocation, "snapshot_volumes": in.SnapshotVolumes}
	v, err := h.velero()
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	cl, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	b, err := v.CreateBackup(ctx, cl, veleroActor(ctx), in)
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["name"] = b.Name
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CreateVeleroBackupResponse{Backup: veleroBackupToProto(b)}), nil
}

// Restore implements VeleroServiceHandler: confirm_name must equal the
// backup name and a fresh second factor is required.
func (h VeleroHandler) Restore(ctx context.Context, req *connect.Request[apiv1.VeleroRestoreRequest]) (*connect.Response[apiv1.VeleroRestoreResponse], error) {
	s, m := h.s, req.Msg
	e := actorEntry(ctx, "velero.restore", "k8s_cluster", m.GetClusterId())
	e.Details = map[string]any{"backup": m.GetBackupName(), "restore": m.GetRestoreName(), "included_namespaces": m.GetIncludedNamespaces(),
		"namespace_mapping": m.GetNamespaceMapping()}
	v, err := h.velero()
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	cl, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if m.GetBackupName() == "" {
		return nil, s.fail(ctx, e, invalid(errMissing("backup_name")))
	}
	if err := confirm(m.GetConfirmName(), m.GetBackupName()); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	if err := s.requireFreshMFA(ctx); err != nil {
		return nil, s.fail(ctx, e, err)
	}
	r, err := v.Restore(ctx, cl, veleroActor(ctx), velero.RestoreInput{BackupName: m.GetBackupName(), RestoreName: m.GetRestoreName(),
		IncludedNamespaces: m.GetIncludedNamespaces(), NamespaceMapping: m.GetNamespaceMapping()})
	if err != nil {
		return nil, s.fail(ctx, e, err)
	}
	e.Details["restore"] = r.Name
	if err := s.ok(ctx, e); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.VeleroRestoreResponse{Restore: &apiv1.VeleroRestore{Name: r.Name, BackupName: r.BackupName, Phase: r.Phase}}), nil
}
