package backupsapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/velero"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// The alerts source implements the backups publisher.
var _ backups.Publisher = (*alerts.BackupEventSource)(nil)

const (
	secretKey  = "SECRET-ACCESS-KEY-XYZ"
	accessKey  = "AKIAACCESSKEYID99"
	dbPassword = "db-password-777"
)

type fakeAudit struct {
	entries   []audit.Entry
	failWrite error
}

func (f *fakeAudit) Write(_ context.Context, e audit.Entry) error {
	if f.failWrite != nil {
		return f.failWrite
	}
	f.entries = append(f.entries, e)
	return nil
}

func (f *fakeAudit) last() audit.Entry { return f.entries[len(f.entries)-1] }

type fakeBackups struct {
	job      backups.Job
	target   backups.Target
	err      error
	restored *backups.RestoreInput
	jobIn    *backups.JobInput
}

func (f *fakeBackups) ListTargets(context.Context) ([]backups.Target, error) {
	return []backups.Target{f.target}, f.err
}
func (f *fakeBackups) GetTarget(context.Context, uuid.UUID) (backups.Target, error) {
	return f.target, f.err
}
func (f *fakeBackups) CreateTarget(_ context.Context, in backups.TargetInput, _ backups.Actor) (backups.Target, error) {
	t := f.target
	t.AccessKeyHint = backups.AccessKeyHint(in.AccessKeyID)
	return t, f.err
}
func (f *fakeBackups) UpdateTarget(context.Context, uuid.UUID, int32, backups.TargetInput, backups.Actor) (backups.Target, error) {
	return f.target, f.err
}
func (f *fakeBackups) DeleteTarget(context.Context, uuid.UUID) error { return f.err }
func (f *fakeBackups) ListJobs(context.Context, uuid.UUID, uuid.UUID) ([]backups.Job, error) {
	return []backups.Job{f.job}, f.err
}
func (f *fakeBackups) GetJob(context.Context, uuid.UUID) (backups.Job, error) { return f.job, nil }
func (f *fakeBackups) CreateJob(_ context.Context, in backups.JobInput, _ backups.Actor) (backups.Job, error) {
	f.jobIn = &in
	return f.job, f.err
}
func (f *fakeBackups) UpdateJob(_ context.Context, _ uuid.UUID, _ int32, in backups.JobInput, _ backups.Actor) (backups.Job, error) {
	f.jobIn = &in
	return f.job, f.err
}
func (f *fakeBackups) DeleteJob(context.Context, uuid.UUID) error { return f.err }
func (f *fakeBackups) RunJob(context.Context, uuid.UUID, backups.Actor) ([]sqlc.BackupRun, error) {
	return []sqlc.BackupRun{{ID: uuid.New(), Kind: backups.RunBackup, Status: backups.StatusQueued}}, f.err
}
func (f *fakeBackups) ListRuns(context.Context, backups.RunFilter) ([]sqlc.ListBackupRunsRow, error) {
	return nil, f.err
}
func (f *fakeBackups) ListSnapshots(context.Context, uuid.UUID, uuid.UUID, int, backups.Actor) (backups.Snapshots, error) {
	return backups.Snapshots{}, f.err
}
func (f *fakeBackups) Restore(_ context.Context, in backups.RestoreInput, _ backups.Actor) (sqlc.BackupRun, error) {
	f.restored = &in
	return sqlc.BackupRun{ID: uuid.New(), Kind: backups.RunRestore, Params: []byte(`{"target_path":"/var/restore/x"}`)}, f.err
}
func (f *fakeBackups) RunRestoreTest(context.Context, uuid.UUID, uuid.UUID, string, backups.Actor) ([]sqlc.BackupRun, error) {
	return nil, f.err
}

type fakeVelero struct{ restored *velero.RestoreInput }

func (f *fakeVelero) Namespace() string { return "velero" }
func (f *fakeVelero) ListBackups(context.Context, uuid.UUID, velero.Actor) ([]velero.Backup, bool, error) {
	return []velero.Backup{{Name: "nightly"}}, true, nil
}
func (f *fakeVelero) ListSchedules(context.Context, uuid.UUID, velero.Actor) ([]velero.Schedule, bool, error) {
	return nil, false, nil
}
func (f *fakeVelero) CreateBackup(_ context.Context, _ uuid.UUID, _ velero.Actor, in velero.BackupInput) (velero.Backup, error) {
	return velero.Backup{Name: in.Name}, nil
}
func (f *fakeVelero) Restore(_ context.Context, _ uuid.UUID, _ velero.Actor, in velero.RestoreInput) (velero.Restore, error) {
	f.restored = &in
	return velero.Restore{Name: "r", BackupName: in.BackupName}, nil
}

