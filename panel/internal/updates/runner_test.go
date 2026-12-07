package updates

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type runnerEnv struct {
	r     *Runner
	store *fakeStore
	agent *fakeAgent
	queue *fakeQueue
	audit *fakeAudit
	conns *Connections
	srv   uuid.UUID
	boot  time.Time
}

func newRunnerEnv(t *testing.T, withEvents bool) *runnerEnv {
	t.Helper()
	env := &runnerEnv{store: newFakeStore(), agent: newFakeAgent(), queue: newFakeQueue(), audit: &fakeAudit{}}
	env.boot = time.Now().Add(-24 * time.Hour)
	env.srv = env.store.addServer("web-1", env.boot)
	env.agent.setConnected(env.srv, true)
	router := NewProgressRouter()
	env.agent.router = router
	d := RunnerDeps{Store: env.store, Agents: env.agent, Jobs: env.queue, Audit: env.audit, Progress: router, Log: quietLog()}
	if withEvents {
		env.conns = NewConnections()
		d.Conns = env.conns
	}
	r, err := NewRunner(d, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.ReconnectTimeout.Duration = 2 * time.Second
	r.cfg.ReconnectPollInterval.Duration = 10 * time.Millisecond
	r.cfg.BusyRetryDelay.Duration = 42 * time.Second
	r.downMargin = 5 * time.Millisecond
	env.r = r
	return env
}

// simulateReboot makes the agent disconnect and come back with a new boot time.
func (e *runnerEnv) simulateReboot(gap bool) func(uuid.UUID) {
	return func(id uuid.UUID) {
		time.Sleep(20 * time.Millisecond)
		if gap {
			e.agent.setConnected(id, false)
			if e.conns != nil {
				e.conns.AgentDisconnected(id)
			}
			time.Sleep(40 * time.Millisecond)
		}
		e.store.setBoot(id, time.Now())
		e.agent.setConnected(id, true)
		if e.conns != nil {
			e.conns.AgentConnected(id)
		}
	}
}

func newTask(t *testing.T, payload any) (*task, *fakeOut) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	out := &fakeOut{}
	return &task{id: uuid.New(), createdBy: "alice", payload: b, out: out}, out
}

