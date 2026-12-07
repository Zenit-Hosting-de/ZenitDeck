package backupsapi

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/velero"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func tsp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return tsp(*t)
}

func idStr(id uuid.NullUUID) string {
	if !id.Valid {
		return ""
	}
	return id.UUID.String()
}

func targetToProto(t backups.Target) *apiv1.BackupTarget {
	return &apiv1.BackupTarget{Id: t.ID.String(), Name: t.Name, Endpoint: t.Endpoint, Bucket: t.Bucket, Prefix: t.Prefix,
		Region: t.Region, PathStyle: t.PathStyle, AccessKeyHint: t.AccessKeyHint, JobCount: t.JobCount, Version: t.Version,
		CreatedAt: tsp(t.CreatedAt), UpdatedAt: tsp(t.UpdatedAt)}
}

var dbTypes = map[string]apiv1.BackupDatabaseType{
	backups.DBPostgres: apiv1.BackupDatabaseType_BACKUP_DATABASE_TYPE_POSTGRES,
	backups.DBMySQL:    apiv1.BackupDatabaseType_BACKUP_DATABASE_TYPE_MYSQL,
	backups.DBMariaDB:  apiv1.BackupDatabaseType_BACKUP_DATABASE_TYPE_MARIADB,
}

func dbKind(t apiv1.BackupDatabaseType) string {
	for k, v := range dbTypes {
		if v == t {
			return k
		}
	}
	return ""
}

// sourcesToProto converts sources; passwords are never returned.
func sourcesToProto(src []backups.Source, pwSet map[string]bool) []*apiv1.BackupSourceSpec {
	out := make([]*apiv1.BackupSourceSpec, 0, len(src))
	for _, s := range src {
		p := &apiv1.BackupSourceSpec{Label: s.Label}
		switch {
		case s.Directory != nil:
			p.Source = &apiv1.BackupSourceSpec_Directory{Directory: &apiv1.BackupDirectorySpec{Path: s.Directory.Path,
				Include: s.Directory.Include, Exclude: s.Directory.Exclude}}
		case s.Database != nil:
			p.Source = &apiv1.BackupSourceSpec_Database{Database: &apiv1.BackupDatabaseSpec{Type: dbTypes[s.Database.Kind],
				Name: s.Database.Name, Host: s.Database.Host, Port: s.Database.Port, Username: s.Database.Username,
				HasPassword: pwSet[s.Label]}}
		}
		out = append(out, p)
	}
	return out
}

func sourcesFromProto(in []*apiv1.BackupSourceSpec) []backups.Source {
	out := make([]backups.Source, 0, len(in))
	for _, p := range in {
		s := backups.Source{Label: p.GetLabel()}
		if d := p.GetDirectory(); d != nil {
			s.Directory = &backups.DirectorySource{Path: d.GetPath(), Include: d.GetInclude(), Exclude: d.GetExclude()}
		}
		if d := p.GetDatabase(); d != nil {
			s.Database = &backups.DatabaseSource{Kind: dbKind(d.GetType()), Name: d.GetName(), Host: d.GetHost(), Port: d.GetPort(),
				Username: d.GetUsername(), Password: d.GetPassword()}
		}
		out = append(out, s)
	}
	return out
}