func newTest(t *testing.T) (*Service, *fakeBackups, *fakeVelero, *fakeAudit) {
	t.Helper()
	fb := &fakeBackups{
		target: backups.Target{BackupTarget: sqlc.BackupTarget{ID: uuid.New(), Name: "s3", Version: 1}},
		job: backups.Job{BackupJob: sqlc.BackupJob{ID: uuid.New(), Name: "web-files", TargetID: uuid.New()},
			SourceList:  []backups.Source{{Label: "pg", Database: &backups.DatabaseSource{Kind: backups.DBPostgres, Name: "app"}}},
			PasswordSet: map[string]bool{"pg": true}},
	}
	fv := &fakeVelero{}
	fa := &fakeAudit{}
	s, err := New(Options{Backups: fb, Velero: fv, Audit: fa, FreshMFAWindow: 5 * time.Minute, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) }
	return s, fb, fv, fa
}

func ctxWith(role auth.Role, mfaAgo time.Duration) context.Context {
	p := auth.Principal{UserID: uuid.New(), Username: "alice", Role: role}
	if mfaAgo >= 0 {
		p.MFA, p.MFAAt = true, time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC).Add(-mfaAgo)
	}
	return auth.WithPrincipal(context.Background(), p)
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return 0
}

func noSecrets(t *testing.T, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	for _, s := range []string{secretKey, accessKey, dbPassword} {
		if strings.Contains(string(b), s) {
			t.Fatalf("secret %q leaked: %s", s, b)
		}
	}
}

func TestPolicyCoversAllProcedures(t *testing.T) {
	p := Policy()
	want := map[string]auth.Role{
		apiv1connect.BackupServiceRestoreProcedure:      auth.RoleAdmin,
		apiv1connect.BackupServiceDeleteJobProcedure:    auth.RoleAdmin,
		apiv1connect.BackupServiceCreateTargetProcedure: auth.RoleAdmin,
		apiv1connect.BackupServiceDeleteTargetProcedure: auth.RoleAdmin,
		apiv1connect.BackupServiceCreateJobProcedure:    auth.RoleOperator,
		apiv1connect.BackupServiceRunJobProcedure:       auth.RoleOperator,
		apiv1connect.BackupServiceListRunsProcedure:     auth.RoleReadonly,
		apiv1connect.VeleroServiceRestoreProcedure:      auth.RoleAdmin,
		apiv1connect.VeleroServiceCreateBackupProcedure: auth.RoleOperator,
		apiv1connect.VeleroServiceListBackupsProcedure:  auth.RoleReadonly,
	}
	for proc, role := range want {
		if p[proc].MinRole != role {
			t.Errorf("%s: %v, want %v", proc, p[proc].MinRole, role)
		}
	}
	if len(p) != 17 {
		t.Fatalf("policy has %d procedures, want 17", len(p))
	}
}

func TestTargetAuditWithoutSecrets(t *testing.T) {
	s, _, _, fa := newTest(t)
	ctx := ctxWith(auth.RoleAdmin, -1)
	res, err := s.CreateTarget(ctx, connect.NewRequest(&apiv1.CreateBackupTargetRequest{Name: "s3", Endpoint: "https://s3.example.com",
		Bucket: "bucket", AccessKeyId: accessKey, SecretAccessKey: secretKey}))
	if err != nil {
		t.Fatal(err)
	}
	noSecrets(t, res.Msg)
	noSecrets(t, fa.entries)
	if e := fa.last(); e.Action != "backup.target.create" || e.Result != audit.ResultOK || e.Details["credentials_changed"] != true {
		t.Fatalf("audit = %+v", e)
	}
	// Failures are audited as well.
	s.o.Backups.(*fakeBackups).err = fmt.Errorf("%w: bad bucket", backups.ErrInvalid)
	_, err = s.UpdateTarget(ctx, connect.NewRequest(&apiv1.UpdateBackupTargetRequest{Id: uuid.NewString(), SecretAccessKey: secretKey, AccessKeyId: accessKey}))
	if code(err) != connect.CodeInvalidArgument || fa.last().Result != audit.ResultError {
		t.Fatalf("err = %v, audit = %+v", err, fa.last())
	}
	noSecrets(t, fa.entries)
}

