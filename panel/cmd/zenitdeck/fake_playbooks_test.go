package main

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

const (
	playbookID      = "0190c0de-0000-7000-8000-000000000051"
	playbookWipeID  = "0190c0de-0000-7000-8000-000000000052"
	planID          = "0190c0de-0000-7000-8000-000000000061"
	planWipeID      = "0190c0de-0000-7000-8000-000000000062"
	planAdminID     = "0190c0de-0000-7000-8000-000000000063"
	planFailID      = "0190c0de-0000-7000-8000-000000000064"
	planRolloutID   = "0190c0de-0000-7000-8000-000000000071"
	clusterIDValid  = "0190c0de-0000-7000-8000-000000000081"
	hardenDefJSON   = `{"name":"harden","title":"Server härten","parameters":[{"name":"ntp_server","type":"string"},{"name":"max_sessions","type":"int"},{"name":"strict","type":"bool"},{"name":"allowed","type":"list"},{"name":"level","type":"enum"}],"steps":[]}`
	wipeDefJSON     = `{"name":"wipe-users","title":"Remove users","destructive":true,"parameters":[],"steps":[]}`
	freshMFAMessage = "steps of kind [user] require a fresh second factor: verify your TOTP code again"
)

// fakePlaybooks serves two playbooks and four stored plans. GetRun reports
// planned until RunPlaybook was called; afterwards the first poll is running
// and later polls are final (planFailID fails).
type fakePlaybooks struct {
	rec *recorder
	apiv1connect.UnimplementedPlaybookServiceHandler
}

func (f *fakePlaybooks) ListPlaybooks(_ context.Context, r *connect.Request[apiv1.ListPlaybooksRequest]) (*connect.Response[apiv1.ListPlaybooksResponse], error) {
	f.rec.add("ListPlaybooks", r.Msg)
	return connect.NewResponse(&apiv1.ListPlaybooksResponse{SchemaJson: `{"$schema":"large"}`, Playbooks: []*apiv1.Playbook{
		{Id: playbookID, Name: "harden", Title: "Server härten", Builtin: true, StepCount: 4, ActionKinds: []string{"packages", "sysctl"}, DefinitionJson: hardenDefJSON},
		{Id: playbookWipeID, Name: "wipe-users", Title: "Remove users", Destructive: true, StepCount: 1, ActionKinds: []string{"user"}, DefinitionJson: wipeDefJSON},
	}}), nil
}

func fakePlan(id string) *apiv1.PlaybookPlan {
	p := &apiv1.PlaybookPlan{Id: id, PlaybookId: playbookID, PlaybookName: "harden", ParamsJson: `{"ntp_server":"ntp.example.org"}`,
		ExpiresAt: timestamppb.New(t0.Add(time.Hour)), Warnings: []string{"web2 is offline"},
		Servers: []*apiv1.PlannedServer{
			{ServerId: serverID, ServerName: "web1", OsFamily: "debian", Steps: []*apiv1.PlannedStep{
				{StepId: "chrony", Name: "Install chrony", Kind: "packages", Summary: "install chrony"},
				{StepId: "rhel", Name: "SELinux", Kind: "sysctl", Skipped: true, SkipReason: "os_family is not rhel"},
			}},
			{ServerName: "web2", Skipped: true, SkipReason: "offline"},
		}}
	if id == planWipeID {
		p.PlaybookId, p.PlaybookName, p.Destructive = playbookWipeID, "wipe-users", true
	}
	return p
}

func (f *fakePlaybooks) PlanPlaybook(_ context.Context, r *connect.Request[apiv1.PlanPlaybookRequest]) (*connect.Response[apiv1.PlanPlaybookResponse], error) {
	f.rec.add("PlanPlaybook", r.Msg)
	id := planID
	if r.Msg.PlaybookId == playbookWipeID {
		id = planWipeID
	}
	return connect.NewResponse(&apiv1.PlanPlaybookResponse{Plan: fakePlan(id)}), nil
}

func (f *fakePlaybooks) RunPlaybook(_ context.Context, r *connect.Request[apiv1.RunPlaybookRequest]) (*connect.Response[apiv1.RunPlaybookResponse], error) {
	f.rec.add("RunPlaybook", r.Msg)
	switch {
	case r.Msg.PlanId == planAdminID:
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(freshMFAMessage))
	case r.Msg.PlanId == planWipeID && r.Msg.ConfirmName != "wipe-users":
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(`destructive playbook: confirm_name must be "wipe-users"`))
	}
	return connect.NewResponse(&apiv1.RunPlaybookResponse{RunId: r.Msg.PlanId, RolloutId: planRolloutID}), nil
}

func (f *fakePlaybooks) GetRun(_ context.Context, r *connect.Request[apiv1.GetPlaybookRunRequest]) (*connect.Response[apiv1.GetPlaybookRunResponse], error) {
	f.rec.add("GetRun", r.Msg)
	switch r.Msg.Id {
	case planID, planWipeID, planAdminID, planFailID:
	default:
		return nil, connect.NewError(connect.CodeNotFound, errors.New("playbook run not found"))
	}
	plan := fakePlan(r.Msg.Id)
	run := &apiv1.PlaybookRun{Id: r.Msg.Id, PlaybookId: plan.PlaybookId, PlaybookName: plan.PlaybookName, ParamsJson: plan.ParamsJson,
		ServerCount: 1, CreatedBy: "alice", CreatedAt: timestamppb.New(t0), Plan: plan,
		Status: apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_PLANNED}
	if f.rec.count("RunPlaybook") > 0 {
		run.RolloutId, run.StartedAt = planRolloutID, timestamppb.New(t0)
		run.Status = apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_RUNNING
		// The first GetRun is the confirmation check before RunPlaybook.
		if f.rec.count("GetRun") > 2 {
			run.Status, run.FinishedAt = apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_SUCCEEDED, timestamppb.New(t0.Add(time.Minute))
			run.Steps = []*apiv1.PlaybookRunStep{{ServerId: serverID, ServerName: "web1", StepId: "chrony", Name: "Install chrony", Kind: "packages",
				Status: apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_SUCCEEDED}}
			if r.Msg.Id == planFailID {
				run.Status = apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_FAILED
				run.Steps[0].Status, run.Steps[0].Error = apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED, "dpkg lock held"
			}
		}
	}
	return connect.NewResponse(&apiv1.GetPlaybookRunResponse{Run: run}), nil
}
