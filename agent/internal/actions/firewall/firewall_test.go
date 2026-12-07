package firewall

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeService struct {
	calls     []string
	ctxGen    uint64
	ctxCancel bool
	err       error
}

func (f *fakeService) record(ctx context.Context, name string) {
	f.calls = append(f.calls, name)
	f.ctxGen, _ = conngen.FromContext(ctx)
	f.ctxCancel = ctx.Done() != nil
}

func (f *fakeService) Get(ctx context.Context) (*agentv1.FirewallState, error) {
	f.record(ctx, "get")
	return &agentv1.FirewallState{Backend: "nftables"}, f.err
}

func (f *fakeService) Plan(ctx context.Context, _ *agentv1.FirewallRuleset) (*agentv1.FirewallPlanResult, error) {
	f.record(ctx, "plan")
	return &agentv1.FirewallPlanResult{Rendered: "x"}, f.err
}

func (f *fakeService) Apply(ctx context.Context, req *agentv1.FirewallApply) (*agentv1.FirewallApplyResult, error) {
	f.record(ctx, "apply")
	return &agentv1.FirewallApplyResult{ApplyId: req.GetApplyId()}, f.err
}

func (f *fakeService) Confirm(ctx context.Context, id string) (*agentv1.FirewallState, error) {
	f.record(ctx, "confirm:"+id)
	return &agentv1.FirewallState{}, f.err
}

func (f *fakeService) Rollback(ctx context.Context, id string) (*agentv1.FirewallState, error) {
	f.record(ctx, "rollback:"+id)
	return &agentv1.FirewallState{}, f.err
}

func env(a *agentv1.FirewallAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Firewall{Firewall: a}}
}

func TestHandler(t *testing.T) {
	rs := &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{{
		Id: "ssh", Direction: agentv1.FirewallDirection_FIREWALL_DIRECTION_IN, Action: agentv1.FirewallVerdict_FIREWALL_VERDICT_ACCEPT,
		Protocol: agentv1.FirewallProtocol_FIREWALL_PROTOCOL_TCP, Ports: []*agentv1.FirewallPortRange{{From: 22}},
	}}}
	tests := []struct {
		name        string
		action      *agentv1.FirewallAction
		validateErr string
		wantCall    string
		check       func(t *testing.T, res *agentv1.ActionResult, f *fakeService)
	}{
		{name: "get", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Get{Get: &agentv1.FirewallGet{}}}, wantCall: "get",
			check: func(t *testing.T, res *agentv1.ActionResult, _ *fakeService) {
				if res.GetFirewallState().GetBackend() != "nftables" {
					t.Errorf("result = %v", res)
				}
			}},
		{name: "plan", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Plan{Plan: &agentv1.FirewallPlan{Ruleset: rs}}}, wantCall: "plan",
			check: func(t *testing.T, res *agentv1.ActionResult, _ *fakeService) {
				if res.GetFirewallPlan().GetRendered() != "x" {
					t.Errorf("result = %v", res)
				}
			}},
		{name: "plan invalid", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Plan{Plan: &agentv1.FirewallPlan{}}}, validateErr: "ruleset missing"},
		{name: "apply", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Apply{Apply: &agentv1.FirewallApply{Ruleset: rs, ApplyId: "apply-0001"}}}, wantCall: "apply",
			check: func(t *testing.T, res *agentv1.ActionResult, f *fakeService) {
				if res.GetFirewallApply().GetApplyId() != "apply-0001" {
					t.Errorf("result = %v", res)
				}
				if f.ctxCancel {
					t.Error("apply context can be canceled")
				}
				if f.ctxGen != 7 {
					t.Errorf("connection generation lost: %d", f.ctxGen)
				}
			}},
		{name: "apply bad rollback", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Apply{Apply: &agentv1.FirewallApply{Ruleset: rs, ApplyId: "apply-0001", RollbackAfterSeconds: 5}}}, validateErr: "rollback_after_seconds"},
		{name: "confirm", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Confirm{Confirm: &agentv1.FirewallConfirm{ApplyId: "apply-0001"}}}, wantCall: "confirm:apply-0001",
			check: func(t *testing.T, _ *agentv1.ActionResult, f *fakeService) {
				if f.ctxGen != 7 {
					t.Errorf("connection generation lost: %d", f.ctxGen)
				}
			}},
		{name: "confirm bad id", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Confirm{Confirm: &agentv1.FirewallConfirm{ApplyId: "../x"}}}, validateErr: "apply_id"},
		{name: "rollback", action: &agentv1.FirewallAction{Op: &agentv1.FirewallAction_Rollback{Rollback: &agentv1.FirewallRollback{ApplyId: "apply-0001"}}}, wantCall: "rollback:apply-0001"},
		{name: "no op", action: &agentv1.FirewallAction{}, validateErr: "without operation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeService{}
			h := Handler{FW: f}
			if h.Capability() != config.CapabilityFirewall {
				t.Fatalf("capability = %q", h.Capability())
			}
			e := env(tt.action)
			err := h.Validate(e)
			if tt.validateErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.validateErr) {
					t.Fatalf("Validate = %v, want %q", err, tt.validateErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate: %v", err)
			}
			ctx, cancel := context.WithCancel(conngen.WithGeneration(context.Background(), 7))
			defer cancel()
			res := actions.Execute(ctx, &actions.Accepted{Envelope: e, Handler: h, Kind: "firewall"}, nil)
			if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
				t.Fatalf("result = %v", res)
			}
			if len(f.calls) != 1 || f.calls[0] != tt.wantCall {
				t.Fatalf("calls = %v", f.calls)
			}
			if tt.check != nil {
				tt.check(t, res, f)
			}
		})
	}
}

func TestHandlerError(t *testing.T) {
	f := &fakeService{err: errors.New("confirmation must arrive over a connection established after the change")}
	e := env(&agentv1.FirewallAction{Op: &agentv1.FirewallAction_Confirm{Confirm: &agentv1.FirewallConfirm{ApplyId: "apply-0001"}}})
	res := actions.Execute(context.Background(), &actions.Accepted{Envelope: e, Handler: Handler{FW: f}, Kind: "firewall"}, nil)
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || res.GetResult() != nil || !strings.Contains(res.GetError(), "new") && !strings.Contains(res.GetError(), "after") {
		t.Fatalf("result = %v", res)
	}
}

func TestRegisterAndNeedsReconnect(t *testing.T) {
	d := actions.NewDispatcher()
	Register(d, &fakeService{})
	if _, ok := d.Lookup("firewall"); !ok {
		t.Fatal("firewall not registered")
	}
	tests := []struct {
		res  *agentv1.ActionResult
		want bool
	}{
		{&agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK, Result: &agentv1.ActionResult_FirewallApply{FirewallApply: &agentv1.FirewallApplyResult{}}}, true},
		{&agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR}, false},
		{&agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK, Result: &agentv1.ActionResult_FirewallState{FirewallState: &agentv1.FirewallState{}}}, false},
	}
	for i, tt := range tests {
		if got := NeedsReconnect(tt.res); got != tt.want {
			t.Errorf("%d: NeedsReconnect = %v", i, got)
		}
	}
}
