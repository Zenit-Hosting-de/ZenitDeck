package playbooks

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeExecStore struct{ steps []sqlc.PlaybookRunStep }

func (f *fakeExecStore) ListPlaybookRunServerSteps(context.Context, sqlc.ListPlaybookRunServerStepsParams) ([]sqlc.PlaybookRunStep, error) {
	return append([]sqlc.PlaybookRunStep(nil), f.steps...), nil
}

func (f *fakeExecStore) StartPlaybookRunStep(_ context.Context, a sqlc.StartPlaybookRunStepParams) (int64, error) {
	s := &f.steps[a.Idx]
	if s.Status != StepPending {
		return 0, nil
	}
	s.Status = StepRunning
	return 1, nil
}

func (f *fakeExecStore) FinishPlaybookRunStep(_ context.Context, a sqlc.FinishPlaybookRunStepParams) error {
	s := &f.steps[a.Idx]
	s.Status, s.Error, s.Result = a.Status, a.Error, a.Result
	return nil
}

func (f *fakeExecStore) ResetFailedPlaybookRunSteps(context.Context, sqlc.ResetFailedPlaybookRunStepsParams) (int64, error) {
	var n int64
	for i := range f.steps {
		if (f.steps[i].Status == StepFailed || f.steps[i].Status == StepSkipped) && f.steps[i].Error != "" {
			f.steps[i].Status, f.steps[i].Error = StepPending, ""
			n++
		}
	}
	return n, nil
}

type fakeAgent struct {
	connected bool
	fail      map[string]string // unit -> error
	calls     []string
}

func (f *fakeAgent) IsConnected(uuid.UUID) bool { return f.connected }

func (f *fakeAgent) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{}
	r.Set(env)
	key := "?"
	switch a := env.Action.(type) {
	case *agentv1.ActionEnvelope_Service:
		key = a.Service.GetControl().GetUnit()
	case *agentv1.ActionEnvelope_Sysctl:
		key = "sysctl"
	case *agentv1.ActionEnvelope_PackageState:
		key = "packages"
	}
	f.calls = append(f.calls, key)
	if msg, ok := f.fail[key]; ok {
		return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: msg}, nil
	}
	return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}, nil
}

type fakeFirewall struct{ err error }

func (f fakeFirewall) Apply(context.Context, uuid.UUID, firewall.Ruleset, time.Duration, string, string) (json.RawMessage, error) {
	return json.RawMessage(`{"state":"succeeded"}`), f.err
}

func step(idx int, kind ActionKind, action string, coe bool, status string) sqlc.PlaybookRunStep {
	return sqlc.PlaybookRunStep{Idx: int32(idx), StepID: "s" + string(rune('0'+idx)), Kind: string(kind), Action: []byte(action),
		ContinueOnError: coe, Status: status}
}

func TestExecutorRunServer(t *testing.T) {
	svc := func(unit string) string { return `{"unit":"` + unit + `","operation":"restart"}` }
	tests := []struct {
		name       string
		steps      []sqlc.PlaybookRunStep
		connected  bool
		fail       map[string]string
		fwErr      error
		wantErr    string
		wantStatus []string
		wantCalls  string
	}{
		{name: "all succeed", connected: true,
			steps:      []sqlc.PlaybookRunStep{step(0, KindService, svc("a.service"), false, StepPending), step(1, KindSysctl, `{"values":{"kernel.x":"1"}}`, false, StepPending)},
			wantStatus: []string{StepSucceeded, StepSucceeded}, wantCalls: "a.service,sysctl"},
		{name: "failure stops", connected: true, fail: map[string]string{"a.service": "unit not found"},
			steps:   []sqlc.PlaybookRunStep{step(0, KindService, svc("a.service"), false, StepPending), step(1, KindService, svc("b.service"), false, StepPending)},
			wantErr: "unit not found", wantStatus: []string{StepFailed, StepSkipped}, wantCalls: "a.service"},
		{name: "continue on error", connected: true, fail: map[string]string{"a.service": "boom"},
			steps:      []sqlc.PlaybookRunStep{step(0, KindService, svc("a.service"), true, StepPending), step(1, KindService, svc("b.service"), false, StepPending)},
			wantStatus: []string{StepFailedIgnored, StepSucceeded}, wantCalls: "a.service,b.service"},
		{name: "planned skips stay", connected: true,
			steps:      []sqlc.PlaybookRunStep{step(0, KindService, svc("a.service"), false, StepSkipped), step(1, KindService, svc("b.service"), false, StepPending)},
			wantStatus: []string{StepSkipped, StepSucceeded}, wantCalls: "b.service"},
		{name: "running after crash is outcome unknown", connected: true,
			steps:   []sqlc.PlaybookRunStep{step(0, KindService, svc("a.service"), false, StepRunning), step(1, KindService, svc("b.service"), false, StepPending)},
			wantErr: "outcome unknown", wantStatus: []string{StepFailed, StepSkipped}, wantCalls: ""},
		{name: "retry failed steps", connected: true,
			steps: []sqlc.PlaybookRunStep{step(0, KindService, svc("a.service"), false, StepSucceeded),
				func() sqlc.PlaybookRunStep {
					s := step(1, KindService, svc("b.service"), false, StepFailed)
					s.Error = "x"
					return s
				}()},
			wantStatus: []string{StepSucceeded, StepSucceeded}, wantCalls: "b.service"},
		{name: "not connected", connected: false,
			steps:   []sqlc.PlaybookRunStep{step(0, KindService, svc("a.service"), false, StepPending)},
			wantErr: "not connected", wantStatus: []string{StepFailed}},
		{name: "tampered stored action is rejected", connected: true,
			steps:   []sqlc.PlaybookRunStep{step(0, KindService, `{"unit":"a.service; reboot","operation":"start"}`, false, StepPending)},
			wantErr: "stored action is invalid", wantStatus: []string{StepFailed}},
		{name: "firewall via applier", connected: true,
			steps:      []sqlc.PlaybookRunStep{step(0, KindFirewall, `{"input_policy":"drop","rules":[{"action":"accept","protocol":"tcp","ports":[22]}]}`, false, StepPending)},
			wantStatus: []string{StepSucceeded}},
		{name: "firewall refused", connected: true, fwErr: errors.New("firewall lockout warning"),
			steps:   []sqlc.PlaybookRunStep{step(0, KindFirewall, `{"input_policy":"drop"}`, false, StepPending)},
			wantErr: "lockout", wantStatus: []string{StepFailed}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeExecStore{steps: tc.steps}
			ag := &fakeAgent{connected: tc.connected, fail: tc.fail}
			x := &Executor{Store: st, Agents: ag, Firewall: fakeFirewall{err: tc.fwErr}, Limits: lim(), ActionTimeout: time.Second}
			_, err := x.RunServer(context.Background(), ServerPayload{RunID: uuid.New(), ServerID: uuid.New(), RequestedBy: "alice"}, nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range st.steps {
				got = append(got, s.Status)
			}
			if strings.Join(got, ",") != strings.Join(tc.wantStatus, ",") {
				t.Fatalf("statuses = %v, want %v", got, tc.wantStatus)
			}
			if c := strings.Join(ag.calls, ","); c != tc.wantCalls {
				t.Fatalf("calls = %q, want %q", c, tc.wantCalls)
			}
		})
	}
}