func TestJobPasswordsNeverReturnedOrAudited(t *testing.T) {
	s, fb, _, fa := newTest(t)
	ctx := ctxWith(auth.RoleOperator, -1)
	spec := &apiv1.BackupJobSpec{Name: "web-files", TargetId: uuid.NewString(), ServerId: uuid.NewString(), Sources: []*apiv1.BackupSourceSpec{
		{Label: "pg", Source: &apiv1.BackupSourceSpec_Database{Database: &apiv1.BackupDatabaseSpec{Type: apiv1.BackupDatabaseType_BACKUP_DATABASE_TYPE_POSTGRES,
			Name: "app", Password: dbPassword}}},
	}}
	res, err := s.CreateJob(ctx, connect.NewRequest(&apiv1.CreateBackupJobRequest{Job: spec}))
	if err != nil {
		t.Fatal(err)
	}
	if fb.jobIn.Sources[0].Database.Password != dbPassword || fb.jobIn.Sources[0].Database.Kind != backups.DBPostgres {
		t.Fatalf("input = %+v", fb.jobIn.Sources[0].Database)
	}
	noSecrets(t, res.Msg)
	noSecrets(t, fa.entries)
	if !res.Msg.GetSources()[0].GetDatabase().GetHasPassword() {
		t.Fatal("has_password not set")
	}
	if pw := fa.last().Details["passwords_set"].([]string); len(pw) != 1 || pw[0] != "pg" {
		t.Fatalf("passwords_set = %v", pw)
	}
}

func TestRestoreGuards(t *testing.T) {
	tests := []struct {
		name     string
		role     auth.Role
		mfaAgo   time.Duration
		confirm  string
		wantCode connect.Code
		result   string
	}{
		{"ok", auth.RoleAdmin, time.Minute, "web-files", 0, audit.ResultOK},
		{"wrong confirmation", auth.RoleAdmin, time.Minute, "web", connect.CodeFailedPrecondition, audit.ResultError},
		{"stale mfa", auth.RoleAdmin, time.Hour, "web-files", connect.CodePermissionDenied, audit.ResultDenied},
		{"no mfa", auth.RoleAdmin, -1, "web-files", connect.CodePermissionDenied, audit.ResultDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, fb, _, fa := newTest(t)
			_, err := s.Restore(ctxWith(tt.role, tt.mfaAgo), connect.NewRequest(&apiv1.RestoreBackupRequest{JobId: fb.job.ID.String(),
				SnapshotId: "0193a5f0-7c1e-7000-8000-000000000001", TargetPath: "/var/restore/x", ConfirmName: tt.confirm,
				Databases: []*apiv1.BackupDatabaseRestoreSpec{{SourceLabel: "pg", TargetName: "app_copy", Create: true}}}))
			if code(err) != tt.wantCode {
				t.Fatalf("err = %v", err)
			}
			if (fb.restored != nil) != (tt.wantCode == 0) {
				t.Fatalf("restore called = %v", fb.restored != nil)
			}
			e := fa.last()
			if e.Action != "backup.restore" || e.Result != tt.result {
				t.Fatalf("audit = %+v", e)
			}
			if tt.wantCode == 0 && (fb.restored.Databases[0].TargetName != "app_copy" || fb.restored.JobID != fb.job.ID) {
				t.Fatalf("restore input = %+v", fb.restored)
			}
		})
	}
}

