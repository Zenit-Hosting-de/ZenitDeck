package firewall

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeStore is an in-memory Store.
type fakeStore struct {
	mu        sync.Mutex
	applies   map[uuid.UUID]sqlc.FirewallApply
	labels    map[uuid.UUID][]sqlc.ServerLabel
	templates map[string]sqlc.FirewallTemplate
}

func newFakeStore() *fakeStore {
	return &fakeStore{applies: map[uuid.UUID]sqlc.FirewallApply{}, labels: map[uuid.UUID][]sqlc.ServerLabel{},
		templates: map[string]sqlc.FirewallTemplate{}}
}

func (s *fakeStore) GetServer(_ context.Context, id uuid.UUID) (sqlc.Server, error) {
	return sqlc.Server{ID: id, Name: "web-1"}, nil
}

func (s *fakeStore) ListLabelsForServer(_ context.Context, id uuid.UUID) ([]sqlc.ServerLabel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.labels[id], nil
}

func (s *fakeStore) GetFirewallTemplateByName(_ context.Context, name string) (sqlc.FirewallTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.templates[name]
	if !ok {
		return t, pgx.ErrNoRows
	}
	return t, nil
}

func (s *fakeStore) GetFirewallApply(_ context.Context, id uuid.UUID) (sqlc.FirewallApply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.applies[id]
	if !ok {
		return a, pgx.ErrNoRows
	}
	return a, nil
}

func (s *fakeStore) ListFirewallApplies(_ context.Context, arg sqlc.ListFirewallAppliesParams) ([]sqlc.FirewallApply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []sqlc.FirewallApply
	for _, a := range s.applies {
		if a.ServerID == arg.ServerID {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b sqlc.FirewallApply) int { return -compareUUID(a.ID, b.ID) })
	if len(out) > int(arg.MaxRows) {
		out = out[:arg.MaxRows]
	}
	return out, nil
}

func compareUUID(a, b uuid.UUID) int {
	for i := range a {
		if a[i] != b[i] {
			return int(a[i]) - int(b[i])
		}
	}
	return 0
}

func (s *fakeStore) MarkFirewallApplyApplied(_ context.Context, arg sqlc.MarkFirewallApplyAppliedParams) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.applies[arg.ID]
	if !ok || a.State != string(StatePlanned) {
		return 0, nil
	}
	a.State, a.RollbackDeadline = string(StateApplied), arg.RollbackDeadline
	now := time.Now()
	a.AppliedAt = &now
	if arg.PreviousRuleset != nil {
		a.PreviousRuleset = arg.PreviousRuleset
	}
	s.applies[arg.ID] = a
	return 1, nil
}

func (s *fakeStore) SetFirewallApplyPrevious(_ context.Context, arg sqlc.SetFirewallApplyPreviousParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.applies[arg.ID]
	if a.State == string(StatePlanned) {
		a.PreviousRuleset = arg.PreviousRuleset
		s.applies[arg.ID] = a
	}
	return nil
}

func (s *fakeStore) FinishFirewallApply(_ context.Context, arg sqlc.FinishFirewallApplyParams) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.applies[arg.ID]
	if !ok || !slices.Contains(arg.FromStates, a.State) {
		return 0, nil
	}
	a.State, a.Error = arg.State, arg.Error
	now := time.Now()
	a.FinishedAt = &now
	s.applies[arg.ID] = a
	return 1, nil
}

func (s *fakeStore) add(a sqlc.FirewallApply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applies[a.ID] = a
}

func (s *fakeStore) get(id uuid.UUID) sqlc.FirewallApply {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applies[id]
}

// fakeJobs records Cancel calls (Enqueue is only used with a real database).
type fakeJobs struct {
	mu       sync.Mutex
	canceled []uuid.UUID
}

func (f *fakeJobs) Enqueue(context.Context, sqlc.DBTX, string, any, jobs.EnqueueOptions) (jobs.Record, error) {
	return jobs.Record{}, fmt.Errorf("not supported by fake")
}

func (f *fakeJobs) Cancel(_ context.Context, id uuid.UUID, _ string) (jobs.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, id)
	return jobs.Record{}, nil
}

// fakeEvents records published events.
type fakeEvents struct {
	mu     sync.Mutex
	events []*agentv1.Event
}

func (f *fakeEvents) Publish(_ uuid.UUID, ev *agentv1.Event) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	return true
}

func (f *fakeEvents) kinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.events {
		out = append(out, e.GetKind())
	}
	return out
}

// fakeAgent simulates an agent with the apply/confirm/rollback protocol.
// After Disconnect it reconnects after reconnectDelay (never if negative).
// A pending apply is rolled back by the "agent" when its deadline passes.
type fakeAgent struct {
	mu        sync.Mutex
	server    uuid.UUID
	connected bool
	conns     *updates.Connections
	// generation increases with every (re)connect; applies remember theirs
	// and the agent only accepts confirmations on a newer generation.
	generation     int
	reconnectDelay time.Duration

	managed  *Ruleset
	snapshot *Ruleset
	pending  string
	pendGen  int
	timer    *time.Timer

	applyErr   error
	confirmErr error
	// lostConfirms is the number of successful confirmations whose result
	// is lost because the connection drops right after (ErrNotConnected).
	lostConfirms int
	rollbackSeen int
	disconnects  int
	confirms     int
}

