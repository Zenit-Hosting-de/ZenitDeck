// Package backupsapi implements the Connect handlers of BackupService and
// VeleroService (proto/zenitdeck/api/v1/backups.proto) on top of
// panel/internal/backups and panel/internal/k8s/velero.
//
// Access (Policy):
//   - BackupService: ListJobs, ListRuns readonly; ListTargets, ListSnapshots,
//     CreateJob, UpdateJob, DeleteJob, RunJob, RunRestoreTest operator;
//     CreateTarget, UpdateTarget, DeleteTarget, Restore admin.
//   - VeleroService: ListBackups, ListSchedules readonly; CreateBackup
//     operator; Restore admin.
//
// Restore (both services) is destructive: confirm_name must equal the job
// name (backup name for Velero) and the second factor must be fresh
// (auth.fresh_mfa_window). DeleteTarget and DeleteJob need confirm_name.
//
// Every state-changing call is audited with its result. Secrets (S3 access
// key id and secret, database passwords, the job encryption key) never
// appear in responses or audit details: targets are audited with the access
// key hint and a credentials_changed flag, jobs with source labels/paths and
// the labels that have a password.
package backupsapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/velero"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of BackupService and VeleroService
// (merge into api.Policy()).
func Policy() map[string]auth.Access {
	ro := auth.Access{MinRole: auth.RoleReadonly}
	op := auth.Access{MinRole: auth.RoleOperator}
	ad := auth.Access{MinRole: auth.RoleAdmin}
	return map[string]auth.Access{
		apiv1connect.BackupServiceListTargetsProcedure:    op,
		apiv1connect.BackupServiceCreateTargetProcedure:   ad,
		apiv1connect.BackupServiceUpdateTargetProcedure:   ad,
		apiv1connect.BackupServiceDeleteTargetProcedure:   ad,
		apiv1connect.BackupServiceListJobsProcedure:       ro,
		apiv1connect.BackupServiceCreateJobProcedure:      op,
		apiv1connect.BackupServiceUpdateJobProcedure:      op,
		apiv1connect.BackupServiceDeleteJobProcedure:      ad, // destroys the job key: snapshots become unreadable
		apiv1connect.BackupServiceRunJobProcedure:         op,
		apiv1connect.BackupServiceListRunsProcedure:       ro,
		apiv1connect.BackupServiceListSnapshotsProcedure:  op,
		apiv1connect.BackupServiceRestoreProcedure:        ad,
		apiv1connect.BackupServiceRunRestoreTestProcedure: op,

		apiv1connect.VeleroServiceListBackupsProcedure:   ro,
		apiv1connect.VeleroServiceListSchedulesProcedure: ro,
		apiv1connect.VeleroServiceCreateBackupProcedure:  op,
		apiv1connect.VeleroServiceRestoreProcedure:       ad,
	}
}

// Backups is the subset of *backups.Service used by the handlers.
type Backups interface {
	ListTargets(ctx context.Context) ([]backups.Target, error)
	GetTarget(ctx context.Context, id uuid.UUID) (backups.Target, error)
	CreateTarget(ctx context.Context, in backups.TargetInput, a backups.Actor) (backups.Target, error)
	UpdateTarget(ctx context.Context, id uuid.UUID, version int32, in backups.TargetInput, a backups.Actor) (backups.Target, error)
	DeleteTarget(ctx context.Context, id uuid.UUID) error
	ListJobs(ctx context.Context, serverID, clusterID uuid.UUID) ([]backups.Job, error)
	GetJob(ctx context.Context, id uuid.UUID) (backups.Job, error)
	CreateJob(ctx context.Context, in backups.JobInput, a backups.Actor) (backups.Job, error)
	UpdateJob(ctx context.Context, id uuid.UUID, version int32, in backups.JobInput, a backups.Actor) (backups.Job, error)
	DeleteJob(ctx context.Context, id uuid.UUID) error
	RunJob(ctx context.Context, id uuid.UUID, a backups.Actor) ([]sqlc.BackupRun, error)
	ListRuns(ctx context.Context, f backups.RunFilter) ([]sqlc.ListBackupRunsRow, error)
	ListSnapshots(ctx context.Context, jobID, serverID uuid.UUID, limit int, a backups.Actor) (backups.Snapshots, error)
	Restore(ctx context.Context, in backups.RestoreInput, a backups.Actor) (sqlc.BackupRun, error)
	RunRestoreTest(ctx context.Context, jobID, serverID uuid.UUID, snapshot string, a backups.Actor) ([]sqlc.BackupRun, error)
}

