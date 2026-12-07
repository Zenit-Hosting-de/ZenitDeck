package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func ptr[T any](v T) *T { return &v }

func TestPlanBatches(t *testing.T) {
	tests := []struct {
		n, size int
		want    []int
	}{
		{0, 2, []int{}},
		{1, 1, []int{0}},
		{5, 2, []int{0, 0, 1, 1, 2}},
		{3, 5, []int{0, 0, 0}},
		{4, 1, []int{0, 1, 2, 3}},
		{3, 0, []int{0, 1, 2}}, // invalid size treated as 1
	}
	for _, tt := range tests {
		if got := PlanBatches(tt.n, tt.size); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("PlanBatches(%d, %d) = %v, want %v", tt.n, tt.size, got, tt.want)
		}
	}
}

func TestBuildPlan(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	earlier := now.Add(-time.Hour)
	cands := []Candidate{
		{ServerID: uuid.New(), Name: "a"},
		{ServerID: uuid.New(), Name: "b", MaintenanceUntil: &later},
		{ServerID: uuid.New(), Name: "c", MaintenanceUntil: &earlier}, // window over
		{ServerID: uuid.New(), Name: "d"},
		{ServerID: uuid.New(), Name: "e", Roles: []string{"none"}},
	}
	act := Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "nginx.service"}}
	stepAction := func(c Candidate) *Action {
		if c.Name == "e" {
			return nil // not affected
		}
		return &act
	}
	type row struct {
		name  string
		batch int
		skip  bool
	}
	tests := []struct {
		name        string
		size        int
		include     bool
		want        []row
		wantBatches int
		warning     string
	}{
		{"skip maintenance", 2, false, []row{{"a", 0, false}, {"c", 0, false}, {"d", 1, false}, {"b", 0, true}}, 2, "1 servers in maintenance are skipped"},
		{"include maintenance", 2, true, []row{{"a", 0, false}, {"b", 0, false}, {"c", 1, false}, {"d", 1, false}}, 2, "b is in maintenance and included"},
		{"one at a time", 1, false, []row{{"a", 0, false}, {"c", 1, false}, {"d", 2, false}, {"b", 0, true}}, 3, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := BuildPlan(cands, Strategy{BatchSize: tt.size}, tt.include, now, stepAction)
			var got []row
			for i, s := range p.Steps {
				if s.Index != i {
					t.Fatalf("index %d at position %d", s.Index, i)
				}
				got = append(got, row{s.ServerName, s.Batch, s.Skip})
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("steps = %v, want %v", got, tt.want)
			}
			if p.TotalBatches != tt.wantBatches {
				t.Fatalf("batches = %d", p.TotalBatches)
			}
			if tt.warning != "" && !strings.Contains(strings.Join(p.Info.Warnings, "|"), tt.warning) {
				t.Fatalf("warnings = %v", p.Info.Warnings)
			}
		})
	}
}

