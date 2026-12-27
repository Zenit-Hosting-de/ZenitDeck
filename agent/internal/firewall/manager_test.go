package firewall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeBackend keeps the "kernel" ruleset in memory.
type fakeBackend struct {
	mu                sync.Mutex
	current           *agentv1.FirewallRuleset
	applies           int
	restores          int
	applyErr          error
	restoreErr        error
	active            bool
	lastRestoreCtxErr error
	lastRestoreHasDL  bool
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{current: &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{rule("old", in, accept, tcp, ports(22, 0))}}, active: true}
}

func (f *fakeBackend) Name() string { return "fake" }
func (f *fakeBackend) Detect(context.Context) (bool, bool, error) {
	return true, f.active, nil
}
func (f *fakeBackend) Get(context.Context, *agentv1.FirewallRuleset) (*State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &State{Active: f.active, Managed: Normalize(f.current), Raw: strings.Repeat("x", 100)}, nil
}
func (f *fakeBackend) Render(rs *agentv1.FirewallRuleset) (*Plan, error) {
	var b strings.Builder
	for _, r := range rs.GetRules() {
		b.WriteString(r.GetId() + "\n")
	}
	return &Plan{Text: b.String()}, nil
}
func (f *fakeBackend) Apply(_ context.Context, rs *agentv1.FirewallRuleset) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applies++
	if f.applyErr != nil {
		f.current = &agentv1.FirewallRuleset{} // half applied
		return f.applyErr
	}
	f.current = rs
	return nil
}
func (f *fakeBackend) Snapshot(context.Context) (*Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, r := range f.current.GetRules() {
		ids = append(ids, r.GetId())
	}
	return &Snapshot{Backend: "fake", Present: true, Text: strings.Join(ids, ",")}, nil
}
func (f *fakeBackend) Restore(ctx context.Context, s *Snapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restores++
	f.lastRestoreCtxErr = ctx.Err()
	_, f.lastRestoreHasDL = ctx.Deadline()
	if f.restoreErr != nil {
		return f.restoreErr
	}
	rs := &agentv1.FirewallRuleset{}
	if s.Text != "" {
		for _, id := range strings.Split(s.Text, ",") {
			rs.Rules = append(rs.Rules, rule(id, in, accept, tcp, ports(22, 0)))
		}
	}
	f.current = rs
	return nil
}
func (f *fakeBackend) ids() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, r := range f.current.GetRules() {
		ids = append(ids, r.GetId())
	}
	return strings.Join(ids, ",")
}

type fakeFallback struct {
	mu        sync.Mutex
	scheduled map[string]time.Duration
	canceled  []string
	err       error
}

func (f *fakeFallback) Schedule(_ context.Context, id string, after time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if f.scheduled == nil {
		f.scheduled = map[string]time.Duration{}
	}
	f.scheduled[id] = after
	return nil
}

func (f *fakeFallback) Cancel(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, id)
	return nil
}

type event struct{ kind, reason string }

type harness struct {
	t          *testing.T
	m          *Manager
	b          *fakeBackend
	clock      *fakeClock
	gens       *conngen.Counter
	fb         *fakeFallback
	stateDir   string
	mu         sync.Mutex
	events     []event
	reconnects int
}

func newHarness(t *testing.T, stateDir string, b *fakeBackend) *harness {
	t.Helper()
	if stateDir == "" {
		stateDir = t.TempDir()
	}
	if b == nil {
		b = newFakeBackend()
	}
	h := &harness{t: t, b: b, clock: newFakeClock(), gens: &conngen.Counter{}, fb: &fakeFallback{}, stateDir: stateDir}
	cfg := DefaultConfig()
	cfg.RawMaxBytes = 10
	m, err := NewManager(Options{
		Backend: b, Config: cfg, StateDir: stateDir, Generations: h.gens, Fallback: h.fb, Clock: h.clock,
		Env: func(context.Context) Environment {
			return Environment{SSHPorts: []int{22}, PanelHost: "panel", PanelPort: 8443}
		},
		OnEvent: func(kind, _ string, attrs map[string]string) {
			h.mu.Lock()
			h.events = append(h.events, event{kind, attrs["reason"]})
			h.mu.Unlock()
		},
		RequestReconnect: func() { h.mu.Lock(); h.reconnects++; h.mu.Unlock() },
	})
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	return h
}