func TestRefreshJob(t *testing.T) {
	tests := []struct {
		name          string
		connected     bool
		respond       func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error)
		wantErr       string
		wantRetryable bool
		wantTotal     int32
		wantSecurity  int32
	}{
		{name: "success", connected: true, respond: standardResponder(true, nil), wantTotal: 2, wantSecurity: 1},
		{name: "not connected", connected: false, wantErr: "not connected"},
		{name: "agent busy", connected: true, respond: func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
			return failed("package manager busy"), nil
		}, wantErr: "busy", wantRetryable: true},
		{name: "agent error", connected: true, respond: func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
			return failed("apt-get update failed: 404"), nil
		}, wantErr: "404"},
		{name: "disconnected mid action", connected: true, respond: func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
			return nil, errors.New("wrapped: " + "x")
		}, wantErr: "wrapped"},
		{name: "missing result", connected: true, respond: func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
			return ok(func(*agentv1.ActionResult) {}), nil
		}, wantErr: "no upgrade list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newRunnerEnv(t, false)
			env.agent.setConnected(env.srv, tt.connected)
			env.agent.respond = tt.respond
			tk, _ := newTask(t, RefreshPayload{ServerID: env.srv})
			res, err := env.r.refresh(context.Background(), tk)
			wantOK, wantErr := 1.0, 0.0
			if tt.wantErr != "" {
				wantOK, wantErr = 0, 1
			}
			if testutil.ToFloat64(env.r.Metrics.UpdateRefreshes.WithLabelValues(telemetry.ResultOK)) != wantOK ||
				testutil.ToFloat64(env.r.Metrics.UpdateRefreshes.WithLabelValues(telemetry.ResultError)) != wantErr {
				t.Fatalf("update_refreshes_total not counted (err %v)", err)
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if _, retry := jobs.IsRetryable(err); retry != tt.wantRetryable {
					t.Fatalf("retryable = %v", retry)
				}
				if got := env.store.get(env.srv).RefreshError; got == "" {
					t.Fatal("refresh error not stored")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			u := env.store.get(env.srv)
			if u.TotalCount != tt.wantTotal || u.SecurityCount != tt.wantSecurity || !u.RebootRequired || u.Manager != "apt" || u.RefreshedAt == nil {
				t.Fatalf("stored = %+v", u)
			}
			var ups []storedUpdate
			if err := json.Unmarshal(u.Updates, &ups); err != nil || len(ups) != 2 || ups[0].Name != "openssl" {
				t.Fatalf("updates = %s (security first expected)", u.Updates)
			}
			if r := res.(RefreshResult); r.Total != 2 || r.Security != 1 || !r.RebootRequired {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}

func TestRefreshJobDisconnectedIsRetryable(t *testing.T) {
	env := newRunnerEnv(t, false)
	env.agent.respond = func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
		return nil, errors.Join(errors.New("x"), errDisconnectedForTest)
	}
	tk, _ := newTask(t, RefreshPayload{ServerID: env.srv})
	_, err := env.r.refresh(context.Background(), tk)
	if _, retry := jobs.IsRetryable(err); !retry {
		t.Fatalf("err = %v, want retryable", err)
	}
}

func TestInstallJob(t *testing.T) {
	report := &agentv1.UpgradeReport{Upgraded: []string{"openssl", "curl"}, LogTail: "line1\nline2\n"}
	reportReboot := &agentv1.UpgradeReport{Upgraded: []string{"linux-image"}, RebootRequired: true}
	reportFailed := &agentv1.UpgradeReport{Upgraded: []string{"a"}, Failed: []string{"b"}}
	tests := []struct {
		name       string
		payload    func(id uuid.UUID) InstallPayload
		respond    func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error)
		connected  bool
		running    bool // another install job runs on the server
		hooks      []recHook
		noReboot   bool // the server never comes back
		gap        bool
		events     bool
		wantErr    string
		wantRetry  bool
		wantOps    []string
		wantHooks  []string
		wantStatus string
		rebooted   bool
	}{
		{
			name: "security only, never reboot",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeSecurity, RebootPolicy: RebootNever}
			},
			respond:   standardResponder(true, report),
			connected: true, wantOps: []string{"upgrade", "list", "reboot_status"}, wantStatus: "succeeded",
		},
		{
			name: "if required and required: reboot with hooks (poll mode)",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootIfRequired}
			},
			respond:   standardResponder(false, reportReboot),
			connected: true, gap: true,
			hooks:     []recHook{{name: "k8s"}, {name: "lb"}},
			wantOps:   []string{"upgrade", "list", "reboot_status", "reboot", "list", "reboot_status"},
			wantHooks: []string{"before:k8s", "before:lb", "after:lb", "after:k8s"}, wantStatus: "succeeded", rebooted: true,
		},
		{
			name: "always, reconnect detected via boot time only",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootAlways}
			},
			respond:   standardResponder(false, report),
			connected: true, gap: false,
			wantOps: []string{"upgrade", "list", "reboot_status", "reboot", "list", "reboot_status"}, wantStatus: "succeeded", rebooted: true,
		},
		{
			name: "always, reconnect via connection events",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootAlways}
			},
			respond:   standardResponder(false, report),
			connected: true, gap: true, events: true,
			wantOps: []string{"upgrade", "list", "reboot_status", "reboot", "list", "reboot_status"}, wantStatus: "succeeded", rebooted: true,
		},
		{
			name: "if required but not required",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootIfRequired}
			},
			respond:   standardResponder(false, report),
			connected: true, wantOps: []string{"upgrade", "list", "reboot_status"}, wantStatus: "succeeded",
		},
		{
			name: "named packages",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeNames, Names: []string{"openssl", "libc6:amd64"}, RebootPolicy: RebootNever}
			},
			respond:   standardResponder(false, report),
			connected: true, wantOps: []string{"upgrade", "list", "reboot_status"}, wantStatus: "succeeded",
		},
		{
			name: "pre-reboot hook fails: no reboot, rollback",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootAlways}
			},
			respond:   standardResponder(false, report),
			connected: true,
			hooks:     []recHook{{name: "k8s"}, {name: "lb", failPre: true}},
			wantErr:   "pre-reboot lb", wantOps: []string{"upgrade", "list", "reboot_status"},
			wantHooks: []string{"before:k8s", "before:lb", "after:k8s"}, wantStatus: "succeeded",
		},
		{
			name: "server does not come back",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootAlways}
			},
			respond:   standardResponder(false, report),
			connected: true, noReboot: true,
			hooks:   []recHook{{name: "k8s"}},
			wantErr: "did not come back", wantOps: []string{"upgrade", "list", "reboot_status", "reboot"},
			wantHooks: []string{"before:k8s"}, wantStatus: "succeeded",
		},
		{
			name: "failed packages: error, no reboot",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootAlways}
			},
			respond:   standardResponder(true, reportFailed),
			connected: true, wantErr: "1 packages failed", wantOps: []string{"upgrade", "list", "reboot_status"}, wantStatus: "failed",
		},
		{
			name: "agent busy: retry later",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootNever}
			},
			respond: func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
				return failed("another package operation is running (busy)"), nil
			},
			connected: true, wantErr: "busy", wantRetry: true, wantOps: []string{"upgrade"},
		},
		{
			name: "upgrade error",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootAlways}
			},
			respond: func(uuid.UUID, *agentv1.PackageAction) (*agentv1.ActionResult, error) {
				return failed("dpkg was interrupted"), nil
			},
			connected: true, wantErr: "dpkg", wantOps: []string{"upgrade"}, wantStatus: "failed",
		},
		{
			name: "another install running: retry later",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootNever}
			},
			respond:   standardResponder(false, report),
			connected: true, running: true, wantErr: "same server", wantRetry: true,
		},
		{
			name: "not connected",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, RebootPolicy: RebootNever}
			},
			respond:   standardResponder(false, report),
			connected: false, wantErr: "not connected",
		},
		{
			name: "invalid payload: names with mode all",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeAll, Names: []string{"x"}, RebootPolicy: RebootNever}
			},
			connected: true, wantErr: "only allowed with mode NAMES",
		},
		{
			name: "invalid payload: shell metacharacters",
			payload: func(id uuid.UUID) InstallPayload {
				return InstallPayload{ServerID: id, Mode: ModeNames, Names: []string{"curl;reboot"}, RebootPolicy: RebootNever}
			},
			connected: true, wantErr: "invalid package name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newRunnerEnv(t, tt.events)
			env.agent.respond = tt.respond
			env.agent.setConnected(env.srv, tt.connected)
			env.agent.progress = []*agentv1.ActionProgress{{Message: "Unpacking openssl", Percent: 50}, {Message: "Setting up", Percent: 200}}
			if !tt.noReboot {
				env.agent.onReboot = env.simulateReboot(tt.gap)
			}
			if tt.running {
				env.queue.running = []jobs.Record{{ID: uuid.New(), Kind: KindInstall, State: "running"}}
			}
			var calls []string
			var mu sync.Mutex
			for _, h := range tt.hooks {
				h.calls, h.mu = &calls, &mu
				env.r.AddRebootHook(h)
			}
			tk, out := newTask(t, tt.payload(env.srv))
			res, err := env.r.install(context.Background(), tk)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			wantMetric := tt.wantStatus
			if wantMetric == "" && !tt.connected {
				wantMetric = telemetry.InstallFailed
			}
			for _, r := range telemetry.InstallResults {
				want := 0.0
				if r == wantMetric {
					want = 1
				}
				if got := testutil.ToFloat64(env.r.Metrics.UpdateInstalls.WithLabelValues(r)); got != want {
					t.Fatalf("update_installs_total{result=%q} = %v, want %v", r, got, want)
				}
			}
			if _, retry := jobs.IsRetryable(err); retry != tt.wantRetry {
				t.Fatalf("retryable = %v, want %v (err %v)", retry, tt.wantRetry, err)
			}
			if tt.wantOps != nil && !slices.Equal(env.agent.ops(), tt.wantOps) {
				t.Fatalf("agent ops = %v, want %v", env.agent.ops(), tt.wantOps)
			}
			mu.Lock()
			if !slices.Equal(calls, tt.wantHooks) {
				t.Fatalf("hook calls = %v, want %v", calls, tt.wantHooks)
			}
			mu.Unlock()
			if tt.wantStatus == "" {
				if env.store.get(env.srv).LastUpgrade != nil {
					t.Fatal("last upgrade stored although the upgrade did not run")
				}
				return
			}
			var lu lastUpgrade
			if err := json.Unmarshal(env.store.get(env.srv).LastUpgrade, &lu); err != nil {
				t.Fatalf("last upgrade: %v", err)
			}
			if lu.Status != tt.wantStatus || lu.Rebooted != tt.rebooted || lu.JobID != tk.id.String() {
				t.Fatalf("last upgrade = %+v", lu)
			}
			if sum, ok := res.(lastUpgrade); !ok || sum.Status != tt.wantStatus {
				t.Fatalf("result = %#v", res)
			}
			a := env.audit.last()
			if a.Action != "updates.install.finished" || a.Actor != "system" || (err == nil) != (a.Result == audit.ResultOK) {
				t.Fatalf("audit = %+v", a)
			}
			if slices.Contains(tt.wantOps, "upgrade") && tt.wantStatus == "succeeded" {
				if !out.has("P:Unpacking openssl") || out.has("P:spoofed") {
					t.Fatalf("progress not forwarded correctly: %v", out.lines)
				}
			}
		})
	}
}