func newFakeAgent(server uuid.UUID, conns *updates.Connections) *fakeAgent {
	return &fakeAgent{server: server, connected: true, conns: conns, reconnectDelay: 20 * time.Millisecond}
}

func (a *fakeAgent) IsConnected(id uuid.UUID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return id == a.server && a.connected
}

func (a *fakeAgent) Disconnect(id uuid.UUID, _ string) {
	a.mu.Lock()
	a.connected = false
	a.disconnects++
	delay := a.reconnectDelay
	a.mu.Unlock()
	if a.conns != nil {
		a.conns.AgentDisconnected(id)
	}
	if delay < 0 {
		return
	}
	time.AfterFunc(delay, func() {
		a.mu.Lock()
		a.connected = true
		a.generation++
		a.mu.Unlock()
		if a.conns != nil {
			a.conns.AgentConnected(id)
		}
	})
}

func (a *fakeAgent) state() State {
	st := State{Backend: "nftables", Active: true, PendingApplyID: a.pending}
	if a.managed != nil {
		m := *a.managed
		st.Managed = &m
	}
	return st
}

func (a *fakeAgent) Get(_ context.Context, id uuid.UUID) (State, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.connected {
		return State{}, ErrNotConnected
	}
	return a.state(), nil
}

func (a *fakeAgent) Plan(_ context.Context, _ uuid.UUID, _ Ruleset) (AgentPlan, error) {
	return AgentPlan{Backend: "nftables", Rendered: "table inet zenitdeck {}"}, nil
}

func (a *fakeAgent) Apply(_ context.Context, _ uuid.UUID, r ApplyRequest) (ApplyResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.connected {
		return ApplyResult{}, ErrNotConnected
	}
	if a.applyErr != nil {
		return ApplyResult{}, a.applyErr
	}
	a.snapshot = a.managed
	rs := r.Ruleset
	a.managed = &rs
	a.pending, a.pendGen = r.ApplyID, a.generation
	// The test manager uses unit = 10ms per second.
	a.timer = time.AfterFunc(r.RollbackAfter/100, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.pending == r.ApplyID {
			a.managed, a.pending = a.snapshot, ""
		}
	})
	return ApplyResult{Backend: "nftables", Deadline: time.Now().Add(r.RollbackAfter / 100)}, nil
}

func (a *fakeAgent) Confirm(_ context.Context, _ uuid.UUID, applyID, _ string) (State, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.confirms++
	if !a.connected {
		return State{}, ErrNotConnected
	}
	if a.confirmErr != nil {
		return State{}, a.confirmErr
	}
	if a.pending != applyID {
		return State{}, fmt.Errorf("%w: no pending apply %s", ErrRejected, applyID)
	}
	if a.generation <= a.pendGen {
		return State{}, fmt.Errorf("%w: confirmation must arrive over a new connection", ErrRejected)
	}
	a.pending = ""
	a.timer.Stop()
	if a.lostConfirms > 0 {
		a.lostConfirms--
		a.connected = false
		delay := a.reconnectDelay
		go func() {
			if a.conns != nil {
				a.conns.AgentDisconnected(a.server)
			}
			time.AfterFunc(delay, func() {
				a.mu.Lock()
				a.connected = true
				a.generation++
				a.mu.Unlock()
				if a.conns != nil {
					a.conns.AgentConnected(a.server)
				}
			})
		}()
		return State{}, fmt.Errorf("%w: connection lost", ErrNotConnected)
	}
	return a.state(), nil
}

func (a *fakeAgent) Rollback(_ context.Context, _ uuid.UUID, applyID, _ string) (State, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rollbackSeen++
	if !a.connected {
		return State{}, ErrNotConnected
	}
	if a.pending != applyID {
		return State{}, fmt.Errorf("%w: no pending apply", ErrRejected)
	}
	a.managed, a.pending = a.snapshot, ""
	a.timer.Stop()
	return a.state(), nil
}

// reporter records job progress.
type reporter struct {
	mu    sync.Mutex
	lines []string
}

func (r *reporter) Progress(msg string, _ int) { r.add(msg) }
func (r *reporter) Logf(f string, a ...any)    { r.add(fmt.Sprintf(f, a...)) }
func (r *reporter) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, s)
}

// testManager returns a manager with shortened timings: one rollback second
// is 10ms on the panel side.
func testManager(t *testing.T, st Store, ag Agent, conns ConnectionEvents, ev EventPublisher) *Manager {
	t.Helper()
	d := Deps{Store: st, Agent: ag, Jobs: &fakeJobs{}, Events: ev, Log: quietLog()}
	if conns != nil {
		d.Conns = conns
	}
	cfg, err := DefaultConfig().WithAgentEndpoint("panel.example.com:8443")
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	m.unit = 10 * time.Millisecond
	m.cfg.ConfirmMargin.Duration = 40 * time.Millisecond
	m.cfg.DisconnectWait.Duration = 60 * time.Millisecond
	m.cfg.ReconnectPollInterval.Duration = 5 * time.Millisecond
	m.cfg.ConfirmRetryInterval.Duration = 10 * time.Millisecond
	m.cfg.RollbackDetectTimeout.Duration = 2 * time.Second
	m.cfg.ObserveTimeout.Duration = time.Second
	m.cfg.ApplyTimeout.Duration = time.Second
	return m
}
