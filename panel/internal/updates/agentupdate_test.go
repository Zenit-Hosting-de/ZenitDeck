package updates

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func releasesDir(t *testing.T, latest string, versions ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, v := range versions {
		vd := filepath.Join(dir, "agent", v)
		if err := os.MkdirAll(vd, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"zenitdeck-agent-linux-amd64", "zenitdeck-agent-linux-amd64.sig"} {
			if err := os.WriteFile(filepath.Join(vd, f), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if latest != "" {
		if err := os.WriteFile(filepath.Join(dir, "agent", "latest"), []byte(latest+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestUpdateAgentsService(t *testing.T) {
	env := newSvcEnv(t)
	env.s.opts.ReleasesDir = releasesDir(t, "v1.2.0", "v1.1.0", "v1.2.0")
	old := env.srv
	env.store.setAgentVersion(old, "v1.1.0")
	env.agent.setConnected(old, true)
	current := env.store.addServer("web-2", time.Time{})
	env.store.setAgentVersion(current, "v1.2.0")
	env.agent.setConnected(current, true)
	offline := env.store.addServer("web-3", time.Time{})
	env.store.setAgentVersion(offline, "v1.0.0")
	newer := env.store.addServer("web-4", time.Time{})
	env.store.setAgentVersion(newer, "v1.3.0")
	env.agent.setConnected(newer, true)
	disabled := env.store.addServer("web-5", time.Time{})
	env.store.setAgentVersion(disabled, "v1.1.0")
	env.agent.setConnected(disabled, true)
	env.agent.setCaps(disabled, &agentv1.Capabilities{SelfUpdate: false})
	env.agent.setCaps(old, &agentv1.Capabilities{SelfUpdate: true})

	ids := []string{old.String(), current.String(), offline.String(), newer.String(), disabled.String(), old.String()}
	resp, err := env.s.UpdateAgents(env.ctx(auth.RoleOperator, time.Hour), connect.NewRequest(&apiv1.UpdateAgentsRequest{ServerIds: ids}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetVersion() != "v1.2.0" {
		t.Errorf("version = %q", resp.Msg.GetVersion())
	}
	got := map[string]*apiv1.AgentUpdateTarget{}
	for _, tg := range resp.Msg.GetTargets() {
		got[tg.GetServerId()] = tg
	}
	if len(resp.Msg.GetTargets()) != 5 {
		t.Fatalf("targets = %v (duplicates must be merged)", resp.Msg.GetTargets())
	}
	if tg := got[old.String()]; tg.GetJobId() == "" || tg.GetCurrentVersion() != "v1.1.0" {
		t.Errorf("old: %v", tg)
	}
	for id, want := range map[uuid.UUID]string{current: "already at version", offline: "not connected", newer: "requires allow_downgrade",
		disabled: "policy.self_update"} {
		if tg := got[id.String()]; tg.GetJobId() != "" || !strings.Contains(tg.GetSkippedReason(), want) {
			t.Errorf("%s: %v, want skipped %q", id, tg, want)
		}
	}
	if len(env.queue.enqueued) != 1 {
		t.Fatalf("enqueued = %+v", env.queue.enqueued)
	}
	e := env.queue.enqueued[0]
	p := e.payload.(AgentUpdatePayload)
	if e.kind != KindAgentUpdate || p.Version != "v1.2.0" || p.AllowDowngrade || p.RequestedBy != "alice" ||
		e.opts.DedupeKey != agentUpdateDedupeKey(old) {
		t.Errorf("enqueued %+v", e)
	}
	if n := len(env.audit.entries); n != 5 {
		t.Errorf("audit entries = %d, want one per server", n)
	}
	for _, a := range env.audit.entries {
		if a.Action != "agent.update" || a.Result != audit.ResultOK {
			t.Errorf("audit %+v", a)
		}
	}
}

func TestUpdateAgentsDowngrade(t *testing.T) {
	env := newSvcEnv(t)
	env.s.opts.ReleasesDir = releasesDir(t, "v1.2.0", "v1.1.0", "v1.2.0")
	env.store.setAgentVersion(env.srv, "v1.2.0")
	env.agent.setConnected(env.srv, true)
	req := &apiv1.UpdateAgentsRequest{ServerIds: []string{env.srv.String()}, Version: "v1.1.0", AllowDowngrade: true}

	_, err := env.s.UpdateAgents(env.ctx(auth.RoleOperator, time.Hour), connect.NewRequest(req))
	if code(err) != connect.CodePermissionDenied {
		t.Fatalf("stale MFA: err = %v", err)
	}
	if a := env.audit.last(); a.Result != audit.ResultDenied {
		t.Errorf("audit = %+v", a)
	}
	resp, err := env.s.UpdateAgents(env.ctx(auth.RoleOperator, time.Minute), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetTargets()[0].GetJobId() == "" {
		t.Fatalf("no job: %v", resp.Msg)
	}
	if p := env.queue.enqueued[0].payload.(AgentUpdatePayload); !p.AllowDowngrade || p.Version != "v1.1.0" {
		t.Errorf("payload = %+v", p)
	}
}

func TestUpdateAgentsValidation(t *testing.T) {
	env := newSvcEnv(t)
	env.s.opts.ReleasesDir = releasesDir(t, "v1.2.0", "v1.2.0")
	ctx := env.ctx(auth.RoleOperator, time.Hour)
	tests := []struct {
		name string
		req  *apiv1.UpdateAgentsRequest
		want connect.Code
	}{
		{"no servers", &apiv1.UpdateAgentsRequest{}, connect.CodeInvalidArgument},
		{"bad id", &apiv1.UpdateAgentsRequest{ServerIds: []string{"x"}}, connect.CodeInvalidArgument},
		{"bad version", &apiv1.UpdateAgentsRequest{ServerIds: []string{env.srv.String()}, Version: "../x"}, connect.CodeInvalidArgument},
		{"unknown version", &apiv1.UpdateAgentsRequest{ServerIds: []string{env.srv.String()}, Version: "v9.9.9"}, connect.CodeFailedPrecondition},
		{"unknown server", &apiv1.UpdateAgentsRequest{ServerIds: []string{uuid.NewString()}}, connect.CodeNotFound},
	}
	env.agent.setConnected(env.srv, true)
	env.store.setAgentVersion(env.srv, "v1.1.0")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := env.s.UpdateAgents(ctx, connect.NewRequest(tt.req)); code(err) != tt.want {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
	// An unknown id among known ones fails the request before any job is
	// enqueued.
	mixed := &apiv1.UpdateAgentsRequest{ServerIds: []string{env.srv.String(), uuid.NewString()}}
	if _, err := env.s.UpdateAgents(ctx, connect.NewRequest(mixed)); code(err) != connect.CodeNotFound {
		t.Fatalf("mixed: err = %v", err)
	}
	if len(env.queue.enqueued) != 0 {
		t.Errorf("enqueued despite an unknown server: %+v", env.queue.enqueued)
	}
	env.s.opts.ReleasesDir = ""
	if _, err := env.s.UpdateAgents(ctx, connect.NewRequest(&apiv1.UpdateAgentsRequest{ServerIds: []string{env.srv.String()}})); code(err) != connect.CodeFailedPrecondition {
		t.Errorf("no releases dir: err = %v", err)
	}
}

func updateResult(prev, version string, restart bool) *agentv1.ActionResult {
	return ok(func(r *agentv1.ActionResult) {
		r.Result = &agentv1.ActionResult_AgentUpdate{AgentUpdate: &agentv1.AgentUpdateResult{
			PreviousVersion: prev, Version: version, RestartScheduled: restart, Sha256: strings.Repeat("a", 64),
			ConfirmTimeoutSeconds: 60,
		}}
	})
}

func TestAgentUpdateJob(t *testing.T) {
	payload := func(e *runnerEnv) AgentUpdatePayload {
		return AgentUpdatePayload{ServerID: e.srv, Version: "v1.2.0", RequestedBy: "alice"}
	}
	t.Run("success", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		e.store.setAgentVersion(e.srv, "v1.1.0")
		e.agent.respondUpdate = func(id uuid.UUID, a *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error) {
			if a.GetAllowDowngrade() {
				t.Error("allow_downgrade set")
			}
			go func() {
				e.agent.setConnected(id, false)
				time.Sleep(30 * time.Millisecond)
				e.store.setAgentVersion(id, "v1.2.0")
				e.agent.setConnected(id, true)
			}()
			return updateResult("v1.1.0", "v1.2.0", true), nil
		}
		tk, out := newTask(t, payload(e))
		res, err := e.r.agentUpdate(context.Background(), tk)
		if err != nil {
			t.Fatal(err)
		}
		r := res.(AgentUpdateResult)
		if !r.Updated || r.PreviousVersion != "v1.1.0" || r.Version != "v1.2.0" || len(r.SHA256) != 64 {
			t.Errorf("result = %+v", r)
		}
		if !slices.ContainsFunc(out.lines, func(l string) bool { return strings.Contains(l, "must reconnect within 1m0s") }) {
			t.Errorf("log = %v", out.lines)
		}
		if a := e.audit.last(); a.Action != "agent.update.finished" || a.Result != audit.ResultOK || a.Actor != "system" {
			t.Errorf("audit = %+v", a)
		}
	})
	t.Run("already current", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		e.store.setAgentVersion(e.srv, "v1.2.0")
		e.agent.respondUpdate = func(uuid.UUID, *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error) {
			return updateResult("v1.2.0", "v1.2.0", false), nil
		}
		tk, _ := newTask(t, payload(e))
		res, err := e.r.agentUpdate(context.Background(), tk)
		if err != nil || res.(AgentUpdateResult).Updated {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
	})
	t.Run("agent rejects", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		e.agent.respondUpdate = func(uuid.UUID, *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error) {
			return failed("release v1.2.0: release signature invalid"), nil
		}
		tk, _ := newTask(t, payload(e))
		if _, err := e.r.agentUpdate(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "signature") {
			t.Fatalf("err = %v", err)
		}
		if a := e.audit.last(); a.Result != audit.ResultError {
			t.Errorf("audit = %+v", a)
		}
	})
	t.Run("not connected", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		e.agent.setConnected(e.srv, false)
		tk, _ := newTask(t, payload(e))
		if _, err := e.r.agentUpdate(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "not connected") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("disconnect before result", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		e.store.setAgentVersion(e.srv, "v1.1.0")
		e.agent.respondUpdate = func(id uuid.UUID, _ *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error) {
			go func() {
				time.Sleep(30 * time.Millisecond)
				e.store.setAgentVersion(id, "v1.2.0")
			}()
			return nil, gateway.ErrDisconnected
		}
		tk, _ := newTask(t, payload(e))
		if res, err := e.r.agentUpdate(context.Background(), tk); err != nil || !res.(AgentUpdateResult).Updated {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
	})
	t.Run("rolled back", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		e.store.setAgentVersion(e.srv, "v1.1.0")
		e.agent.respondUpdate = func(uuid.UUID, *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error) {
			// The confirm timeout passes without the new version.
			e.r.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
			return updateResult("v1.1.0", "v1.2.0", true), nil
		}
		tk, _ := newTask(t, payload(e))
		if _, err := e.r.agentUpdate(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "rolled back to v1.1.0") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("never reconnects", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		e.store.setAgentVersion(e.srv, "v1.1.0")
		e.agent.respondUpdate = func(id uuid.UUID, _ *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error) {
			e.agent.setConnected(id, false)
			e.r.now = func() time.Time { return time.Now().Add(time.Hour) }
			return updateResult("v1.1.0", "v1.2.0", true), nil
		}
		tk, _ := newTask(t, payload(e))
		if _, err := e.r.agentUpdate(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "did not reconnect") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		e := newRunnerEnv(t, false)
		ctx, cancel := context.WithCancel(context.Background())
		e.agent.respondUpdate = func(uuid.UUID, *agentv1.AgentUpdateAction) (*agentv1.ActionResult, error) {
			cancel()
			return updateResult("v1.1.0", "v1.2.0", true), nil
		}
		tk, _ := newTask(t, payload(e))
		if _, err := e.r.agentUpdate(ctx, tk); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestIsAgentDowngrade(t *testing.T) {
	for _, c := range []struct {
		cur, target string
		want        bool
	}{
		{"v1.2.0", "v1.1.0", true},
		{"v1.2.0", "v1.2.1", false},
		{"v1.2.0", "v1.2.0-rc.1", true},
		{"dev", "v1.0.0", false},
		{"", "v1.0.0", false},
		{"v1.2.0", "nightly", true},
		{"1.2.0", "v1.3.0", false},
	} {
		if got := isAgentDowngrade(c.cur, c.target); got != c.want {
			t.Errorf("isAgentDowngrade(%q, %q) = %v", c.cur, c.target, got)
		}
	}
}