func TestInstallProgressPercentScaling(t *testing.T) {
	env := newRunnerEnv(t, false)
	env.agent.respond = standardResponder(false, &agentv1.UpgradeReport{})
	env.agent.progress = []*agentv1.ActionProgress{{Message: "half", Percent: 50}, {Message: "bogus", Percent: 300}}
	tk, out := newTask(t, InstallPayload{ServerID: env.srv, Mode: ModeAll, RebootPolicy: RebootNever})
	if _, err := env.r.install(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	for i, l := range out.lines {
		switch l {
		case "P:half":
			if out.pcts[i] != 40 {
				t.Fatalf("half -> %d, want 40", out.pcts[i])
			}
		case "P:bogus":
			if out.pcts[i] != -1 {
				t.Fatalf("bogus -> %d, want -1", out.pcts[i])
			}
		}
	}
}

func TestRebootJob(t *testing.T) {
	tests := []struct {
		name    string
		delay   uint32
		events  bool
		wantErr string
		wantOps []string
	}{
		{name: "default delay, poll", delay: 0, wantOps: []string{"reboot", "list", "reboot_status"}},
		{name: "explicit delay, events", delay: 30, events: true, wantOps: []string{"reboot", "list", "reboot_status"}},
		{name: "delay too short", delay: 2, wantErr: "delay must be between"},
		{name: "delay too long", delay: 7200, wantErr: "delay must be between"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newRunnerEnv(t, tt.events)
			env.agent.respond = standardResponder(false, nil)
			env.agent.onReboot = env.simulateReboot(true)
			tk, _ := newTask(t, RebootPayload{ServerID: env.srv, DelaySeconds: tt.delay, RequestedBy: "admin"})
			res, err := env.r.reboot(context.Background(), tk)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !res.(RebootResult).Rebooted || !slices.Equal(env.agent.ops(), tt.wantOps) {
				t.Fatalf("res = %+v ops = %v", res, env.agent.ops())
			}
			if a := env.audit.last(); a.Action != "server.reboot.finished" || a.Result != audit.ResultOK {
				t.Fatalf("audit = %+v", a)
			}
		})
	}
}