func TestEvaluateHealth(t *testing.T) {
	cpu := func(v float64) *float64 { return &v }
	tests := []struct {
		name    string
		hc      HealthCheck
		obs     HealthObservation
		healthy bool
		reasons []string
	}{
		{"empty check", HealthCheck{}, HealthObservation{}, true, nil},
		{"online required, offline", HealthCheck{RequireOnline: true}, HealthObservation{}, false, []string{"agent offline"}},
		{"online required, online", HealthCheck{RequireOnline: true}, HealthObservation{Online: true}, true, nil},
		{"unit active", HealthCheck{UnitsActive: []string{"nginx.service"}},
			HealthObservation{UnitStates: map[string]string{"nginx.service": "active"}}, true, nil},
		{"unit failed", HealthCheck{UnitsActive: []string{"nginx.service"}},
			HealthObservation{UnitStates: map[string]string{"nginx.service": "failed"}}, false, []string{"unit nginx.service is failed"}},
		{"unit activating counts as not active", HealthCheck{UnitsActive: []string{"a.service"}},
			HealthObservation{UnitStates: map[string]string{"a.service": "activating"}}, false, []string{"unit a.service is activating"}},
		{"unit error", HealthCheck{UnitsActive: []string{"a.service"}},
			HealthObservation{UnitErrors: map[string]string{"a.service": "agent offline"}}, false, []string{"unit a.service: agent offline"}},
		{"unit unknown", HealthCheck{UnitsActive: []string{"a.service"}}, HealthObservation{}, false, []string{"unit a.service: state unknown"}},
		{"cpu below", HealthCheck{MaxCPUPercent: cpu(80)}, HealthObservation{CPUPercent: cpu(79.9)}, true, nil},
		{"cpu equal", HealthCheck{MaxCPUPercent: cpu(80)}, HealthObservation{CPUPercent: cpu(80)}, true, nil},
		{"cpu above", HealthCheck{MaxCPUPercent: cpu(80)}, HealthObservation{CPUPercent: cpu(93.25)}, false, []string{"cpu 93.2% above 80.0%"}},
		{"cpu missing is unhealthy", HealthCheck{MaxCPUPercent: cpu(80)}, HealthObservation{}, false, []string{"no recent CPU metric"}},
		{"everything wrong", HealthCheck{RequireOnline: true, UnitsActive: []string{"a.service"}, MaxCPUPercent: cpu(50)},
			HealthObservation{UnitStates: map[string]string{"a.service": "inactive"}, CPUPercent: cpu(60)}, false,
			[]string{"agent offline", "unit a.service is inactive", "cpu 60.0% above 50.0%"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reasons := EvaluateHealth(tt.hc, tt.obs)
			if ok != tt.healthy || !reflect.DeepEqual(reasons, tt.reasons) {
				t.Fatalf("got %v %v, want %v %v", ok, reasons, tt.healthy, tt.reasons)
			}
		})
	}
}

// seqProber returns unhealthy observations for a server until it was
// observed n times.
type seqProber struct {
	mu        sync.Mutex
	healthyAt map[uuid.UUID]int
	calls     map[uuid.UUID]int
}

func (p *seqProber) Observe(_ context.Context, id uuid.UUID, _ HealthCheck) HealthObservation {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls[id]++
	n, ok := p.healthyAt[id]
	return HealthObservation{Online: ok && p.calls[id] >= n}
}

func TestCheckBatchWaits(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	tests := []struct {
		name      string
		wait      int
		healthyAt map[uuid.UUID]int
		want      map[uuid.UUID]bool
	}{
		{"no wait: single check", 0, map[uuid.UUID]int{a: 1, b: 2}, map[uuid.UUID]bool{a: true, b: false, c: false}},
		{"wait until healthy", 5, map[uuid.UUID]int{a: 1, b: 3, c: 2}, map[uuid.UUID]bool{a: true, b: true, c: true}},
		{"wait gives up", 1, map[uuid.UUID]int{a: 1}, map[uuid.UUID]bool{a: true, b: false, c: false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &seqProber{healthyAt: tt.healthyAt, calls: map[uuid.UUID]int{}}
			res := checkBatch(context.Background(), p, HealthCheck{RequireOnline: true, WaitSeconds: tt.wait},
				[]uuid.UUID{a, b, c}, 20*time.Millisecond, time.Now)
			for id, want := range tt.want {
				if res[id].Healthy != want {
					t.Errorf("%v healthy = %v, want %v (%v)", id, res[id].Healthy, want, res[id].Reasons)
				}
			}
			if p.calls[a] != 1 {
				t.Errorf("healthy server observed %d times", p.calls[a])
			}
		})
	}
}

