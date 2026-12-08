package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

const (
	playbookID     = "0190c0de-0000-7000-8000-000000000051"
	playbookWipeID = "0190c0de-0000-7000-8000-000000000052"
	planID         = "0190c0de-0000-7000-8000-000000000061"
	planWipeID     = "0190c0de-0000-7000-8000-000000000062"
	planAdminID    = "0190c0de-0000-7000-8000-000000000063"
	planFailID     = "0190c0de-0000-7000-8000-000000000064"
	planExpiredID  = "0190c0de-0000-7000-8000-000000000065"
	runProgressID  = "0190c0de-0000-7000-8000-000000000066"
	planStaleID    = "0190c0de-0000-7000-8000-000000000067"
	serverID2      = "0190c0de-0000-7000-8000-000000000002"
	planRolloutID  = "0190c0de-0000-7000-8000-000000000071"
	clusterIDValid = "0190c0de-0000-7000-8000-000000000081"
	playbookOwnID  = "0190c0de-0000-7000-8000-000000000053"
	hardenDefJSON  = `{"name":"harden","title":"Server härten","parameters":[{"name":"ntp_server","type":"string","required":true,"description":"NTP\nserver"},{"name":"max_sessions","type":"int","default":4},{"name":"strict","type":"bool"},{"name":"allowed","type":"list"},{"name":"level","type":"enum","options":["low","high"]}],` +
		`"steps":[{"id":"chrony","name":"Install chrony","kind":"packages","action":{}},{"id":"rhel","name":"SELinux","kind":"sysctl","action":{},"when":{"facts":{"os_family":["rhel","fedora"]},"param":"strict"},"continue_on_error":true}]}`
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
		{Id: playbookOwnID, Name: "ntp-setup", Title: "NTP", StepCount: 1, ActionKinds: []string{"timesync"}, DefinitionJson: `{"name":"ntp-setup","steps":[]}`},
	}}), nil
}

// fakeWritten is the playbook a create or update returns: the name comes
// from the definition, the rest is fixed.
func fakeWritten(id, defJSON string) (*apiv1.Playbook, error) {
	var d struct {
		Name        string            `json:"name"`
		Destructive bool              `json:"destructive"`
		Steps       []json.RawMessage `json:"steps"`
	}
	if err := json.Unmarshal([]byte(defJSON), &d); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid definition: %w", err))
	}
	return &apiv1.Playbook{Id: id, Name: d.Name, Destructive: d.Destructive, StepCount: uint32(len(d.Steps)), DefinitionJson: defJSON}, nil //nolint:gosec // test data
}

func (f *fakePlaybooks) CreatePlaybook(_ context.Context, r *connect.Request[apiv1.CreatePlaybookRequest]) (*connect.Response[apiv1.CreatePlaybookResponse], error) {
	f.rec.add("CreatePlaybook", r.Msg)
	p, err := fakeWritten(playbookOwnID, r.Msg.DefinitionJson)
	if err != nil {
		return nil, err
	}
	if p.Name == "harden" || p.Name == "ntp-setup" {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("a playbook named %q exists", p.Name))
	}
	return connect.NewResponse(&apiv1.CreatePlaybookResponse{Playbook: p}), nil
}

func (f *fakePlaybooks) UpdatePlaybook(_ context.Context, r *connect.Request[apiv1.UpdatePlaybookRequest]) (*connect.Response[apiv1.UpdatePlaybookResponse], error) {
	f.rec.add("UpdatePlaybook", r.Msg)
	if r.Msg.Id != playbookOwnID {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("built-in playbooks cannot be changed"))
	}
	p, err := fakeWritten(r.Msg.Id, r.Msg.DefinitionJson)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.UpdatePlaybookResponse{Playbook: p}), nil
}

func (f *fakePlaybooks) DeletePlaybook(_ context.Context, r *connect.Request[apiv1.DeletePlaybookRequest]) (*connect.Response[apiv1.DeletePlaybookResponse], error) {
	f.rec.add("DeletePlaybook", r.Msg)
	if r.Msg.Id != playbookOwnID {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("built-in playbooks cannot be deleted"))
	}
	return connect.NewResponse(&apiv1.DeletePlaybookResponse{}), nil
}

func (f *fakePlaybooks) GetPlaybook(_ context.Context, r *connect.Request[apiv1.GetPlaybookRequest]) (*connect.Response[apiv1.GetPlaybookResponse], error) {
	f.rec.add("GetPlaybook", r.Msg)
	if r.Msg.Id != playbookID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("playbook not found"))
	}
	return connect.NewResponse(&apiv1.GetPlaybookResponse{Playbook: &apiv1.Playbook{Id: playbookID, Name: "harden", Title: "Server härten",
		Description: "Hardens\na server", Builtin: true, StepCount: 2, ActionKinds: []string{"packages", "sysctl"}, DefinitionJson: hardenDefJSON,
		UpdatedBy: "system", UpdatedAt: timestamppb.New(t0)}}), nil
}