func jobInput(spec *apiv1.BackupJobSpec) (backups.JobInput, error) {
	if spec == nil {
		return backups.JobInput{}, invalid(errMissing("job"))
	}
	target, err := parseID(spec.GetTargetId(), "target id")
	if err != nil {
		return backups.JobInput{}, err
	}
	srv, err := parseOptionalID(spec.GetServerId(), "server id")
	if err != nil {
		return backups.JobInput{}, err
	}
	cl, err := parseOptionalID(spec.GetClusterId(), "cluster id")
	if err != nil {
		return backups.JobInput{}, err
	}
	r := spec.GetRetention()
	return backups.JobInput{Name: spec.GetName(), Description: spec.GetDescription(), Enabled: spec.GetEnabled(), TargetID: target,
		ServerID: srv, ClusterID: cl, ClusterRole: spec.GetClusterRole(), Sources: sourcesFromProto(spec.GetSources()),
		Engine: spec.GetEngine(), Schedule: spec.GetSchedule(), Timezone: spec.GetTimezone(),
		Retention: backups.Retention{KeepLast: r.GetKeepLast(), KeepDaily: r.GetKeepDaily(), KeepWeekly: r.GetKeepWeekly(),
			KeepMonthly: r.GetKeepMonthly(), KeepYearly: r.GetKeepYearly()},
		RestoreTestEnabled: spec.GetRestoreTestEnabled(), RestoreTestSchedule: spec.GetRestoreTestSchedule()}, nil
}

func jobToProto(j backups.Job) *apiv1.BackupJob {
	r := j.RetentionPolicy
	out := &apiv1.BackupJob{Id: j.ID.String(), Name: j.Name, Description: j.Description, Enabled: j.Enabled,
		TargetId: j.TargetID.String(), TargetName: j.TargetName, ServerId: idStr(j.ServerID), ServerName: j.ServerName,
		ClusterId: idStr(j.ClusterID), ClusterName: j.ClusterName, ClusterRole: j.ClusterRole,
		Sources: sourcesToProto(j.SourceList, j.PasswordSet), Schedule: j.Schedule, Timezone: j.Timezone,
		Retention: &apiv1.BackupRetentionSpec{KeepLast: r.KeepLast, KeepDaily: r.KeepDaily, KeepWeekly: r.KeepWeekly,
			KeepMonthly: r.KeepMonthly, KeepYearly: r.KeepYearly},
		Engine: j.Engine, RestoreTestEnabled: j.RestoreTestEnabled, RestoreTestSchedule: j.RestoreTestSchedule,
		NextRunAt: tsPtr(j.NextRunAt), NextRestoreTestAt: tsPtr(j.NextRestoreTestAt), Version: j.Version,
		CreatedAt: tsp(j.CreatedAt), UpdatedAt: tsp(j.UpdatedAt)}
	if j.LastRun != nil {
		out.LastRun = runToProto(*j.LastRun, j.Name)
	}
	if j.LastRestoreTest != nil {
		out.LastRestoreTest = runToProto(*j.LastRestoreTest, j.Name)
	}
	return out
}

var runKinds = map[string]apiv1.BackupRunKind{
	backups.RunBackup:      apiv1.BackupRunKind_BACKUP_RUN_KIND_BACKUP,
	backups.RunRestore:     apiv1.BackupRunKind_BACKUP_RUN_KIND_RESTORE,
	backups.RunRestoreTest: apiv1.BackupRunKind_BACKUP_RUN_KIND_RESTORE_TEST,
}

var runStatuses = map[string]apiv1.BackupRunStatus{
	backups.StatusQueued:    apiv1.BackupRunStatus_BACKUP_RUN_STATUS_QUEUED,
	backups.StatusRunning:   apiv1.BackupRunStatus_BACKUP_RUN_STATUS_RUNNING,
	backups.StatusSucceeded: apiv1.BackupRunStatus_BACKUP_RUN_STATUS_SUCCEEDED,
	backups.StatusFailed:    apiv1.BackupRunStatus_BACKUP_RUN_STATUS_FAILED,
	backups.StatusCanceled:  apiv1.BackupRunStatus_BACKUP_RUN_STATUS_CANCELED,
}

func runKindName(k apiv1.BackupRunKind) string {
	for n, v := range runKinds {
		if v == k {
			return n
		}
	}
	return ""
}

func u64(v int64) uint64 {
	if v < 0 {
		return 0
	}
	return uint64(v)
}