func TestStrategyNormalize(t *testing.T) {
	cfg := DefaultConfig()
	tests := []struct {
		name string
		in   Strategy
		err  string
		size int
	}{
		{"default batch size", Strategy{}, "", 1},
		{"explicit", Strategy{BatchSize: 5, MaxFailures: 2, PauseBetweenSeconds: 30}, "", 5},
		{"batch too big", Strategy{BatchSize: 101}, "batch_size", 0},
		{"negative failures", Strategy{MaxFailures: -1}, "max_failures", 0},
		{"pause too long", Strategy{PauseBetweenSeconds: 3601}, "pause_between", 0},
		{"wait too long", Strategy{HealthCheck: HealthCheck{WaitSeconds: 1801}}, "wait_seconds", 0},
		{"bad unit", Strategy{HealthCheck: HealthCheck{UnitsActive: []string{"nginx; reboot"}}}, "invalid unit", 0},
		{"duplicate unit", Strategy{HealthCheck: HealthCheck{UnitsActive: []string{"a.service", "a.service"}}}, "duplicate", 0},
		{"cpu zero", Strategy{HealthCheck: HealthCheck{MaxCPUPercent: ptr(0.0)}}, "max_cpu_percent", 0},
		{"cpu over 100", Strategy{HealthCheck: HealthCheck{MaxCPUPercent: ptr(101.0)}}, "max_cpu_percent", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.in.Normalize(cfg)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err = %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil || got.BatchSize != tt.size {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestActionValidate(t *testing.T) {
	cfg := DefaultConfig()
	tests := []struct {
		name    string
		a       Action
		err     string
		reboots bool
	}{
		{"install all", Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeAll, RebootPolicy: updates.RebootNever}}, "", false},
		{"install with reboot", Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeSecurity, RebootPolicy: updates.RebootIfRequired}}, "", true},
		{"install names", Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeNames, Names: []string{"openssl"}, RebootPolicy: updates.RebootNever}}, "", false},
		{"install bad name", Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeNames, Names: []string{"-x"}, RebootPolicy: updates.RebootNever}}, "invalid package name", false},
		{"install names with mode all", Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeAll, Names: []string{"x"}, RebootPolicy: updates.RebootNever}}, "only allowed", false},
		{"install no policy", Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeAll}}, "reboot policy", true}, // fail safe
		{"restart ok", Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "nginx.service"}}, "", false},
		{"restart template", Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "getty@tty1.service"}}, "", false},
		{"restart injection", Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "nginx.service; reboot"}}, "invalid unit", false},
		{"restart no suffix", Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "nginx"}}, "invalid unit", false},
		{"reboot default delay", Action{Type: ActionReboot, Reboot: &Reboot{}}, "", true},
		{"reboot short delay", Action{Type: ActionReboot, Reboot: &Reboot{DelaySeconds: 2}}, "delay_seconds", true},
		{"reconcile", Action{Type: ActionReconcile, Reconcile: &Reconcile{ClusterID: uuid.New()}}, "", false},
		{"reconcile without cluster", Action{Type: ActionReconcile, Reconcile: &Reconcile{}}, "requires a cluster", false},
		{"two actions", Action{Type: ActionReboot, Reboot: &Reboot{}, RestartUnit: &RestartUnit{Unit: "a.service"}}, "exactly one", true},
		{"no action", Action{Type: ActionReboot}, "exactly one", true},
		{"type mismatch", Action{Type: ActionReboot, RestartUnit: &RestartUnit{Unit: "a.service"}}, "reboot parameters missing", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.a.Validate(cfg)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("err = %v, want %q", err, tt.err)
			}
			if tt.a.RebootsServers() != tt.reboots {
				t.Fatalf("RebootsServers = %v", tt.a.RebootsServers())
			}
		})
	}
}

func TestTargetValidate(t *testing.T) {
	cfg := DefaultConfig()
	cid := uuid.New()
	id := uuid.New()
	tests := []struct {
		name string
		t    Target
		err  string
	}{
		{"cluster", Target{ClusterID: &cid, Roles: []string{"web"}}, ""},
		{"servers", Target{ServerIDs: []uuid.UUID{id}}, ""},
		{"labels", Target{Labels: map[string]string{"env": "prod"}}, ""},
		{"none", Target{}, "exactly one"},
		{"two", Target{ClusterID: &cid, ServerIDs: []uuid.UUID{id}}, "exactly one"},
		{"roles without cluster", Target{ServerIDs: []uuid.UUID{id}, Roles: []string{"x"}}, "only allowed with a cluster"},
		{"duplicate server", Target{ServerIDs: []uuid.UUID{id, id}}, "duplicate"},
		{"bad role", Target{ClusterID: &cid, Roles: []string{"Bad Role"}}, "invalid role"},
		{"bad label", Target{Labels: map[string]string{"a b": "x"}}, "invalid label"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.t.Validate(cfg)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("err = %v, want %q", err, tt.err)
			}
		})
	}
}