// conn returns a context for an action received over a new connection.
func (h *harness) conn() context.Context {
	return conngen.WithGeneration(context.Background(), h.gens.Next())
}

func (h *harness) eventList() []event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]event(nil), h.events...)
}

func newRuleset() *agentv1.FirewallRuleset {
	return &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{rule("new", in, accept, tcp, ports(22, 0))}}
}

func (h *harness) apply(ctx context.Context, id string) *agentv1.FirewallApplyResult {
	h.t.Helper()
	res, err := h.m.Apply(ctx, &agentv1.FirewallApply{Ruleset: newRuleset(), ApplyId: id, RollbackAfterSeconds: 60})
	if err != nil {
		h.t.Fatalf("Apply: %v", err)
	}
	return res
}

func pendingExists(t *testing.T, stateDir string) bool {
	_, err := os.Stat(filepath.Join(WorkDir(stateDir), "pending.json"))
	return err == nil
}

func TestRollbackGuard(t *testing.T) {
	const id = "apply-0001"
	tests := []struct {
		name string
		run  func(t *testing.T, h *harness)
	}{
		{"no confirm restores after deadline", func(t *testing.T, h *harness) {
			ctx := h.conn()
			res := h.apply(ctx, id)
			if got := res.GetRollbackDeadline().AsTime(); !got.Equal(h.clock.Now().Add(60 * time.Second)) {
				t.Errorf("deadline = %v", got)
			}
			if h.b.ids() != "new" || !pendingExists(t, h.stateDir) {
				t.Fatalf("after apply: ids=%q pending=%v", h.b.ids(), pendingExists(t, h.stateDir))
			}
			if h.fb.scheduled[id] != 75*time.Second {
				t.Errorf("fallback scheduled after %v, want 75s", h.fb.scheduled[id])
			}
			h.clock.Advance(59 * time.Second)
			if h.b.restores != 0 {
				t.Fatal("restored before deadline")
			}
			h.clock.Advance(time.Second)
			if h.b.ids() != "old" || h.b.restores != 1 {
				t.Fatalf("after deadline: ids=%q restores=%d", h.b.ids(), h.b.restores)
			}
			if pendingExists(t, h.stateDir) {
				t.Error("pending state not removed")
			}
			if len(h.fb.canceled) != 1 {
				t.Errorf("fallback not canceled: %v", h.fb.canceled)
			}
			if ev := h.eventList(); len(ev) != 1 || ev[0] != (event{EventRollback, ReasonTimeout}) {
				t.Errorf("events = %v", ev)
			}
			if _, err := h.m.Confirm(h.conn(), id); !errors.Is(err, ErrNoPending) {
				t.Errorf("late confirm: %v, want ErrNoPending", err)
			}
		}},
		{"confirm over old connection rejected", func(t *testing.T, h *harness) {
			ctx := h.conn()
			h.apply(ctx, id)
			if _, err := h.m.Confirm(ctx, id); !errors.Is(err, ErrStaleConnection) {
				t.Fatalf("Confirm(old) = %v, want ErrStaleConnection", err)
			}
			if _, err := h.m.Confirm(context.Background(), id); !errors.Is(err, ErrStaleConnection) {
				t.Fatalf("Confirm(no generation) = %v, want ErrStaleConnection", err)
			}
			h.clock.Advance(60 * time.Second)
			if h.b.ids() != "old" {
				t.Fatalf("not rolled back: %q", h.b.ids())
			}
		}},
		{"connection established during apply does not count", func(t *testing.T, h *harness) {
			ctx := h.conn()
			h.gens.Next() // reconnect while applying
			h.apply(ctx, id)
			stale := conngen.WithGeneration(context.Background(), h.gens.Current())
			if _, err := h.m.Confirm(stale, id); !errors.Is(err, ErrStaleConnection) {
				t.Fatalf("Confirm = %v, want ErrStaleConnection", err)
			}
		}},
		{"confirm over new connection accepted", func(t *testing.T, h *harness) {
			h.apply(h.conn(), id)
			h.clock.Advance(3 * time.Second)
			if h.reconnects != 1 {
				t.Errorf("reconnects = %d, want 1", h.reconnects)
			}
			st, err := h.m.Confirm(h.conn(), id)
			if err != nil {
				t.Fatalf("Confirm: %v", err)
			}
			if st.GetPending() != nil || st.GetBackend() != "fake" || !st.GetRawTruncated() || len(st.GetRaw()) != 10 {
				t.Errorf("state = %v", st)
			}
			h.clock.Advance(10 * time.Minute)
			if h.b.restores != 0 || h.b.ids() != "new" {
				t.Fatalf("restored after confirm: ids=%q", h.b.ids())
			}
			if pendingExists(t, h.stateDir) || len(h.fb.canceled) != 1 {
				t.Errorf("pending=%v canceled=%v", pendingExists(t, h.stateDir), h.fb.canceled)
			}
			if h.m.lastApplied().GetRules()[0].GetId() != "new" {
				t.Error("applied ruleset not stored")
			}
			if _, err := h.m.Confirm(h.conn(), id); !errors.Is(err, ErrNoPending) {
				t.Errorf("second confirm: %v", err)
			}
		}},
		{"confirm with wrong id", func(t *testing.T, h *harness) {
			h.apply(h.conn(), id)
			if _, err := h.m.Confirm(h.conn(), "apply-other"); !errors.Is(err, ErrUnknownApply) {
				t.Fatalf("Confirm = %v, want ErrUnknownApply", err)
			}
		}},
		{"second apply while pending", func(t *testing.T, h *harness) {
			h.apply(h.conn(), id)
			_, err := h.m.Apply(h.conn(), &agentv1.FirewallApply{Ruleset: newRuleset(), ApplyId: "apply-0002"})
			if !errors.Is(err, ErrPending) {
				t.Fatalf("Apply = %v, want ErrPending", err)
			}
		}},
		{"get shows pending", func(t *testing.T, h *harness) {
			h.apply(h.conn(), id)
			st, err := h.m.Get(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if st.GetPending().GetApplyId() != id {
				t.Errorf("pending = %v", st.GetPending())
			}
		}},
		{"explicit rollback", func(t *testing.T, h *harness) {
			h.apply(h.conn(), id)
			if _, err := h.m.Rollback(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if h.b.ids() != "old" || pendingExists(t, h.stateDir) {
				t.Fatalf("ids=%q", h.b.ids())
			}
			if ev := h.eventList(); len(ev) != 1 || ev[0].reason != ReasonRequested {
				t.Errorf("events = %v", ev)
			}
			if h.m.lastApplied() != nil {
				t.Error("applied ruleset not reverted")
			}
		}},
		{"failed apply restores immediately", func(t *testing.T, h *harness) {
			h.b.applyErr = errors.New("boom")
			_, err := h.m.Apply(h.conn(), &agentv1.FirewallApply{Ruleset: newRuleset(), ApplyId: id})
			if err == nil || !strings.Contains(err.Error(), "previous state restored") {
				t.Fatalf("Apply = %v", err)
			}
			if h.b.ids() != "old" || pendingExists(t, h.stateDir) {
				t.Fatalf("ids=%q", h.b.ids())
			}
		}},
		{"failed apply with canceled context still rolls back", func(t *testing.T, h *harness) {
			ctx, cancel := context.WithCancel(h.conn())
			cancel()
			h.b.applyErr = context.Canceled
			_, err := h.m.Apply(ctx, &agentv1.FirewallApply{Ruleset: newRuleset(), ApplyId: id})
			if err == nil || !strings.Contains(err.Error(), "previous state restored") {
				t.Fatalf("Apply = %v", err)
			}
			if h.b.lastRestoreCtxErr != nil || !h.b.lastRestoreHasDL {
				t.Fatalf("restore ctx err=%v hasDeadline=%v", h.b.lastRestoreCtxErr, h.b.lastRestoreHasDL)
			}
			if h.b.ids() != "old" || pendingExists(t, h.stateDir) {
				t.Fatalf("ids=%q pending=%v", h.b.ids(), pendingExists(t, h.stateDir))
			}
		}},
		{"failed restore is retried", func(t *testing.T, h *harness) {
			h.apply(h.conn(), id)
			h.b.restoreErr = errors.New("nft busy")
			h.clock.Advance(60 * time.Second)
			if h.b.restores != 1 || !pendingExists(t, h.stateDir) {
				t.Fatalf("restores=%d", h.b.restores)
			}
			h.b.restoreErr = nil
			h.clock.Advance(RetryInterval)
			if h.b.restores != 2 || h.b.ids() != "old" || pendingExists(t, h.stateDir) {
				t.Fatalf("after retry: restores=%d ids=%q", h.b.restores, h.b.ids())
			}
			ev := h.eventList()
			if len(ev) != 2 || ev[0].kind != EventRollbackFailed || ev[1].kind != EventRollback {
				t.Errorf("events = %v", ev)
			}
		}},
		{"fallback rollback, then in-process timer is a no-op", func(t *testing.T, h *harness) {
			h.apply(h.conn(), id)
			// The fallback command runs in another process with its own manager.
			other := newHarness(t, h.stateDir, h.b)
			done, err := other.m.RollbackFromFallback(context.Background(), id)
			if err != nil || !done {
				t.Fatalf("RollbackFromFallback = %v, %v", done, err)
			}
			if h.b.ids() != "old" || h.b.restores != 1 {
				t.Fatalf("ids=%q restores=%d", h.b.ids(), h.b.restores)
			}
			h.clock.Advance(60 * time.Second)
			if h.b.restores != 1 {
				t.Errorf("restored twice")
			}
			again, err := other.m.RollbackFromFallback(context.Background(), id)
			if err != nil || again {
				t.Errorf("second fallback = %v, %v", again, err)
			}
		}},
		{"fallback unavailable is a warning", func(t *testing.T, h *harness) {
			h.fb.err = errors.New("systemd-run missing")
			res := h.apply(h.conn(), id)
			if len(res.GetWarnings()) != 1 || !strings.Contains(res.GetWarnings()[0], "fallback") {
				t.Errorf("warnings = %v", res.GetWarnings())
			}
		}},
		{"apply refused when panel blocked unless forced", func(t *testing.T, h *harness) {
			rs := &agentv1.FirewallRuleset{Rules: []*agentv1.FirewallRule{rule("noout", out, drop, anyP, nil)}}
			_, err := h.m.Apply(h.conn(), &agentv1.FirewallApply{Ruleset: rs, ApplyId: id})
			var re *RefusedError
			if !errors.As(err, &re) || h.b.applies != 0 {
				t.Fatalf("Apply = %v, applies=%d", err, h.b.applies)
			}
			res, err := h.m.Apply(h.conn(), &agentv1.FirewallApply{Ruleset: rs, ApplyId: id, Force: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.GetWarningDetails()) != 1 || !res.GetWarningDetails()[0].GetBlocking() {
				t.Errorf("warnings = %v", res.GetWarningDetails())
			}
		}},
		{"plan", func(t *testing.T, h *harness) {
			rs := &agentv1.FirewallRuleset{InputPolicy: pDrop, Rules: []*agentv1.FirewallRule{rule("noout", out, drop, anyP, nil)}}
			res, err := h.m.Plan(context.Background(), rs)
			if err != nil {
				t.Fatal(err)
			}
			if !res.GetBlocked() || len(res.GetWarnings()) != 2 || res.GetRendered() != "noout\n" || res.GetDiff() == "" {
				t.Errorf("plan = %v", res)
			}
			if h.b.applies != 0 {
				t.Error("plan applied")
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.run(t, newHarness(t, "", nil))
		})
	}
}

func TestRestartDuringPendingRollbackRestoresOnStart(t *testing.T) {
	stateDir := t.TempDir()
	b := newFakeBackend()
	h1 := newHarness(t, stateDir, b)
	h1.apply(h1.conn(), "apply-0001")
	h1.m.Close() // agent stops (crash/restart) before the deadline
	if b.ids() != "new" {
		t.Fatal("apply missing")
	}
	h2 := newHarness(t, stateDir, b)
	if err := h2.m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.ids() != "old" || b.restores != 1 || pendingExists(t, stateDir) {
		t.Fatalf("after start: ids=%q restores=%d", b.ids(), b.restores)
	}
	if ev := h2.eventList(); len(ev) != 1 || ev[0].reason != ReasonRestart {
		t.Errorf("events = %v", ev)
	}
	// Nothing pending: a second start is a no-op.
	if err := newHarness(t, stateDir, b).m.Start(context.Background()); err != nil || b.restores != 1 {
		t.Fatalf("second start: %v restores=%d", err, b.restores)
	}
	// The closed manager's timer must not fire.
	h1.clock.Advance(time.Hour)
	if b.restores != 1 {
		t.Error("closed manager restored")
	}
}

func TestCrashDuringApplyIsRolledBackOnStart(t *testing.T) {
	stateDir := t.TempDir()
	b := newFakeBackend()
	h := newHarness(t, stateDir, b)
	// Simulate a crash after the state was persisted but before Apply
	// finished: write the pending state like Apply does.
	snap, _ := b.Snapshot(context.Background())
	if err := h.m.savePending(&pendingState{ApplyID: "apply-0001", Snapshot: snap}); err != nil {
		t.Fatal(err)
	}
	_ = b.Apply(context.Background(), newRuleset())
	if err := newHarness(t, stateDir, b).m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.ids() != "old" {
		t.Fatalf("ids=%q", b.ids())
	}
}

func TestRunRollbackCLI(t *testing.T) {
	stateDir := t.TempDir()
	r := newFakeRunner(t)
	h := testHost(t, r, "nft")
	cfg := DefaultConfig()
	ctx := context.Background()

	// Nothing pending.
	done, err := RunRollbackCLI(ctx, cfg, h.sys, stateDir, "apply-0001", nil)
	if err != nil || done {
		t.Fatalf("no pending: %v %v", done, err)
	}
	m, err := NewManager(Options{Backend: &Nftables{h: h}, Config: cfg, StateDir: stateDir, Generations: &conngen.Counter{}})
	if err != nil {
		t.Fatal(err)
	}
	snap := &Snapshot{Backend: BackendNftables, Present: true, Text: "table inet zenitdeck {\n}\n"}
	if err := m.savePending(&pendingState{ApplyID: "apply-0001", Snapshot: snap}); err != nil {
		t.Fatal(err)
	}
	// Other apply id: no-op.
	if done, err := RunRollbackCLI(ctx, cfg, h.sys, stateDir, "apply-0002", nil); err != nil || done {
		t.Fatalf("other id: %v %v", done, err)
	}
	file := filepath.Join(WorkDir(stateDir), "restore.nft")
	r.on("nft -c -f "+file, ok("")).on("nft -f "+file, ok(""))
	done, err = RunRollbackCLI(ctx, cfg, h.sys, stateDir, "apply-0001", nil)
	if err != nil || !done {
		t.Fatalf("rollback: %v %v", done, err)
	}
	if pendingExists(t, stateDir) {
		t.Error("pending state remains")
	}
	if _, err := RunRollbackCLI(ctx, cfg, h.sys, stateDir, "bad id", nil); err == nil {
		t.Error("invalid id accepted")
	}
}
