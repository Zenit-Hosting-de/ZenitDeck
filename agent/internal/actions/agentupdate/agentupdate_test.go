package agentupdate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/selfupdate"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeUpdater struct {
	got selfupdate.Request
	err error
}

func (f *fakeUpdater) Validate(r selfupdate.Request) error {
	if !selfupdate.ValidVersion(r.Version) {
		return errors.New("invalid version")
	}
	return nil
}

func (f *fakeUpdater) Update(_ context.Context, r selfupdate.Request, _ func(string, uint32)) (selfupdate.Result, error) {
	f.got = r
	if f.err != nil {
		return selfupdate.Result{}, f.err
	}
	return selfupdate.Result{PreviousVersion: "v1.0.0", Version: r.Version, RestartScheduled: true, SHA256: "ab",
		ConfirmTimeout: 5 * time.Minute}, nil
}

func env(a *agentv1.AgentUpdateAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_AgentUpdate{AgentUpdate: a}}
}

func TestHandler(t *testing.T) {
	d := actions.NewDispatcher()
	u := &fakeUpdater{}
	Register(d, u)
	h, ok := d.Lookup(Kind)
	if !ok {
		t.Fatal("not registered")
	}
	if h.Capability() != config.CapabilitySelfUpdate {
		t.Errorf("capability = %q", h.Capability())
	}
	if !config.Default().Policy.Allows(config.CapabilitySelfUpdate) {
		t.Error("self_update off for new installations")
	}
	if err := h.Validate(env(&agentv1.AgentUpdateAction{Version: "../../x"})); err == nil {
		t.Error("invalid version accepted")
	}
	e := env(&agentv1.AgentUpdateAction{Version: "v1.1.0", AllowDowngrade: true, ConfirmTimeoutSeconds: 120})
	if err := h.Validate(e); err != nil {
		t.Fatal(err)
	}
	res, err := h.Execute(context.Background(), e, func(string, uint32) {})
	if err != nil {
		t.Fatal(err)
	}
	r := res.GetAgentUpdate()
	if r.GetVersion() != "v1.1.0" || !r.GetRestartScheduled() || r.GetConfirmTimeoutSeconds() != 300 {
		t.Errorf("result = %v", r)
	}
	if u.got.ConfirmTimeout != 2*time.Minute || !u.got.AllowDowngrade {
		t.Errorf("request = %+v", u.got)
	}
	u.err = errors.New("boom")
	if _, err := h.Execute(context.Background(), e, nil); err == nil {
		t.Error("error not propagated")
	}
}