func TestNextBatch(t *testing.T) {
	hc := Strategy{HealthCheck: HealthCheck{RequireOnline: true}}
	healthy := &HealthResult{Healthy: true}
	tests := []struct {
		name  string
		s     Strategy
		steps []Step
		want  int
		ok    bool
	}{
		{"all done", Strategy{}, []Step{{Batch: 0, Status: StepSucceeded}, {Batch: 1, Status: StepFailed}}, 0, false},
		{"first open", Strategy{}, []Step{{Batch: 0, Status: StepSucceeded}, {Batch: 1, Status: StepPending}, {Batch: 2, Status: StepPending}}, 1, true},
		{"running counts", Strategy{}, []Step{{Batch: 0, Status: StepRunning}, {Batch: 1, Status: StepPending}}, 0, true},
		{"skipped and aborted are done", Strategy{}, []Step{{Batch: 0, Status: StepSkipped}, {Batch: 0, Status: StepAborted}}, 0, false},
		{"health missing reopens batch", hc, []Step{{Batch: 0, Status: StepSucceeded}, {Batch: 1, Status: StepPending}}, 0, true},
		{"health present", hc, []Step{{Batch: 0, Status: StepSucceeded, Health: healthy}, {Batch: 1, Status: StepPending}}, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, ok := nextBatch(Rollout{Strategy: tt.s, Steps: tt.steps})
			if b != tt.want || ok != tt.ok {
				t.Fatalf("got %d %v", b, ok)
			}
		})
	}
}

// ---------------------------------------------------------------- executor

type fakeAgent struct {
	connected bool
	state     string
	errMsg    string
	got       *agentv1.ActionEnvelope
}

func (f *fakeAgent) IsConnected(uuid.UUID) bool { return f.connected }
func (f *fakeAgent) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	f.got = &agentv1.ActionEnvelope{}
	r.Set(f.got)
	if f.errMsg != "" {
		return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: f.errMsg}, nil
	}
	return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK,
		Result: &agentv1.ActionResult_Unit{Unit: &agentv1.Unit{ActiveState: f.state}}}, nil
}

func TestExecutorRestartUnit(t *testing.T) {
	tests := []struct {
		name  string
		agent fakeAgent
		err   string
	}{
		{"ok", fakeAgent{connected: true, state: "active"}, ""},
		{"offline", fakeAgent{}, "not connected"},
		{"agent error", fakeAgent{connected: true, errMsg: "unit not found"}, "unit not found"},
		{"failed after restart", fakeAgent{connected: true, state: "failed"}, "is failed after restart"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := &DefaultExecutor{Agents: &tt.agent, Cfg: DefaultConfig()}
			_, err := x.Execute(context.Background(), StepRun{ServerID: uuid.New(),
				Action: Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "nginx.service"}}})
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("err = %v, want %q", err, tt.err)
			}
			if tt.agent.got != nil {
				c := tt.agent.got.GetService().GetControl()
				if c.GetUnit() != "nginx.service" || c.GetOp() != agentv1.UnitOperation_UNIT_OPERATION_RESTART {
					t.Fatalf("action = %v", tt.agent.got)
				}
			}
		})
	}
}

type fakeJobs struct {
	mu       sync.Mutex
	states   []jobs.State // returned by successive Get calls
	calls    int
	canceled []uuid.UUID
}