func (f *fakePlaybooks) ListRuns(_ context.Context, r *connect.Request[apiv1.ListPlaybookRunsRequest]) (*connect.Response[apiv1.ListPlaybookRunsResponse], error) {
	f.rec.add("ListRuns", r.Msg)
	return connect.NewResponse(&apiv1.ListPlaybookRunsResponse{Runs: []*apiv1.PlaybookRun{
		{Id: runProgressID, PlaybookId: playbookID, PlaybookName: "harden", Status: apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_RUNNING,
			ServerCount: 2, CreatedBy: "alice", CreatedAt: timestamppb.New(t0)},
		{Id: planID, PlaybookId: playbookID, PlaybookName: "harden", Status: apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_PLANNED,
			ServerCount: 1, CreatedBy: "bob", CreatedAt: timestamppb.New(t0)},
	}}), nil
}

// progressRun is runProgressID after n GetRun calls: web1 runs its two steps
// (the second fails with continue_on_error), web2 fails its first step; the
// third and later calls report the run failed.
func progressRun(n int) *apiv1.PlaybookRun {
	ts := func(m int) *timestamppb.Timestamp { return timestamppb.New(t0.Add(time.Duration(m) * time.Minute)) }
	step := func(srv string, idx uint32, name string, st apiv1.PlaybookStepStatus, started, finished int, errMsg string) *apiv1.PlaybookRunStep {
		s := &apiv1.PlaybookRunStep{ServerId: srv, ServerName: map[string]string{serverID: "web1", serverID2: "web2"}[srv], Index: idx,
			StepId: name, Name: name, Kind: "packages", Status: st, Error: errMsg}
		if started > 0 {
			s.StartedAt = ts(started)
		}
		if finished > 0 {
			s.FinishedAt = ts(finished)
		}
		return s
	}
	const (
		pending   = apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_PENDING
		running   = apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_RUNNING
		succeeded = apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_SUCCEEDED
		failed    = apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED
		ignored   = apiv1.PlaybookStepStatus_PLAYBOOK_STEP_STATUS_FAILED_IGNORED
	)
	r := &apiv1.PlaybookRun{Id: runProgressID, PlaybookId: playbookID, PlaybookName: "harden", RolloutId: planRolloutID, ServerCount: 2,
		CreatedBy: "alice", CreatedAt: ts(0), StartedAt: ts(1), Status: apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_RUNNING}
	switch {
	case n <= 1:
		r.Steps = []*apiv1.PlaybookRunStep{step(serverID, 0, "chrony", running, 1, 0, ""), step(serverID, 1, "sysctl", pending, 0, 0, ""),
			step(serverID2, 0, "chrony", pending, 0, 0, ""), step(serverID2, 1, "sysctl", pending, 0, 0, "")}
	case n == 2:
		r.Steps = []*apiv1.PlaybookRunStep{step(serverID, 0, "chrony", succeeded, 1, 2, ""), step(serverID, 1, "sysctl", ignored, 2, 3, "read-only\nfs"),
			step(serverID2, 0, "chrony", running, 3, 0, ""), step(serverID2, 1, "sysctl", pending, 0, 0, "")}
	default:
		r.Steps = []*apiv1.PlaybookRunStep{step(serverID, 0, "chrony", succeeded, 1, 2, ""), step(serverID, 1, "sysctl", ignored, 2, 3, "read-only\nfs"),
			step(serverID2, 0, "chrony", failed, 3, 4, "dpkg lock held"), step(serverID2, 1, "sysctl", pending, 0, 0, "")}
		r.Status, r.FinishedAt = apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_FAILED, ts(4)
	}
	return r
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
	case runProgressID:
		return connect.NewResponse(&apiv1.GetPlaybookRunResponse{Run: progressRun(f.rec.count("GetRun"))}), nil
	case planID, planWipeID, planAdminID, planFailID, planExpiredID, planStaleID:
	default:
		return nil, connect.NewError(connect.CodeNotFound, errors.New("playbook run not found"))
	}
	plan := fakePlan(r.Msg.Id)
	run := &apiv1.PlaybookRun{Id: r.Msg.Id, PlaybookId: plan.PlaybookId, PlaybookName: plan.PlaybookName, ParamsJson: plan.ParamsJson,
		ServerCount: 1, CreatedBy: "alice", CreatedAt: timestamppb.New(t0), Plan: plan,
		Status: apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_PLANNED}
	if r.Msg.Id == planExpiredID {
		run.Status = apiv1.PlaybookRunStatus_PLAYBOOK_RUN_STATUS_EXPIRED
	}
	if r.Msg.Id == planStaleID {
		// Past expires_at, not yet marked expired by the panel's maintenance.
		plan.ExpiresAt = timestamppb.New(t0.Add(-time.Minute))
	}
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