var _ Backups = (*backups.Service)(nil)

// Velero is the subset of *velero.Service used by the handlers.
type Velero interface {
	Namespace() string
	ListBackups(ctx context.Context, clusterID uuid.UUID, a velero.Actor) ([]velero.Backup, bool, error)
	ListSchedules(ctx context.Context, clusterID uuid.UUID, a velero.Actor) ([]velero.Schedule, bool, error)
	CreateBackup(ctx context.Context, clusterID uuid.UUID, a velero.Actor, in velero.BackupInput) (velero.Backup, error)
	Restore(ctx context.Context, clusterID uuid.UUID, a velero.Actor, in velero.RestoreInput) (velero.Restore, error)
}

var _ Velero = (*velero.Service)(nil)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Options configures the handlers.
type Options struct {
	Backups Backups
	// Velero is optional (nil: VeleroService calls return Unavailable).
	Velero Velero
	Audit  Auditor
	// FreshMFAWindow is auth.fresh_mfa_window.
	FreshMFAWindow time.Duration
	Log            *slog.Logger
}

// Service implements BackupServiceHandler; Velero() returns the
// VeleroServiceHandler.
type Service struct {
	o   Options
	now func() time.Time
}

var _ apiv1connect.BackupServiceHandler = (*Service)(nil)

// New returns the handlers.
func New(o Options) (*Service, error) {
	if o.Backups == nil || o.Audit == nil {
		return nil, errors.New("backupsapi: backups service and auditor are required")
	}
	if o.FreshMFAWindow <= 0 {
		return nil, errors.New("backupsapi: FreshMFAWindow must be positive")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Service{o: o, now: time.Now}, nil
}

// toConnect maps package errors to Connect errors.
func (s *Service) toConnect(err error) error {
	var cerr *connect.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cerr):
		return err
	case errors.Is(err, backups.ErrInvalid), errors.Is(err, velero.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, backups.ErrNotFound), errors.Is(err, velero.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, backups.ErrConflict):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, velero.ErrConflict):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, backups.ErrInUse), errors.Is(err, backups.ErrBusy), errors.Is(err, velero.ErrNotInstalled):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, backups.ErrForbidden), errors.Is(err, velero.ErrForbidden):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, backups.ErrNotConnected):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, backups.ErrRejected):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the request timed out"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return s.internal("backups", err)
}

// fail audits a failed request and returns the Connect error.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	cerr := s.toConnect(err)
	msg := "internal error"
	var ce *connect.Error
	if errors.As(cerr, &ce) {
		msg = ce.Message()
	}
	e.Result, e.Error = audit.ResultError, msg
	if ce != nil && ce.Code() == connect.CodePermissionDenied {
		e.Result = audit.ResultDenied
	}
	_ = s.write(ctx, e)
	return cerr
}

// ok audits a successful request and fails closed if the audit write fails.
func (s *Service) ok(ctx context.Context, e audit.Entry) error {
	e.Result = audit.ResultOK
	if err := s.write(ctx, e); err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return nil
}

func (s *Service) write(ctx context.Context, e audit.Entry) error {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.o.Audit.Write(actx, e); err != nil {
		s.o.Log.Error("audit failed", "action", e.Action, "err", err)
		return err
	}
	return nil
}

func (s *Service) internal(what string, err error) error {
	s.o.Log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// requireFreshMFA enforces a recent second factor for destructive actions.
func (s *Service) requireFreshMFA(ctx context.Context) error {
	if !principal(ctx).FreshMFA(s.now(), s.o.FreshMFAWindow) {
		return auth.FreshMFAError()
	}
	return nil
}

func confirm(given, want string) error {
	if given != want {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("confirmation does not match: type %q to confirm", want))
	}
	return nil
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalid(fmt.Errorf("invalid %s", what))
	}
	return id, nil
}

// parseOptionalID parses an optional id ("" = Nil).
func parseOptionalID(s, what string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, nil
	}
	return parseID(s, what)
}

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func (s *Service) actor(ctx context.Context) backups.Actor {
	p := principal(ctx)
	return backups.Actor{
		Name:     textutil.Clean(p.Username, 256),
		ID:       p.UserID,
		IsAdmin:  p.Role >= auth.RoleAdmin,
		FreshMFA: p.FreshMFA(s.now(), s.o.FreshMFAWindow),
	}
}

func veleroActor(ctx context.Context) velero.Actor {
	p := principal(ctx)
	return velero.Actor{Username: p.Username, Role: p.Role.String()}
}

func actorEntry(ctx context.Context, action, kind, id string) audit.Entry {
	p := principal(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}