func (f *fakeJobs) Get(_ context.Context, id uuid.UUID) (jobs.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.states[min(f.calls, len(f.states)-1)]
	f.calls++
	rec := jobs.Record{ID: id, State: string(st)}
	if st == jobs.StateFailed {
		rec.Error = "dpkg failed"
	}
	if st == jobs.StateSucceeded {
		rec.Result = []byte(`{"ok":true}`)
	}
	return rec, nil
}

func (f *fakeJobs) Cancel(_ context.Context, id uuid.UUID, _ string) (jobs.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, id)
	return jobs.Record{}, nil
}

func TestExecutorDelegate(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ChildPollInterval.Duration = time.Millisecond
	install := Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeAll, RebootPolicy: updates.RebootNever}}
	tests := []struct {
		name     string
		action   Action
		states   []jobs.State
		resume   bool
		wantKind string
		err      string
	}{
		{"install succeeds", install, []jobs.State{jobs.StateQueued, jobs.StateRunning, jobs.StateSucceeded}, false, updates.KindInstall, ""},
		{"install fails", install, []jobs.State{jobs.StateRunning, jobs.StateFailed}, false, updates.KindInstall, "dpkg failed"},
		{"reboot canceled", Action{Type: ActionReboot, Reboot: &Reboot{}}, []jobs.State{jobs.StateCanceled}, false, updates.KindReboot, "job canceled"},
		{"resume waits for existing child", install, []jobs.State{jobs.StateSucceeded}, true, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fj := &fakeJobs{states: tt.states}
			x := &DefaultExecutor{Jobs: fj, Cfg: cfg}
			var enqueued string
			var payload any
			r := StepRun{ServerID: uuid.New(), Action: tt.action, RequestedBy: "alice", Log: func(string) {},
				EnqueueChild: func(_ context.Context, kind string, p any) (uuid.UUID, error) {
					enqueued, payload = kind, p
					return uuid.New(), nil
				}}
			if tt.resume {
				r.ChildJobID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
			}
			res, err := x.Execute(context.Background(), r)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("err = %v, want %q", err, tt.err)
			}
			if enqueued != tt.wantKind {
				t.Fatalf("enqueued %q, want %q", enqueued, tt.wantKind)
			}
			if p, ok := payload.(updates.InstallPayload); ok && (p.RequestedBy != "alice" || p.ServerID != r.ServerID || p.Mode != updates.ModeAll) {
				t.Fatalf("payload = %+v", p)
			}
			if tt.err == "" && string(res) != `{"ok":true}` {
				t.Fatalf("result = %s", res)
			}
		})
	}
}

func TestExecutorDelegateAbortCancelsChild(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ChildPollInterval.Duration = time.Millisecond
	fj := &fakeJobs{states: []jobs.State{jobs.StateRunning}}
	x := &DefaultExecutor{Jobs: fj, Cfg: cfg}
	ctx, cancel := context.WithCancelCause(context.Background())
	child := uuid.New()
	go func() { time.Sleep(20 * time.Millisecond); cancel(jobs.ErrCanceled) }()
	_, err := x.Execute(ctx, StepRun{ServerID: uuid.New(), Action: Action{Type: ActionReboot, Reboot: &Reboot{}}, Log: func(string) {},
		ChildJobID: uuid.NullUUID{UUID: child, Valid: true}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(fj.canceled) != 1 || fj.canceled[0] != child {
		t.Fatalf("canceled = %v", fj.canceled)
	}

	// Shutdown (other cause) leaves the child running.
	fj.canceled = nil
	ctx, cancel = context.WithCancelCause(context.Background())
	cancel(jobs.ErrShutdown)
	_, _ = x.Execute(ctx, StepRun{ServerID: uuid.New(), Action: Action{Type: ActionReboot, Reboot: &Reboot{}}, Log: func(string) {},
		ChildJobID: uuid.NullUUID{UUID: child, Valid: true}})
	if len(fj.canceled) != 0 {
		t.Fatal("child canceled on shutdown")
	}
}

// TestExecutorDelegateStepTimeoutCancelsChild: a delegated step that exceeds
// rollout.step_timeout cancels its child job, so that the server is not still
// upgrading or rebooting while the next batch starts or a retry enqueues a
// second job.
func TestExecutorDelegateStepTimeoutCancelsChild(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ChildPollInterval.Duration = time.Millisecond
	tests := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		{name: "step timeout cause", want: ErrStepTimeout, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithTimeoutCause(context.Background(), 20*time.Millisecond, ErrStepTimeout)
		}},
		{name: "plain deadline", want: context.DeadlineExceeded, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 20*time.Millisecond)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fj := &fakeJobs{states: []jobs.State{jobs.StateRunning}}
			x := &DefaultExecutor{Jobs: fj, Cfg: cfg}
			ctx, cancel := tt.ctx()
			defer cancel()
			child := uuid.New()
			install := Action{Type: ActionInstallUpdates, InstallUpdates: &InstallUpdates{Mode: updates.ModeAll, RebootPolicy: updates.RebootIfRequired}}
			_, err := x.Execute(ctx, StepRun{ServerID: uuid.New(), Action: install, Log: func(string) {},
				ChildJobID: uuid.NullUUID{UUID: child, Valid: true}})
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			fj.mu.Lock()
			defer fj.mu.Unlock()
			if len(fj.canceled) != 1 || fj.canceled[0] != child {
				t.Fatalf("canceled = %v", fj.canceled)
			}
		})
	}
}