// TestDeleteJobGuards: deleting a job destroys its encryption key, so it is
// an admin action with typed name and a fresh second factor.
func TestDeleteJobGuards(t *testing.T) {
	tests := []struct {
		name     string
		ctx      context.Context
		confirm  string
		wantCode connect.Code
		result   string
	}{
		{"operator denied by policy", ctxWith(auth.RoleOperator, time.Minute), "web-files", connect.CodePermissionDenied, ""},
		{"admin stale mfa", ctxWith(auth.RoleAdmin, time.Hour), "web-files", connect.CodePermissionDenied, audit.ResultDenied},
		{"admin plain api token", auth.WithAPIToken(auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "ci", Role: auth.RoleAdmin, MFA: true}),
			auth.APITokenInfo{ID: uuid.New()}), "web-files", connect.CodePermissionDenied, audit.ResultDenied},
		{"admin wrong name", ctxWith(auth.RoleAdmin, time.Minute), "nope", connect.CodeFailedPrecondition, audit.ResultError},
		{"admin fresh mfa", ctxWith(auth.RoleAdmin, time.Minute), "web-files", 0, audit.ResultOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, fb, _, fa := newTest(t)
			p, _ := auth.PrincipalFrom(tt.ctx)
			err := auth.Decide(Policy()[apiv1connect.BackupServiceDeleteJobProcedure], true, &p)
			if err == nil {
				_, err = s.DeleteJob(tt.ctx, connect.NewRequest(&apiv1.DeleteBackupJobRequest{Id: fb.job.ID.String(), ConfirmName: tt.confirm}))
			}
			if code(err) != tt.wantCode {
				t.Fatalf("err = %v", err)
			}
			if tt.result == "" {
				if len(fa.entries) != 0 {
					t.Fatalf("audit = %+v", fa.entries)
				}
				return
			}
			if e := fa.last(); e.Action != "backup.job.delete" || e.Result != tt.result {
				t.Fatalf("audit = %+v", e)
			}
		})
	}
}

func TestDeleteTargetNeedsConfirmation(t *testing.T) {
	s, fb, _, fa := newTest(t)
	if _, err := s.DeleteTarget(ctxWith(auth.RoleAdmin, -1), connect.NewRequest(&apiv1.DeleteBackupTargetRequest{Id: fb.target.ID.String(), ConfirmName: "s3"})); err != nil {
		t.Fatal(err)
	}
	if len(fa.entries) != 1 || fa.entries[0].Result != audit.ResultOK {
		t.Fatalf("audit = %+v", fa.entries)
	}
}

