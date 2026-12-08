package gameservers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// scriptAgent simulates the node agent; failing ops return an agent error.
type scriptAgent struct {
	mu        sync.Mutex
	connected bool
	fail      map[string]error // op name ("install", "update", ...) -> error
	installs  []*agentv1.GameserverInstall
	ops       []string
}

func (a *scriptAgent) IsConnected(uuid.UUID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connected
}

func (a *scriptAgent) set(connected bool, fail map[string]error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.connected, a.fail = connected, fail
}

func (a *scriptAgent) Do(_ context.Context, _ Call, act *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	inst := &agentv1.GameserverInstance{
		State: agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPED, InstalledBuild: "b1",
		Settings:   map[string]string{"motd": "hi", "rcon_password": "leaked-secret-value"},
		SecretKeys: []string{"rcon_password", "not_a_secret_key"},
		Ports:      []*agentv1.GameserverPort{{Name: "game", Protocol: "tcp", Port: 25565}},
	}
	opRes := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK, Result: &agentv1.ActionResult_GameserverOperation{
		GameserverOperation: &agentv1.GameserverOperationResult{Instance: inst, Output: "line1\nline2\n"}}}
	instRes := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK, Result: &agentv1.ActionResult_GameserverInstance{GameserverInstance: inst}}
	var name string
	var res *agentv1.ActionResult
	switch x := act.GetOp().(type) {
	case *agentv1.GameserverAction_Install:
		name, res = "install", opRes
		a.installs = append(a.installs, x.Install)
	case *agentv1.GameserverAction_Update:
		name, res = "update", opRes
	case *agentv1.GameserverAction_Uninstall:
		name, res = "uninstall", opRes
	case *agentv1.GameserverAction_Configure:
		name, res = "configure", instRes
	default:
		name, res = "other", instRes
	}
	a.ops = append(a.ops, name)
	if err := a.fail[name]; err != nil {
		return nil, err
	}
	return res, nil
}

func (a *scriptAgent) count(op string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, o := range a.ops {
		if o == op {
			n++
		}
	}
	return n
}

