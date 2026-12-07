// Package backups implements the action handler for backups (Phase 3 step
// 3): the "backups" field of ActionEnvelope.action (BackupAction, results in
// ActionResult fields 100-105).
//
// All operations require the local policy capability "backups". The
// envelope carries secrets (S3 credentials, encryption key, database
// passwords): neither the handler nor the service logs them, and errors are
// redacted before they reach the result.
package backups

import (
	"context"
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kind is the ActionEnvelope "action" field handled here.
const Kind = "backups"

// CapabilityBackups is the policy capability of all backup actions
// (policy.backups). Until config.Policy.Allows knows it, the policy denies
// it (fail closed).
const CapabilityBackups = config.CapabilityBackups

// Service is implemented by *backups.Service.
type Service interface {
	ValidateAction(a *agentv1.BackupAction) error
	Detect(ctx context.Context) (*agentv1.BackupEngineInfo, error)
	Run(ctx context.Context, r *agentv1.RunBackup, progress backups.ProgressFunc) (*agentv1.BackupRunResult, error)
	List(ctx context.Context, r *agentv1.ListBackupSnapshots) (*agentv1.BackupSnapshotList, error)
	Restore(ctx context.Context, r *agentv1.RestoreBackup, progress backups.ProgressFunc) (*agentv1.BackupRestoreResult, error)
	RestoreTest(ctx context.Context, r *agentv1.BackupRestoreTest, progress backups.ProgressFunc) (*agentv1.BackupRestoreTestResult, error)
	Prune(ctx context.Context, r *agentv1.PruneBackups) (*agentv1.BackupPruneResult, error)
}

var _ Service = (*backups.Service)(nil)

// Register adds the "backups" handler to d.
func Register(d *actions.Dispatcher, svc Service) {
	d.Register(Kind, Handler{Svc: svc})
}

// Handler handles BackupAction.
type Handler struct {
	Svc Service
}

// Capability implements actions.Handler.
func (Handler) Capability() config.Capability { return CapabilityBackups }

// Validate implements actions.Handler.
func (h Handler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetBackups()
	if a == nil {
		return errors.New("missing backup action")
	}
	return h.Svc.ValidateAction(a)
}

// Execute implements actions.Handler.
func (h Handler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if progress == nil {
		progress = func(string, uint32) {}
	}
	p := backups.ProgressFunc(progress)
	s := h.Svc
	switch op := env.GetBackups().GetOp().(type) {
	case *agentv1.BackupAction_Detect:
		r, err := s.Detect(ctx)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_BackupInfo{BackupInfo: r}})
	case *agentv1.BackupAction_Run:
		r, err := s.Run(ctx, op.Run, p)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_BackupRun{BackupRun: r}})
	case *agentv1.BackupAction_ListSnapshots:
		r, err := s.List(ctx, op.ListSnapshots)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_BackupSnapshots{BackupSnapshots: r}})
	case *agentv1.BackupAction_Restore:
		r, err := s.Restore(ctx, op.Restore, p)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_BackupRestore{BackupRestore: r}})
	case *agentv1.BackupAction_RestoreTest:
		r, err := s.RestoreTest(ctx, op.RestoreTest, p)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_BackupRestoreTest{BackupRestoreTest: r}})
	case *agentv1.BackupAction_Prune:
		r, err := s.Prune(ctx, op.Prune)
		return wrap(err, &agentv1.ActionResult{Result: &agentv1.ActionResult_BackupPrune{BackupPrune: r}})
	}
	return nil, errors.New("unknown backup operation")
}

func wrap(err error, res *agentv1.ActionResult) (*agentv1.ActionResult, error) {
	if err != nil {
		return nil, err
	}
	return res, nil
}