func TestPlannedRebootsDuringReboot(t *testing.T) {
	tests := []struct {
		name     string
		comeBack bool
		wantErr  string
	}{
		{name: "recorded until the agent is back", comeBack: true},
		{name: "ends at the reconnect deadline", comeBack: false, wantErr: "did not come back"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newRunnerEnv(t, true)
			env.r.Reboots = NewPlannedReboots()
			env.r.cfg.ReconnectTimeout.Duration = 300 * time.Millisecond
			env.agent.respond = standardResponder(false, nil)
			var mu sync.Mutex
			var during map[uuid.UUID]time.Time
			env.agent.onReboot = func(id uuid.UUID) {
				time.Sleep(10 * time.Millisecond)
				mu.Lock()
				during = env.r.Reboots.PlannedReboots()
				mu.Unlock()
				if tt.comeBack {
					env.simulateReboot(true)(id)
				} else {
					env.agent.setConnected(id, false)
					env.conns.AgentDisconnected(id)
				}
			}
			tk, _ := newTask(t, RebootPayload{ServerID: env.srv, DelaySeconds: 5, RequestedBy: "admin"})
			start := time.Now()
			_, err := env.r.reboot(context.Background(), tk)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			mu.Lock()
			until, ok := during[env.srv]
			mu.Unlock()
			// Deadline: scheduled time (reported by the agent) plus the reconnect
			// timeout, so later than the start of the job and bounded.
			if !ok || !until.After(start.Add(env.r.cfg.ReconnectTimeout.Duration)) || until.After(time.Now().Add(6*time.Second)) {
				t.Fatalf("planned reboot during the reboot = %v (ok %v)", until, ok)
			}
			if after := env.r.Reboots.PlannedReboots(); len(after) != 0 {
				t.Fatalf("planned reboot left after the job: %v", after)
			}
		})
	}
}

