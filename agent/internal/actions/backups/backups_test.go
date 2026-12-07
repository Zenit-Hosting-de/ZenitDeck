package backups

import (
	"context"
	"errors"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeSvc struct {
	validateErr error
	runErr      error
	called      string
}

func (f *fakeSvc) ValidateAction(*agentv1.BackupAction) error { return f.validateErr }
func (f *fakeSvc) Detect(context.Context) (*agentv1.BackupEngineInfo, error) {
	f.called = "detect"
	return &agentv1.BackupEngineInfo{ResticAvailable: true}, nil
}
func (f *fakeSvc) Run(_ context.Context, _ *agentv1.RunBackup, p backups.ProgressFunc) (*agentv1.BackupRunResult, error) {
	f.called = "run"
	p("x", 50)
	if f.runErr != nil {
		return nil, f.runErr
	}
	return &agentv1.BackupRunResult{SnapshotId: "s"}, nil
}
func (f *fakeSvc) List(context.Context, *agentv1.ListBackupSnapshots) (*agentv1.BackupSnapshotList, error) {
	f.called = "list"
	return &agentv1.BackupSnapshotList{}, nil
}
func (f *fakeSvc) Restore(context.Context, *agentv1.RestoreBackup, backups.ProgressFunc) (*agentv1.BackupRestoreResult, error) {
	f.called = "restore"
	return &agentv1.BackupRestoreResult{}, nil
}
func (f *fakeSvc) RestoreTest(context.Context, *agentv1.BackupRestoreTest, backups.ProgressFunc) (*agentv1.BackupRestoreTestResult, error) {
	f.called = "restore_test"
	return &agentv1.BackupRestoreTestResult{Ok: true}, nil
}
func (f *fakeSvc) Prune(context.Context, *agentv1.PruneBackups) (*agentv1.BackupPruneResult, error) {
	f.called = "prune"
	return &agentv1.BackupPruneResult{}, nil
}

func env(a *agentv1.BackupAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Backups{Backups: a}}
}

func TestHandlerDispatch(t *testing.T) {
	cases := []struct {
		name   string
		a      *agentv1.BackupAction
		called string
		check  func(*agentv1.ActionResult) bool
	}{
		{"detect", &agentv1.BackupAction{Op: &agentv1.BackupAction_Detect{Detect: &agentv1.BackupDetect{}}}, "detect", func(r *agentv1.ActionResult) bool { return r.GetBackupInfo().GetResticAvailable() }},
		{"run", &agentv1.BackupAction{Op: &agentv1.BackupAction_Run{Run: &agentv1.RunBackup{}}}, "run", func(r *agentv1.ActionResult) bool { return r.GetBackupRun().GetSnapshotId() == "s" }},
		{"list", &agentv1.BackupAction{Op: &agentv1.BackupAction_ListSnapshots{ListSnapshots: &agentv1.ListBackupSnapshots{}}}, "list", func(r *agentv1.ActionResult) bool { return r.GetBackupSnapshots() != nil }},
		{"restore", &agentv1.BackupAction{Op: &agentv1.BackupAction_Restore{Restore: &agentv1.RestoreBackup{}}}, "restore", func(r *agentv1.ActionResult) bool { return r.GetBackupRestore() != nil }},
		{"restore test", &agentv1.BackupAction{Op: &agentv1.BackupAction_RestoreTest{RestoreTest: &agentv1.BackupRestoreTest{}}}, "restore_test", func(r *agentv1.ActionResult) bool { return r.GetBackupRestoreTest().GetOk() }},
		{"prune", &agentv1.BackupAction{Op: &agentv1.BackupAction_Prune{Prune: &agentv1.PruneBackups{}}}, "prune", func(r *agentv1.ActionResult) bool { return r.GetBackupPrune() != nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeSvc{}
			h := Handler{Svc: svc}
			var progressed bool
			res := actions.Execute(context.Background(), &actions.Accepted{Envelope: env(tc.a), Handler: h}, func(string, uint32) { progressed = true })
			if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK || svc.called != tc.called || !tc.check(res) {
				t.Fatalf("result %v called %q", res, svc.called)
			}
			if tc.called == "run" && !progressed {
				t.Fatal("progress not forwarded")
			}
		})
	}
}

func TestHandlerErrorsAndPolicy(t *testing.T) {
	h := Handler{Svc: &fakeSvc{runErr: errors.New("boom")}}
	res := actions.Execute(context.Background(), &actions.Accepted{Envelope: env(&agentv1.BackupAction{Op: &agentv1.BackupAction_Run{Run: &agentv1.RunBackup{}}}), Handler: h}, nil)
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || res.GetError() != "boom" || res.GetResult() != nil {
		t.Fatalf("unexpected %v", res)
	}
	if err := h.Validate(&agentv1.ActionEnvelope{}); err == nil {
		t.Fatal("missing action accepted")
	}
	if err := (Handler{Svc: &fakeSvc{validateErr: errors.New("bad")}}).Validate(env(&agentv1.BackupAction{})); err == nil {
		t.Fatal("validation error ignored")
	}
	if h.Capability() != "backups" {
		t.Fatal("capability")
	}
	// Until config.Policy knows "backups", the policy denies it (fail closed).
	if config.Default().Policy.Allows(CapabilityBackups) {
		t.Log("policy already allows backups (wiring done)")
	}
	d := actions.NewDispatcher()
	Register(d, &fakeSvc{})
	if _, ok := d.Lookup(Kind); !ok {
		t.Fatal("not registered")
	}
}