func TestErrorMapping(t *testing.T) {
	s, _, _, _ := newTest(t)
	for _, tt := range []struct {
		err  error
		want connect.Code
	}{
		{backups.ErrInvalid, connect.CodeInvalidArgument},
		{backups.ErrNotFound, connect.CodeNotFound},
		{backups.ErrConflict, connect.CodeAborted},
		{backups.ErrInUse, connect.CodeFailedPrecondition},
		{backups.ErrBusy, connect.CodeFailedPrecondition},
		{backups.ErrNotConnected, connect.CodeUnavailable},
		{backups.ErrRejected, connect.CodeFailedPrecondition},
		{backups.ErrForbidden, connect.CodePermissionDenied},
		{velero.ErrNotInstalled, connect.CodeFailedPrecondition},
		{velero.ErrForbidden, connect.CodePermissionDenied},
		{velero.ErrConflict, connect.CodeAlreadyExists},
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{errors.New("db down"), connect.CodeInternal},
	} {
		if got := code(s.toConnect(fmt.Errorf("x: %w", tt.err))); got != tt.want {
			t.Errorf("%v: %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestVeleroRestoreGuards(t *testing.T) {
	tests := []struct {
		name     string
		mfaAgo   time.Duration
		confirm  string
		wantCode connect.Code
	}{
		{"ok", time.Minute, "nightly", 0},
		{"wrong confirmation", time.Minute, "x", connect.CodeFailedPrecondition},
		{"no mfa", -1, "nightly", connect.CodePermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, fv, fa := newTest(t)
			_, err := s.Velero().Restore(ctxWith(auth.RoleAdmin, tt.mfaAgo), connect.NewRequest(&apiv1.VeleroRestoreRequest{
				ClusterId: uuid.NewString(), BackupName: "nightly", ConfirmName: tt.confirm, NamespaceMapping: map[string]string{"a": "b"}}))
			if code(err) != tt.wantCode || (fv.restored != nil) != (tt.wantCode == 0) {
				t.Fatalf("err = %v restored = %v", err, fv.restored)
			}
			if fa.last().Action != "velero.restore" {
				t.Fatalf("audit = %+v", fa.last())
			}
		})
	}
	s, _, _, _ := newTest(t)
	res, err := s.Velero().ListBackups(ctxWith(auth.RoleReadonly, -1), connect.NewRequest(&apiv1.ListVeleroBackupsRequest{ClusterId: uuid.NewString()}))
	if err != nil || !res.Msg.GetInstalled() || res.Msg.GetNamespace() != "velero" || len(res.Msg.GetBackups()) != 1 {
		t.Fatalf("ListBackups = %v %v", res, err)
	}
	s.o.Velero = nil
	if _, err := s.Velero().ListSchedules(ctxWith(auth.RoleReadonly, -1), connect.NewRequest(&apiv1.ListVeleroSchedulesRequest{ClusterId: uuid.NewString()})); code(err) != connect.CodeUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestRunToProto(t *testing.T) {
	r := sqlc.BackupRun{ID: uuid.New(), Kind: backups.RunRestore, Status: backups.StatusFailed, Warnings: []byte(`["w1"]`),
		Checks: []byte(`[{"label":"pg","ok":false,"message":"bad"}]`), Params: []byte(`{"target_path":"/x/y","databases":[{"source_label":"pg","target_name":"copy"}]}`)}
	p := runToProto(r, "job")
	if p.GetKind() != apiv1.BackupRunKind_BACKUP_RUN_KIND_RESTORE || p.GetStatus() != apiv1.BackupRunStatus_BACKUP_RUN_STATUS_FAILED ||
		p.GetTargetPath() != "/x/y" || p.GetDatabases()[0] != "copy" || p.GetWarnings()[0] != "w1" || p.GetChecks()[0].GetOk() {
		t.Fatalf("run = %v", p)
	}
}

func TestAuditFailClosedAndActor(t *testing.T) {
	auditErr := errors.New("audit down")
	ctx := ctxWith(auth.RoleAdmin, time.Minute)
	tests := []struct {
		name string
		call func(s *Service, fb *fakeBackups) error
	}{
		{"DeleteTarget", func(s *Service, fb *fakeBackups) error {
			_, err := s.DeleteTarget(ctx, connect.NewRequest(&apiv1.DeleteBackupTargetRequest{Id: fb.target.ID.String(), ConfirmName: "s3"}))
			return err
		}},
		{"DeleteJob", func(s *Service, fb *fakeBackups) error {
			_, err := s.DeleteJob(ctx, connect.NewRequest(&apiv1.DeleteBackupJobRequest{Id: fb.job.ID.String(), ConfirmName: "web-files"}))
			return err
		}},
		{"Restore", func(s *Service, fb *fakeBackups) error {
			_, err := s.Restore(ctx, connect.NewRequest(&apiv1.RestoreBackupRequest{JobId: fb.job.ID.String(),
				SnapshotId: "0193a5f0-7c1e-7000-8000-000000000001", TargetPath: "/var/restore/x", ConfirmName: "web-files"}))
			return err
		}},
		{"VeleroRestore", func(s *Service, _ *fakeBackups) error {
			_, err := s.Velero().Restore(ctx, connect.NewRequest(&apiv1.VeleroRestoreRequest{
				ClusterId: uuid.NewString(), BackupName: "nightly", ConfirmName: "nightly"}))
			return err
		}},
		{"UpdateJob", func(s *Service, fb *fakeBackups) error {
			_, err := s.UpdateJob(ctx, connect.NewRequest(&apiv1.UpdateBackupJobRequest{Id: fb.job.ID.String(), Version: 1,
				Job: &apiv1.BackupJobSpec{Name: "web-files", TargetId: fb.target.ID.String(), ServerId: uuid.NewString()}}))
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, fb, _, fa := newTest(t)
			fa.failWrite = auditErr
			if err := tc.call(s, fb); code(err) != connect.CodeInternal {
				t.Fatalf("code = %v (%v), want Internal", code(err), err)
			}
		})
	}

	s, _, _, _ := newTest(t)
	opCtx := auth.WithPrincipal(context.Background(), auth.Principal{
		UserID: uuid.New(), Username: "op\x00user", Role: auth.RoleOperator, MFA: true, MFAAt: s.now(),
	})
	a := s.actor(opCtx)
	if a.Name != "opuser" || a.IsAdmin || !a.FreshMFA {
		t.Fatalf("operator actor = %+v", a)
	}
	ad := s.actor(ctxWith(auth.RoleAdmin, time.Minute))
	if !ad.IsAdmin || !ad.FreshMFA {
		t.Fatalf("admin actor = %+v", ad)
	}
	stale := s.actor(ctxWith(auth.RoleAdmin, time.Hour))
	if !stale.IsAdmin || stale.FreshMFA {
		t.Fatalf("stale admin actor = %+v", stale)
	}
}