func TestPlannedRebootsRegistry(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	a, b := uuid.New(), uuid.New()
	p := NewPlannedReboots()
	p.now = func() time.Time { return now }
	endA := p.begin(a, now.Add(time.Minute))
	p.begin(b, now.Add(-time.Second)) // past its deadline
	if got := p.PlannedReboots(); len(got) != 1 || !got[a].Equal(now.Add(time.Minute)) {
		t.Fatalf("planned = %v", got)
	}
	// A newer reboot of the same server is not ended by the older one.
	endA2 := p.begin(a, now.Add(2*time.Minute))
	endA()
	if got := p.PlannedReboots(); !got[a].Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("newer entry removed: %v", got)
	}
	endA2()
	if got := p.PlannedReboots(); len(got) != 0 {
		t.Fatalf("planned = %v", got)
	}
	var nilReg *PlannedReboots
	nilReg.begin(a, now)()
	if nilReg.PlannedReboots() != nil {
		t.Fatal("nil registry reports reboots")
	}
}

func TestRebootSequenceRebootActionFailsRollsBack(t *testing.T) {
	env := newRunnerEnv(t, false)
	env.agent.respond = func(_ uuid.UUID, pa *agentv1.PackageAction) (*agentv1.ActionResult, error) {
		return failed("policy forbids reboot"), nil
	}
	var calls []string
	var mu sync.Mutex
	env.r.AddRebootHook(recHook{name: "k8s", calls: &calls, mu: &mu})
	tk, _ := newTask(t, RebootPayload{ServerID: env.srv})
	_, err := env.r.reboot(context.Background(), tk)
	if err == nil || !strings.Contains(err.Error(), "policy forbids") {
		t.Fatalf("err = %v", err)
	}
	if !slices.Equal(calls, []string{"before:k8s", "after:k8s"}) {
		t.Fatalf("hooks = %v", calls)
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	env := newRunnerEnv(t, false)
	tk := &task{id: uuid.New(), payload: json.RawMessage(`{"server_id":"` + env.srv.String() + `","evil":1}`), out: &fakeOut{}}
	if _, err := env.r.refresh(context.Background(), tk); err == nil || !strings.Contains(err.Error(), "invalid job payload") {
		t.Fatalf("err = %v", err)
	}
}

func TestProgressRouter(t *testing.T) {
	r := NewProgressRouter()
	agent := uuid.New()
	ch, unsub := r.subscribe("a1", agent, 1)
	r.HandleActionProgress(agent, &agentv1.ActionProgress{ActionId: "a1", Message: "one"})
	r.HandleActionProgress(agent, &agentv1.ActionProgress{ActionId: "a1", Message: "dropped (buffer full)"})
	r.HandleActionProgress(uuid.New(), &agentv1.ActionProgress{ActionId: "a1", Message: "other agent"})
	r.HandleActionProgress(agent, &agentv1.ActionProgress{ActionId: "unknown"})
	r.HandleActionProgress(agent, nil)
	if got := <-ch; got.GetMessage() != "one" {
		t.Fatalf("got %q", got.GetMessage())
	}
	select {
	case got := <-ch:
		t.Fatalf("unexpected %q", got.GetMessage())
	default:
	}
	unsub()
	r.HandleActionProgress(agent, &agentv1.ActionProgress{ActionId: "a1", Message: "after unsubscribe"})
	select {
	case got := <-ch:
		t.Fatalf("unexpected %q", got.GetMessage())
	default:
	}
}

func TestSchedulerTick(t *testing.T) {
	now := time.Now()
	old := now.Add(-7 * time.Hour)
	recent := now.Add(-time.Hour)
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	tests := []struct {
		name      string
		cands     []candidate
		max       int
		dup       bool
		wantCount int
		wantIDs   []uuid.UUID
	}{
		{name: "never refreshed and stale are due", cands: []candidate{{a, nil}, {b, &old}, {c, &recent}}, max: 10, wantCount: 2, wantIDs: []uuid.UUID{a, b}},
		{name: "limit per check", cands: []candidate{{a, nil}, {b, &old}}, max: 1, wantCount: 1, wantIDs: []uuid.UUID{a}},
		{name: "duplicates are skipped", cands: []candidate{{a, nil}}, max: 10, dup: true, wantCount: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			for _, cd := range tt.cands {
				store.cands = append(store.cands, cd.row())
			}
			q := newFakeQueue()
			if tt.dup {
				q.dupOf = uuid.New()
			}
			cfg := DefaultConfig()
			cfg.MaxRefreshesPerCheck = tt.max
			s := NewScheduler(store, q, nil, cfg, quietLog())
			s.now = func() time.Time { return now }
			s.rnd = func(n int64) int64 { return n / 2 }
			n, err := s.Tick(context.Background())
			if err != nil || n != tt.wantCount {
				t.Fatalf("Tick = %d, %v; want %d", n, err, tt.wantCount)
			}
			for i, e := range q.enqueued {
				p := e.payload.(RefreshPayload)
				if p.ServerID != tt.wantIDs[i] || e.kind != KindRefresh || e.opts.DedupeKey != KindRefresh+":"+p.ServerID.String() ||
					e.opts.CreatedBy != "system" || !e.opts.RunAt.Equal(now.Add(5*time.Minute)) {
					t.Fatalf("enqueued %+v", e)
				}
			}
		})
	}
}

func TestSchedulerDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PeriodicRefresh = false
	s := NewScheduler(newFakeStore(), newFakeQueue(), nil, cfg, quietLog())
	done := make(chan struct{})
	go func() { s.Run(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("disabled scheduler did not return")
	}
}

var errDisconnectedForTest = gateway.ErrDisconnected

type candidate struct {
	id   uuid.UUID
	last *time.Time
}

func (c candidate) row() sqlc.ListRefreshCandidatesRow {
	return sqlc.ListRefreshCandidatesRow{ID: c.id, Name: "s", LastAttemptAt: c.last}
}

// TestWaitReconnect covers the reboot wait: flaps before the scheduled
// reboot time are ignored, a disconnect after it followed by a connect or a
// newer boot time counts as the reboot.
func TestWaitReconnect(t *testing.T) {
	type step struct {
		at   time.Duration // after the start of the wait
		down bool          // disconnect (else connect)
		boot bool          // set a new boot time instead of a connection change
	}
	tests := []struct {
		name      string
		scheduled time.Duration // from the start of the wait
		timeout   time.Duration // updates.reconnect_timeout
		steps     []step
		wantErr   string
	}{
		{name: "flap before the scheduled time keeps waiting", scheduled: 400 * time.Millisecond, timeout: 300 * time.Millisecond,
			steps: []step{{at: 20 * time.Millisecond, down: true}, {at: 60 * time.Millisecond}}, wantErr: "did not come back"},
		{name: "down after the scheduled time, then up", scheduled: 50 * time.Millisecond, timeout: 2 * time.Second,
			steps: []step{{at: 100 * time.Millisecond, down: true}, {at: 150 * time.Millisecond}}},
		{name: "flap before, real reboot after the scheduled time", scheduled: 200 * time.Millisecond, timeout: 2 * time.Second,
			steps: []step{{at: 10 * time.Millisecond, down: true}, {at: 40 * time.Millisecond}, {at: 250 * time.Millisecond, down: true}, {at: 300 * time.Millisecond}}},
		{name: "boot time advanced without an observed gap", scheduled: 20 * time.Millisecond, timeout: 2 * time.Second,
			steps: []step{{at: 80 * time.Millisecond, boot: true}}},
		{name: "no return before the deadline", scheduled: 20 * time.Millisecond, timeout: 200 * time.Millisecond,
			steps: []step{{at: 60 * time.Millisecond, down: true}}, wantErr: "did not come back"},
	}
	for _, tt := range tests {
		for _, events := range []bool{false, true} {
			name := tt.name + " (poll)"
			if events {
				name = tt.name + " (events)"
			}
			t.Run(name, func(t *testing.T) {
				env := newRunnerEnv(t, events)
				env.r.cfg.ReconnectTimeout.Duration = tt.timeout
				var ch <-chan ConnectionEvent
				if events {
					c, unsub := env.conns.Subscribe()
					defer unsub()
					ch = c
				}
				start := time.Now()
				scheduled := start.Add(tt.scheduled)
				go func() {
					for _, s := range tt.steps {
						time.Sleep(time.Until(start.Add(s.at)))
						switch {
						case s.boot:
							env.store.setBoot(env.srv, time.Now())
						case s.down:
							env.agent.setConnected(env.srv, false)
							if env.conns != nil {
								env.conns.AgentDisconnected(env.srv)
							}
						default:
							env.agent.setConnected(env.srv, true)
							if env.conns != nil {
								env.conns.AgentConnected(env.srv)
							}
						}
					}
				}()
				err := env.r.waitReconnect(context.Background(), env.srv, env.boot, scheduled, ch)
				if tt.wantErr == "" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if d := time.Since(start); d < tt.scheduled+tt.timeout {
					t.Fatalf("returned after %s, before the deadline", d)
				}
			})
		}
	}
}