type fakeReconciler struct {
	fail map[string]bool
}

func (f *fakeReconciler) ReconcileItem(_ context.Context, _, _ uuid.UUID, it drift.Item, _, _ string) (drift.ReconcileResult, error) {
	if f.fail[it.Name] {
		return drift.ReconcileResult{Name: it.Name, Error: "boom"}, errors.New("boom")
	}
	return drift.ReconcileResult{Name: it.Name, Changed: true, Summary: "applied"}, nil
}

func TestExecutorReconcile(t *testing.T) {
	items := []drift.Item{{ID: uuid.New(), Name: "a", Kind: "sysctl"}, {ID: uuid.New(), Name: "b", Kind: "ntp"}}
	tests := []struct {
		name string
		fail map[string]bool
		err  string
	}{
		{"all ok", nil, ""},
		{"one fails, others still applied", map[string]bool{"a": true}, "a: boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := &DefaultExecutor{Drift: &fakeReconciler{fail: tt.fail}, Cfg: DefaultConfig()}
			res, err := x.Execute(context.Background(), StepRun{ServerID: uuid.New(), Log: func(string) {},
				Action: Action{Type: ActionReconcile, Reconcile: &Reconcile{ClusterID: uuid.New(), Items: items}}})
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("err = %v", err)
			}
			var out reconcileResult
			if err := json.Unmarshal(res, &out); err != nil || len(out.Items) != 2 {
				t.Fatalf("result = %s", res)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(c *Config)
		wantErr bool
	}{
		{name: "defaults", mutate: func(*Config) {}},
		{name: "batch size zero", mutate: func(c *Config) { c.DefaultBatchSize = 0 }, wantErr: true},
		{name: "retention off", mutate: func(c *Config) { c.Retention.Duration = 0 }},
		{name: "retention too short", mutate: func(c *Config) { c.Retention.Duration = time.Hour }, wantErr: true},
		{name: "cleanup interval too short", mutate: func(c *Config) { c.CleanupInterval.Duration = time.Second }, wantErr: true},
		{name: "cleanup interval too long", mutate: func(c *Config) { c.CleanupInterval.Duration = 48 * time.Hour }, wantErr: true},
		{name: "cleanup batch zero", mutate: func(c *Config) { c.CleanupBatchSize = 0 }, wantErr: true},
		{name: "cleanup batch too large", mutate: func(c *Config) { c.CleanupBatchSize = 10001 }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mutate(&c)
			if err := c.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestDecodeStoredDefinition(t *testing.T) {
	good := sqlc.Workflow{
		ID: uuid.New(), Status: string(StatusRunning),
		Target: []byte(`{"server_ids":["` + uuid.NewString() + `"]}`), Action: []byte(`{"type":"restart_unit","restart_unit":{"unit":"a.service"}}`),
		Strategy: []byte(`{"batch_size":2,"max_failures":1,"pause_between_seconds":0,"health_check":{"require_online":true,"wait_seconds":0}}`),
		Plan:     []byte(`{"summary":"x"}`),
	}
	goodStep := sqlc.WorkflowStep{ID: uuid.New(), Action: good.Action, Health: []byte(`{"healthy":true,"checked_at":"2026-12-07T10:00:00Z"}`)}
	tests := []struct {
		name  string
		wf    func(*sqlc.Workflow)
		step  func(*sqlc.WorkflowStep)
		field string // "" = valid
	}{
		{name: "valid"},
		{name: "broken target", wf: func(w *sqlc.Workflow) { w.Target = []byte(`{"server_ids":"x"}`) }, field: "target"},
		{name: "broken action", wf: func(w *sqlc.Workflow) { w.Action = []byte(`{"type":`) }, field: "action"},
		{name: "unknown action field", wf: func(w *sqlc.Workflow) { w.Action = []byte(`{"type":"reboot","new_field":true}`) }, field: "action"},
		{name: "broken strategy", wf: func(w *sqlc.Workflow) { w.Strategy = []byte(`{"batch_size":"2"}`) }, field: "strategy"},
		{name: "broken plan", wf: func(w *sqlc.Workflow) { w.Plan = []byte(`[]`) }, field: "plan"},
		{name: "empty column", wf: func(w *sqlc.Workflow) { w.Strategy = nil }, field: "strategy"},
		{name: "trailing data", wf: func(w *sqlc.Workflow) { w.Plan = []byte(`{} {}`) }, field: "plan"},
		{name: "broken step action", step: func(s *sqlc.WorkflowStep) { s.Action = []byte(`"restart"`) }, field: "step action"},
		{name: "broken step health", step: func(s *sqlc.WorkflowStep) { s.Health = []byte(`{"healthy":"yes"}`) }, field: "step health"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf, st := good, goodStep
			if tt.wf != nil {
				tt.wf(&wf)
			}
			if tt.step != nil {
				tt.step(&st)
			}
			ro, werr := fromRow(wf)
			step, serr := stepFromRow(st)
			err := errors.Join(werr, serr)
			if tt.field == "" {
				if err != nil {
					t.Fatal(err)
				}
				if ro.Strategy.BatchSize != 2 || ro.Action.Type != ActionRestartUnit || step.Health == nil || !step.Health.Healthy {
					t.Fatalf("decoded %+v / %+v", ro, step)
				}
				return
			}
			if !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), tt.field+":") {
				t.Fatalf("err = %v, want invalid %s", err, tt.field)
			}
			if ro.ID != wf.ID || step.ID != st.ID {
				t.Fatal("partial rollout lost its identity")
			}
		})
	}
}

func TestCheckStored(t *testing.T) {
	tests := []struct {
		name string
		ro   Rollout
		ok   bool
	}{
		{name: "valid", ro: Rollout{Action: restartAction(), Steps: []Step{{Status: StepPending, Action: restartAction()}}}, ok: true},
		{name: "skipped step without action", ro: Rollout{Action: restartAction(), Steps: []Step{{Status: StepSkipped}}}, ok: true},
		{name: "zero action", ro: Rollout{Steps: []Step{{Status: StepPending, Action: restartAction()}}}},
		{name: "open step without action", ro: Rollout{Action: restartAction(), Steps: []Step{{Status: StepPending}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkStored(tt.ro)
			if (err == nil) != tt.ok || (err != nil && !errors.Is(err, ErrInvalidDefinition)) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func restartAction() Action {
	return Action{Type: ActionRestartUnit, RestartUnit: &RestartUnit{Unit: "a.service"}}
}