// newLifecycleEnv is newGuardEnv with a scriptable agent and a running jobs
// engine.
func newLifecycleEnv(t *testing.T, cfg Config) (*guardEnv, *scriptAgent) {
	t.Helper()
	e := newGuardEnv(t)
	agent := &scriptAgent{connected: true}
	svc, err := New(Options{DB: e.pool, Agent: agent, Jobs: e.engine, JobGet: e.engine, Sealer: testSealer(t), Config: cfg,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	// Re-register the handlers of the new service (the guard env service
	// registered the same kinds on its own engine): use a fresh engine.
	engine, err := jobs.New(e.pool, func() jobs.Config {
		c := jobs.DefaultConfig()
		c.PollInterval = jobs.Duration{Duration: 100 * time.Millisecond}
		return c
	}(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	svc.o.Jobs, svc.o.JobGet = engine, engine
	if err := svc.RegisterJobs(engine); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = engine.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	e.svc, e.engine = svc, engine
	return e, agent
}

func (e *guardEnv) waitJob(id uuid.UUID, want jobs.State) jobs.Record {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		rec, err := e.engine.Get(e.ctx, id)
		if err != nil {
			e.t.Fatal(err)
		}
		if jobs.State(rec.State).Final() {
			if rec.State != string(want) {
				e.t.Fatalf("job %s: %s (%s), want %s", rec.Kind, rec.State, rec.Error, want)
			}
			return rec
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("job %s still %s", rec.Kind, rec.State)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func mcCreate(name string, kv ...string) CreateInput {
	s := map[string]string{"eula": "true"}
	for i := 0; i+1 < len(kv); i += 2 {
		s[kv[i]] = kv[i+1]
	}
	return CreateInput{Name: name, TemplateID: "minecraft-java", Settings: s}
}

// TestIntegrationLifecycle covers the job state machine:
// installing -> installed / install_failed, updating -> installed /
// update_failed, uninstalling -> (deleted) / uninstall_failed.
func TestIntegrationLifecycle(t *testing.T) {
	e, agent := newLifecycleEnv(t, DefaultConfig())
	by := Actor{Name: "alice"}
	errAgent := errors.New("steamcmd exploded")

	create := func(name string, kv ...string) Instance {
		t.Helper()
		in := mcCreate(name, kv...)
		in.ServerID = e.server
		inst, job, err := e.svc.Create(e.ctx, in, by, nil)
		if err != nil {
			t.Fatal(err)
		}
		if inst.State != StateInstalling || job.Kind != JobInstall || !inst.JobID.Valid || inst.JobID.UUID != job.ID {
			t.Fatalf("created %+v job %+v", inst.GameserverInstance, job)
		}
		return inst
	}

	t.Run("install succeeds; secrets sealed and dropped", func(t *testing.T) {
		agent.set(true, nil)
		inst := create("ok1", "rcon_password", "hunter2hunter2", "port", "25600", "rcon_port", "25601")
		var payload []byte
		if err := e.pool.QueryRow(e.ctx, `SELECT payload FROM jobs WHERE id = $1`, inst.JobID.UUID).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(payload), "hunter2") {
			t.Fatalf("secret in the job payload: %s", payload)
		}
		var p InstallPayload
		if err := json.Unmarshal(payload, &p); err != nil || len(p.SecretsEnc) == 0 || p.Settings["rcon_password"] != "" {
			t.Fatalf("payload %+v %v", p, err)
		}
		e.waitJob(inst.JobID.UUID, jobs.StateSucceeded)
		got, err := e.svc.Get(e.ctx, inst.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != StateInstalled || got.Status != StatusStopped || got.InstalledBuild != "b1" || got.Error != "" {
			t.Fatalf("after install %+v", got.GameserverInstance)
		}
		if _, ok := got.SettingsMap["rcon_password"]; ok {
			t.Fatal("secret value reported by the agent was stored")
		}
		if strings.Join(got.SecretKeys, ",") != "rcon_password" {
			t.Fatalf("secret keys %v (unknown keys must be dropped)", got.SecretKeys)
		}
		agent.mu.Lock()
		last := agent.installs[len(agent.installs)-1]
		agent.mu.Unlock()
		if last.GetSettings()["rcon_password"] != "hunter2hunter2" || last.GetInstanceId() != "ok1" {
			t.Fatalf("agent install %v", last)
		}
	})

	t.Run("install fails on the agent", func(t *testing.T) {
		agent.set(true, map[string]error{"install": errAgent})
		inst := create("bad1", "port", "25610", "rcon_port", "25611")
		e.waitJob(inst.JobID.UUID, jobs.StateFailed)
		got, err := e.svc.Get(e.ctx, inst.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != StateInstallFailed || !strings.Contains(got.Error, "steamcmd exploded") {
			t.Fatalf("after failed install %s %q", got.State, got.Error)
		}
		// install_failed: only deletion is possible.
		if _, err := e.svc.Control(e.ctx, inst.ID, "start", Call{}); !errors.Is(err, ErrState) {
			t.Fatalf("start after failed install: %v", err)
		}
	})

	t.Run("install with the agent disconnected", func(t *testing.T) {
		agent.set(false, nil)
		inst := create("off1", "port", "25620", "rcon_port", "25621")
		e.waitJob(inst.JobID.UUID, jobs.StateFailed)
		if st := e.state(inst.ID); st != StateInstallFailed {
			t.Fatalf("state %s", st)
		}
		if agent.count("install") != 2 {
			t.Fatalf("install reached a disconnected agent (%d installs)", agent.count("install"))
		}
	})

	t.Run("update fails then succeeds", func(t *testing.T) {
		agent.set(true, nil)
		inst := create("up1", "port", "25630", "rcon_port", "25631")
		e.waitJob(inst.JobID.UUID, jobs.StateSucceeded)

		agent.set(true, map[string]error{"update": errAgent})
		_, job, err := e.svc.QueueUpdate(e.ctx, inst.ID, "1.21.4", false, by, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.waitJob(job.ID, jobs.StateFailed)
		got, _ := e.svc.Get(e.ctx, inst.ID)
		if got.State != StateUpdateFailed || got.GameVersion == "1.21.4" {
			t.Fatalf("after failed update %s %s", got.State, got.GameVersion)
		}
		// update_failed is operable: a retry is possible.
		agent.set(true, nil)
		_, job, err = e.svc.QueueUpdate(e.ctx, inst.ID, "1.21.4", true, by, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.waitJob(job.ID, jobs.StateSucceeded)
		got, _ = e.svc.Get(e.ctx, inst.ID)
		if got.State != StateInstalled || got.GameVersion != "1.21.4" || got.Error != "" {
			t.Fatalf("after update %s %s %q", got.State, got.GameVersion, got.Error)
		}
	})

	t.Run("uninstall fails, retry deletes", func(t *testing.T) {
		agent.set(true, nil)
		inst := create("del1", "port", "25640", "rcon_port", "25641")
		e.waitJob(inst.JobID.UUID, jobs.StateSucceeded)

		agent.set(true, map[string]error{"uninstall": errAgent})
		_, job, err := e.svc.QueueDelete(e.ctx, inst.ID, "del1", true, by, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.waitJob(job.ID, jobs.StateFailed)
		if st := e.state(inst.ID); st != StateUninstallFailed {
			t.Fatalf("state %s", st)
		}
		agent.set(true, nil)
		_, job, err = e.svc.QueueDelete(e.ctx, inst.ID, "del1", true, by, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.waitJob(job.ID, jobs.StateSucceeded)
		if _, err := e.svc.Get(e.ctx, inst.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("instance still present: %v", err)
		}
	})
}

func TestIntegrationCreateGuards(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxInstancesPerServer = 2
	e, agent := newLifecycleEnv(t, cfg)
	agent.set(false, nil) // keep the installs from running on the agent
	by := Actor{Name: "alice"}

	in := mcCreate("a1")
	in.ServerID = e.server
	if _, _, err := e.svc.Create(e.ctx, in, by, nil); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		in   CreateInput
		want error
	}{
		{"duplicate name", func() CreateInput {
			c := mcCreate("a1", "port", "25700", "rcon_port", "25701")
			c.ServerID = e.server
			return c
		}(), ErrConflict},
		{"port clash", func() CreateInput { c := mcCreate("a2"); c.ServerID = e.server; return c }(), ErrConflict},
		{"unknown server", func() CreateInput {
			c := mcCreate("a3", "port", "25710", "rcon_port", "25711")
			c.ServerID = uuid.New()
			return c
		}(), ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := e.svc.Create(e.ctx, tt.in, by, nil); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
	t.Run("audit error rolls the create back", func(t *testing.T) {
		c := mcCreate("a4", "port", "25720", "rcon_port", "25721")
		c.ServerID = e.server
		boom := errors.New("audit down")
		_, _, err := e.svc.Create(e.ctx, c, by, func(pgx.Tx, Instance, jobs.Record) error { return boom })
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		var n int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM gameserver_instances WHERE name = 'a4'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("instance stored without audit (%d, %v)", n, err)
		}
	})
	t.Run("instance limit", func(t *testing.T) {
		c := mcCreate("a5", "port", "25730", "rcon_port", "25731")
		c.ServerID = e.server
		if _, _, err := e.svc.Create(e.ctx, c, by, nil); err != nil {
			t.Fatal(err)
		}
		c = mcCreate("a6", "port", "25740", "rcon_port", "25741")
		c.ServerID = e.server
		if _, _, err := e.svc.Create(e.ctx, c, by, nil); !errors.Is(err, ErrLimit) {
			t.Fatalf("err = %v, want ErrLimit", err)
		}
	})
}

func TestIntegrationUpdateSettings(t *testing.T) {
	e, agent := newLifecycleEnv(t, DefaultConfig())
	call := Call{RequestedBy: "alice"}
	// e.instance stores no settings; the required eula comes from the
	// stored values on a settings change.
	mc := func(port uint32) Instance {
		t.Helper()
		inst := e.instance(e.server, "minecraft-java", StateInstalled, []Port{{Name: "game", Protocol: "tcp", Port: port}, {Name: "rcon", Protocol: "tcp", Port: port + 1}}, true)
		settings := fmt.Sprintf(`{"eula":"true","port":"%d","rcon_port":"%d"}`, port, port+1)
		if _, err := e.pool.Exec(e.ctx, `UPDATE gameserver_instances SET settings = $2 WHERE id = $1`, inst.ID, settings); err != nil {
			t.Fatal(err)
		}
		return inst
	}

	t.Run("stale version", func(t *testing.T) {
		inst := mc(25565)
		_, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, ExpectedVersion: inst.Version + 5, Settings: map[string]string{"motd": "x"}}, call, nil)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
	})
	t.Run("not operable", func(t *testing.T) {
		inst := e.instance(e.server, "minecraft-java", StateInstallFailed, nil, true)
		_, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, Settings: map[string]string{"motd": "x"}}, call, nil)
		if !errors.Is(err, ErrState) {
			t.Fatalf("err = %v, want ErrState", err)
		}
	})
	t.Run("unknown instance", func(t *testing.T) {
		_, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: uuid.New(), Settings: map[string]string{"motd": "x"}}, call, nil)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
	t.Run("port clash with another instance", func(t *testing.T) {
		mc(26000)
		inst := mc(26001)
		before := agent.count("configure")
		_, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, Settings: map[string]string{"port": "26000"}}, call, nil)
		if !errors.Is(err, ErrConflict) || agent.count("configure") != before {
			t.Fatalf("err = %v (agent calls %d -> %d)", err, before, agent.count("configure"))
		}
	})
	t.Run("agent disconnected", func(t *testing.T) {
		agent.set(false, nil)
		defer agent.set(true, nil)
		inst := mc(26010)
		_, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, Settings: map[string]string{"motd": "x"}}, call, nil)
		if !errors.Is(err, ErrNotConnected) {
			t.Fatalf("err = %v, want ErrNotConnected", err)
		}
	})
	t.Run("agent error leaves the row unchanged", func(t *testing.T) {
		agent.set(true, map[string]error{"configure": ErrRejected})
		defer agent.set(true, nil)
		inst := mc(26020)
		if _, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, Settings: map[string]string{"motd": "x"}}, call, nil); !errors.Is(err, ErrRejected) {
			t.Fatalf("err = %v", err)
		}
		got, _ := e.svc.Get(e.ctx, inst.ID)
		if got.Version != inst.Version {
			t.Fatalf("version %d -> %d after a failed change", inst.Version, got.Version)
		}
	})
	t.Run("success bumps the version and audits in the transaction", func(t *testing.T) {
		inst := mc(26030)
		var audited Instance
		out, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, ExpectedVersion: inst.Version, Settings: map[string]string{"motd": "x"}}, call,
			func(_ pgx.Tx, i Instance) error { audited = i; return nil })
		if err != nil {
			t.Fatal(err)
		}
		if out.Version != inst.Version+1 || audited.ID != inst.ID || out.SettingsMap["motd"] != "hi" {
			t.Fatalf("out %+v audited %v", out.GameserverInstance, audited.ID)
		}
		if _, ok := out.SettingsMap["rcon_password"]; ok {
			t.Fatal("secret value stored")
		}
	})
	t.Run("waits for the per-server lock before the port check", func(t *testing.T) {
		// Regression: UpdateSettings must take the same per-server lock as
		// Create, or a concurrent create could claim the same port.
		inst := mc(26050)
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(e.ctx) }()
		if err := lockServer(e.ctx, tx, e.server); err != nil {
			t.Fatal(err)
		}
		before := agent.count("configure")
		done := make(chan error, 1)
		go func() {
			_, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, Settings: map[string]string{"motd": "x"}}, call, nil)
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("UpdateSettings finished while the server lock was held: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		if n := agent.count("configure"); n != before {
			t.Fatalf("agent called (%d -> %d) while the server lock was held", before, n)
		}
		if err := tx.Rollback(e.ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("after releasing the lock: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("UpdateSettings still blocked after the lock was released")
		}
	})
	t.Run("audit error rolls the change back", func(t *testing.T) {
		inst := mc(26040)
		boom := errors.New("audit down")
		if _, err := e.svc.UpdateSettings(e.ctx, UpdateInput{ID: inst.ID, Settings: map[string]string{"motd": "x"}}, call,
			func(pgx.Tx, Instance) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		if got, _ := e.svc.Get(e.ctx, inst.ID); got.Version != inst.Version {
			t.Fatalf("version changed without audit")
		}
	})
}