// TestInstallAgentDisconnect covers a disconnect of the agent during an
// action: during the (non-idempotent) upgrade the job waits for the agent,
// re-reads the package state and records the outcome as unknown; during a
// refresh the job is retried.
func TestInstallAgentDisconnect(t *testing.T) {
	list := standardResponder(false, nil)
	tests := []struct {
		name       string
		refresh    bool // run updates.refresh instead of updates.install
		reconnect  bool
		busyLists  int // "busy" answers of the list action after the reconnect
		wantErr    string
		wantRetry  bool
		wantOps    []string
		wantStatus string
		wantStored bool // update state re-read and stored
	}{
		{name: "reconnect, busy, then refresh", reconnect: true, busyLists: 2,
			wantErr: "outcome unknown", wantOps: []string{"upgrade", "list", "list", "list", "reboot_status"},
			wantStatus: StatusUnknown, wantStored: true},
		{name: "reconnect, refresh at once", reconnect: true,
			wantErr: "package state was re-read", wantOps: []string{"upgrade", "list", "reboot_status"},
			wantStatus: StatusUnknown, wantStored: true},
		{name: "no reconnect", wantErr: "did not reconnect", wantOps: []string{"upgrade"}, wantStatus: StatusUnknown},
		{name: "disconnect during a plain refresh is retryable", refresh: true, wantErr: "disconnected", wantRetry: true,
			wantOps: []string{"refresh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newRunnerEnv(t, false)
			env.r.cfg.ReconnectTimeout.Duration = 300 * time.Millisecond
			env.r.cfg.BusyRetryDelay.Duration = 10 * time.Millisecond
			var mu sync.Mutex
			busy := tt.busyLists
			env.agent.respond = func(id uuid.UUID, pa *agentv1.PackageAction) (*agentv1.ActionResult, error) {
				switch opName(pa) {
				case "upgrade", "refresh":
					env.agent.setConnected(id, false)
					if tt.reconnect {
						go func() { time.Sleep(30 * time.Millisecond); env.agent.setConnected(id, true) }()
					}
					return nil, gateway.ErrDisconnected
				case "list":
					mu.Lock()
					defer mu.Unlock()
					if busy > 0 {
						busy--
						return failed("package manager busy"), nil
					}
				}
				return list(id, pa)
			}
			var (
				res any
				err error
			)
			if tt.refresh {
				tk, _ := newTask(t, RefreshPayload{ServerID: env.srv})
				res, err = env.r.refresh(context.Background(), tk)
			} else {
				tk, _ := newTask(t, InstallPayload{ServerID: env.srv, Mode: ModeAll, RebootPolicy: RebootAlways})
				res, err = env.r.install(context.Background(), tk)
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if _, retry := jobs.IsRetryable(err); retry != tt.wantRetry {
				t.Fatalf("retryable = %v (err %v)", retry, err)
			}
			if !slices.Equal(env.agent.ops(), tt.wantOps) {
				t.Fatalf("ops = %v, want %v", env.agent.ops(), tt.wantOps)
			}
			u := env.store.get(env.srv)
			if stored := u.RefreshedAt != nil; stored != tt.wantStored {
				t.Fatalf("update state stored = %v, want %v", stored, tt.wantStored)
			}
			if tt.wantStatus == "" {
				return
			}
			var lu lastUpgrade
			if err := json.Unmarshal(u.LastUpgrade, &lu); err != nil {
				t.Fatal(err)
			}
			if lu.Status != tt.wantStatus || lu.Error == "" || lu.FinishedAt.IsZero() {
				t.Fatalf("last upgrade = %+v", lu)
			}
			if sum, ok := res.(lastUpgrade); !ok || sum.Status != tt.wantStatus {
				t.Fatalf("result = %#v", res)
			}
			if a := env.audit.last(); a.Action != "updates.install.finished" || a.Result != audit.ResultError {
				t.Fatalf("audit = %+v", a)
			}
		})
	}
}

func TestStatusOf(t *testing.T) {
	canceled, c1 := context.WithCancelCause(context.Background())
	c1(jobs.ErrCanceled)
	shutdown, c2 := context.WithCancelCause(context.Background())
	c2(jobs.ErrShutdown)
	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"failure", context.Background(), errors.New("dpkg"), StatusFailed},
		{"canceled job", canceled, context.Canceled, StatusCanceled},
		{"panel shutdown", shutdown, context.Canceled, StatusUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := statusOf(tt.ctx, tt.err); got != tt.want {
				t.Fatalf("statusOf = %q, want %q", got, tt.want)
			}
		})
	}
}