func runToProto(r sqlc.BackupRun, jobName string) *apiv1.BackupRun {
	out := &apiv1.BackupRun{Id: r.ID.String(), JobId: r.JobID.String(), JobName: jobName, ServerId: idStr(r.ServerID),
		ServerName: r.ServerName, Kind: runKinds[r.Kind], Trigger: r.Trigger, Status: runStatuses[r.Status],
		SnapshotId: r.SnapshotID, Engine: r.Engine, Files: u64(r.Files), Bytes: u64(r.Bytes), StoredBytes: u64(r.StoredBytes),
		Error: r.Error, RequestedBy: r.RequestedBy, CreatedAt: tsp(r.CreatedAt), StartedAt: tsPtr(r.StartedAt),
		FinishedAt: tsPtr(r.FinishedAt), QueueJobId: idStr(r.JobQueueID)}
	_ = json.Unmarshal(r.Warnings, &out.Warnings)
	var checks []backups.Check
	_ = json.Unmarshal(r.Checks, &checks)
	for _, c := range checks {
		out.Checks = append(out.Checks, &apiv1.BackupRunCheck{Label: c.Label, Ok: c.OK, Files: c.Files, Bytes: c.Bytes, Message: c.Message})
	}
	if r.Kind == backups.RunRestore {
		var p backups.RestoreParams
		if json.Unmarshal(r.Params, &p) == nil {
			out.TargetPath = p.TargetPath
			for _, d := range p.Databases {
				out.Databases = append(out.Databases, d.TargetName)
			}
		}
	}
	return out
}

func runRowToProto(r sqlc.ListBackupRunsRow) *apiv1.BackupRun {
	return runToProto(sqlc.BackupRun{ID: r.ID, JobID: r.JobID, ServerID: r.ServerID, ServerName: r.ServerName, Kind: r.Kind,
		Trigger: r.Trigger, Status: r.Status, SnapshotID: r.SnapshotID, Engine: r.Engine, Files: r.Files, Bytes: r.Bytes,
		StoredBytes: r.StoredBytes, Warnings: r.Warnings, Checks: r.Checks, Params: r.Params, Error: r.Error, JobQueueID: r.JobQueueID,
		RequestedBy: r.RequestedBy, CreatedAt: r.CreatedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt}, r.JobName)
}

func engineStr(e agentv1.BackupEngine) string {
	switch e {
	case agentv1.BackupEngine_BACKUP_ENGINE_RESTIC:
		return backups.EngineRestic
	case agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN:
		return backups.EngineBuiltin
	}
	return ""
}

func snapshotToProto(s *agentv1.BackupSnapshot) *apiv1.BackupSnapshotInfo {
	return &apiv1.BackupSnapshotInfo{Id: s.GetId(), Time: s.GetTime(), Engine: engineStr(s.GetEngine()), Hostname: s.GetHostname(),
		SourceLabels: s.GetSourceLabels(), Files: s.GetFiles(), Bytes: s.GetBytes(), StoredBytes: s.GetStoredBytes()}
}

func veleroBackupToProto(b velero.Backup) *apiv1.VeleroBackup {
	return &apiv1.VeleroBackup{Name: b.Name, Phase: b.Phase, IncludedNamespaces: b.IncludedNamespaces, ExcludedNamespaces: b.ExcludedNamespaces,
		StorageLocation: b.StorageLocation, Ttl: b.TTL, ScheduleName: b.ScheduleName, Errors: b.Errors, Warnings: b.Warnings,
		CreatedAt: tsp(b.CreatedAt), StartedAt: tsp(b.StartedAt), CompletedAt: tsp(b.CompletedAt), ExpiresAt: tsp(b.ExpiresAt)}
}

func veleroScheduleToProto(s velero.Schedule) *apiv1.VeleroSchedule {
	return &apiv1.VeleroSchedule{Name: s.Name, Schedule: s.Schedule, Paused: s.Paused, Phase: s.Phase,
		IncludedNamespaces: s.IncludedNamespaces, Ttl: s.TTL, LastBackupAt: tsp(s.LastBackupAt)}
}
